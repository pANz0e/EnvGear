package tools

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// -----------------------------------------------------------------------------
// download：把制品下载到物料暂存区
// -----------------------------------------------------------------------------

type downloadArgs struct {
	URL            string `json:"url"`
	Name           string `json:"name"`
	ExpectedSHA256 string `json:"expected_sha256"`
}

// MaterialOptions 是物料获取工具的配置。
type MaterialOptions struct {
	// RequireSHA256 为 true 时，下载必须带 expected_sha256 才放行。
	// 用于「目标可复现优先于便捷」的场景：先取官方 .sha256 文件，再带摘要下载。
	RequireSHA256 bool
	// GitCloneTimeoutSec 是单次克隆的超时。
	GitCloneTimeoutSec int
	// GitCloneDepth 是浅克隆深度（模型没指定时使用）。
	GitCloneDepth int
	// GitCloneMaxRepoMB 是克隆后工作目录的体积上限，超出即删除并报错。
	GitCloneMaxRepoMB int
}

func (o MaterialOptions) withDefaults() MaterialOptions {
	if o.GitCloneTimeoutSec <= 0 {
		o.GitCloneTimeoutSec = 180
	}
	if o.GitCloneDepth <= 0 {
		o.GitCloneDepth = 1
	}
	if o.GitCloneMaxRepoMB <= 0 {
		o.GitCloneMaxRepoMB = 512
	}
	return o
}

// DownloadTool 下载制品到暂存区，并返回实测摘要与大小。
type DownloadTool struct {
	env  *Env
	opts MaterialOptions
}

// NewDownloadTool 创建 download。
func NewDownloadTool(env *Env, opts MaterialOptions) *DownloadTool {
	return &DownloadTool{env: env, opts: opts.withDefaults()}
}

func (t *DownloadTool) Name() string { return "download" }
func (t *DownloadTool) Slow() bool   { return true }
func (t *DownloadTool) Description() string {
	return "下载一个文件到物料暂存区，返回本地暂存路径、实测 sha256 与大小。" +
		"下载后应把暂存路径写进计划的 materials[].staging_path。"
}

func (t *DownloadTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"url":{"type":"string","description":"http/https 下载地址"},` +
		`"name":{"type":"string","description":"保存的文件名，缺省用地址里的文件名"},` +
		`"expected_sha256":{"type":"string","description":"期望的 sha256，给了就必须匹配"}},` +
		`"required":["url"]}`
}

func (t *DownloadTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a downloadArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	u, err := checkURL(a.URL, t.env.Limits.DenyPrivate)
	if err != nil {
		return "", err
	}
	if t.opts.RequireSHA256 && strings.TrimSpace(a.ExpectedSHA256) == "" {
		return "", fmt.Errorf("本次运行要求下载必须带 expected_sha256。" +
			"请先下载官方校验文件（例如 .sha256 / SHASUMS）拿到摘要，再带摘要重新下载")
	}
	name := a.Name
	if name == "" {
		name = filepath.Base(u.Path)
	}
	dest, err := t.env.StagingPath(name)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", t.env.Limits.UserAgent)

	client := t.env.DownloadHTTP
	if client == nil {
		client = newHTTPClient(t.env)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}

	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return "", fmt.Errorf("创建本地文件失败: %w", err)
	}
	h := sha256.New()
	limited := io.LimitReader(resp.Body, t.env.Limits.MaxDownloadBytes+1)
	n, copyErr := io.Copy(io.MultiWriter(f, h), limited)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("写入本地文件失败: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("关闭本地文件失败: %w", closeErr)
	}
	if n > t.env.Limits.MaxDownloadBytes {
		os.Remove(tmp)
		return "", fmt.Errorf("文件超过下载上限 %d 字节", t.env.Limits.MaxDownloadBytes)
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("保存文件失败: %w", err)
	}

	sum := hex.EncodeToString(h.Sum(nil))
	if a.ExpectedSHA256 != "" && !strings.EqualFold(a.ExpectedSHA256, sum) {
		return "", fmt.Errorf("sha256 不匹配：期望 %s，实测 %s（文件已保留，请重新下载或更换来源）",
			a.ExpectedSHA256, sum)
	}
	return fmt.Sprintf("已下载到暂存区\nstaging_path: %s\nsha256: %s\nsize_bytes: %d",
		filepath.ToSlash(dest), sum, n), nil
}

// -----------------------------------------------------------------------------
// unpack：解包 tar/tar.gz/zip 到暂存区
// -----------------------------------------------------------------------------

type unpackArgs struct {
	Archive string `json:"archive"`
	Dest    string `json:"dest"`
}

// UnpackTool 解包归档文件。
type UnpackTool struct{ env *Env }

// NewUnpackTool 创建 unpack。
func NewUnpackTool(env *Env) *UnpackTool { return &UnpackTool{env: env} }

func (t *UnpackTool) Name() string { return "unpack" }
func (t *UnpackTool) Slow() bool   { return true }
func (t *UnpackTool) Description() string {
	return "解包暂存区里的 tar / tar.gz / tgz / zip 归档，返回解包后的目录。"
}

func (t *UnpackTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"archive":{"type":"string","description":"暂存区里的归档路径，可直接用 download 返回的 staging_path"},` +
		`"dest":{"type":"string","description":"解包目录名，缺省用归档名去掉扩展名"}},` +
		`"required":["archive"]}`
}

func (t *UnpackTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a unpackArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	archive := a.Archive
	if !filepath.IsAbs(archive) {
		p, err := t.env.StagingPath(archive)
		if err != nil {
			return "", err
		}
		archive = p
	}
	if _, err := os.Stat(archive); err != nil {
		return "", fmt.Errorf("归档不存在: %s", archive)
	}

	destName := a.Dest
	if destName == "" {
		base := filepath.Base(archive)
		for _, ext := range []string{".tar.gz", ".tgz", ".tar", ".zip", ".gz"} {
			base = strings.TrimSuffix(base, ext)
		}
		destName = base
	}
	dest, err := t.env.StagingPath(destName)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", fmt.Errorf("创建解包目录失败: %w", err)
	}

	lower := strings.ToLower(archive)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		err = unzipTo(ctx, archive, dest)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		err = untarTo(ctx, archive, dest, true)
	case strings.HasSuffix(lower, ".tar"):
		err = untarTo(ctx, archive, dest, false)
	default:
		return "", fmt.Errorf("不支持的归档格式: %s", filepath.Base(archive))
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已解包到: %s\n建议用 fs_list 查看目录结构（path 用该解包目录）", filepath.ToSlash(dest)), nil
}

func untarTo(ctx context.Context, archive, dest string, gzipped bool) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if gzipped {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("gzip 解析失败: %w", err)
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tar 读取失败: %w", err)
		}
		target, err := safeJoin(dest, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, io.LimitReader(tr, 512<<20)); err != nil {
				out.Close()
				return err
			}
			out.Close()
		default:
			// 跳过软硬链接与设备文件，避免逃逸。
		}
	}
}

func unzipTo(ctx context.Context, archive, dest string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("zip 解析失败: %w", err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, err := safeJoin(dest, zf.Name)
		if err != nil {
			return err
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(rc, 512<<20)); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}

func safeJoin(dest, name string) (string, error) {
	clean := filepath.Clean(filepath.Join(dest, filepath.FromSlash(name)))
	rel, err := filepath.Rel(dest, clean)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("归档内路径越界: %s", name)
	}
	return clean, nil
}

// -----------------------------------------------------------------------------
// git_clone：浅克隆仓库到暂存区
// -----------------------------------------------------------------------------

type cloneArgs struct {
	URL   string `json:"url"`
	Ref   string `json:"ref"`
	Name  string `json:"name"`
	Depth int    `json:"depth"`
}

// GitCloneTool 用 git 命令浅克隆仓库。
// 需要 AllowShell 且机器上有 git；否则该工具不会注册。
type GitCloneTool struct {
	env  *Env
	opts MaterialOptions
}

// NewGitCloneTool 创建 git_clone。
func NewGitCloneTool(env *Env, opts MaterialOptions) *GitCloneTool {
	return &GitCloneTool{env: env, opts: opts.withDefaults()}
}

func (t *GitCloneTool) Name() string { return "git_clone" }
func (t *GitCloneTool) Slow() bool   { return true }
func (t *GitCloneTool) Description() string {
	return "浅克隆一个 git 仓库到物料暂存区（只拉取指定引用）。" +
		"比下载归档更适合需要看完整源码树的场景。返回本地路径与实际提交号。"
}

func (t *GitCloneTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"url":{"type":"string","description":"仓库地址，https 或 ssh 形式"},` +
		`"ref":{"type":"string","description":"分支/标签/提交号，缺省用默认分支"},` +
		`"name":{"type":"string","description":"本地目录名，缺省用仓库名"},` +
		`"depth":{"type":"integer","description":"浅克隆深度，默认 1"}},` +
		`"required":["url"]}`
}

func (t *GitCloneTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a cloneArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.URL) == "" {
		return "", fmt.Errorf("url 不能为空")
	}
	name := a.Name
	if name == "" {
		base := strings.TrimSuffix(filepath.Base(strings.TrimSuffix(a.URL, "/")), ".git")
		name = base
	}
	dest, err := t.env.StagingPath(name)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		return fmt.Sprintf("目录已存在，直接复用: %s", filepath.ToSlash(dest)), nil
	}
	depth := a.Depth
	if depth <= 0 {
		depth = t.opts.GitCloneDepth
	}

	args := []string{"clone", "--depth", fmt.Sprint(depth)}
	if a.Ref != "" {
		args = append(args, "--branch", a.Ref)
	}
	args = append(args, a.URL, dest)

	cctx, cancel := context.WithTimeout(ctx, time.Duration(t.opts.GitCloneTimeoutSec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("git clone 超过 %d 秒被中止；可用 depth 参数减小克隆量",
				t.opts.GitCloneTimeoutSec)
		}
		_ = os.RemoveAll(dest)
		return "", fmt.Errorf("git clone 失败: %w\n输出: %s", err, truncateText(string(out), 2000))
	}

	// 体积上限：浅克隆也可能拉下超大仓库，超出就删除并报错，避免把磁盘写满。
	if size, sizeErr := dirSize(dest); sizeErr == nil {
		limit := int64(t.opts.GitCloneMaxRepoMB) << 20
		if limit > 0 && size > limit {
			_ = os.RemoveAll(dest)
			return "", fmt.Errorf("克隆结果 %d MB 超过上限 %d MB，已删除。"+
				"请改用发布页的源码归档（通常更小），或提高 tools.git_clone.max_repo_mb",
				size>>20, t.opts.GitCloneMaxRepoMB)
		}
	}

	commit := ""
	if revCmd := exec.CommandContext(ctx, "git", "-C", dest, "rev-parse", "HEAD"); revCmd != nil {
		if revOut, revErr := revCmd.Output(); revErr == nil {
			commit = strings.TrimSpace(string(revOut))
		}
	}
	return fmt.Sprintf("克隆完成\nstaging_path: %s\nref: %s\ncommit: %s",
		filepath.ToSlash(dest), a.Ref, commit), nil
}

// ToolAvailable 判断外部命令是否可用。
func ToolAvailable(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// dirSize 统计目录体积（含 .git），用于克隆后的体积上限检查。
func dirSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total, err
}
