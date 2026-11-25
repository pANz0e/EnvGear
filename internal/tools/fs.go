package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// skipDirs 是检索时跳过的目录名。
var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true,
	"vendor": true, ".venv": true, "venv": true, "__pycache__": true,
	".idea": true, ".vscode": true, ".cache": true, ".gradle": true,
}

// -----------------------------------------------------------------------------
// fs_list：列目录树
// -----------------------------------------------------------------------------

type listArgs struct {
	Path       string `json:"path"`
	Depth      int    `json:"depth"`
	MaxEntries int    `json:"max_entries"`
}

// ListTool 列出目录与文件，带大小，便于快速了解项目结构。
type ListTool struct{ env *Env }

// NewListTool 创建 fs_list。
func NewListTool(env *Env) *ListTool { return &ListTool{env: env} }

func (t *ListTool) Name() string { return "fs_list" }
func (t *ListTool) Slow() bool   { return false }
func (t *ListTool) Description() string {
	return "列出工作目录内某个路径下的文件树（含大小）。用于快速了解项目结构。" +
		"depth 默认 2，最深层级 6；自动跳过 .git/node_modules 等目录。"
}

func (t *ListTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"path":{"type":"string","description":"相对工作目录的路径，默认 ."},` +
		`"depth":{"type":"integer","description":"递归层数，默认 2，最大 6"},` +
		`"max_entries":{"type":"integer","description":"最多返回条目数"}},` +
		`"required":[]}`
}

func (t *ListTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a listArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	root, err := t.env.SafePath(a.Path)
	if err != nil {
		return "", err
	}
	depth := a.Depth
	if depth <= 0 {
		depth = 2
	}
	if depth > 6 {
		depth = 6
	}
	maxEntries := a.MaxEntries
	if maxEntries <= 0 || maxEntries > t.env.Limits.MaxListItems {
		maxEntries = t.env.Limits.MaxListItems
	}

	var b strings.Builder
	count := 0
	var totalBytes int64
	baseDepth := strings.Count(filepath.Clean(root), string(filepath.Separator))

	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		if rel == "." {
			return nil
		}
		cur := strings.Count(filepath.Clean(p), string(filepath.Separator)) - baseDepth
		if cur > depth {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if skipDirs[name] {
				return fs.SkipDir
			}
			fmt.Fprintf(&b, "%s%s/\n", strings.Repeat("  ", cur-1), name)
			return nil
		}
		// 统计口径：无论是否超过展示上限，都要把大小累加进来，
		// 这样结尾的「共 N 个文件 / 总计 X」才是整个子树（相当于 du）。
		info, statErr := d.Info()
		size := int64(-1)
		if statErr == nil {
			size = info.Size()
			if size > 0 {
				totalBytes += size
			}
		}
		count++
		if count > maxEntries {
			return errTooMany
		}
		fmt.Fprintf(&b, "%s%s (%s)\n", strings.Repeat("  ", cur-1), name, humanSize(size))
		return nil
	})

	if err == errTooMany {
		b.WriteString(fmt.Sprintf("...[条目超过 %d 上限，已截断；请缩小 depth 或指定子目录]\n", maxEntries))
		err = nil
	}
	if err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return "（目录为空）", nil
	}
	// 结尾统计：一次调用同时给出「有多少文件、总共多大」，省掉单独跑 du/wc 的往返。
	fmt.Fprintf(&b, "---\n共 %d 个文件，总计 %s\n", count, humanSize(totalBytes))
	return truncateText(b.String(), 20000), nil
}

var errTooMany = fmt.Errorf("too many entries")

func humanSize(n int64) string {
	switch {
	case n < 0:
		return "?"
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

// -----------------------------------------------------------------------------
// fs_read：读文件片段
// -----------------------------------------------------------------------------

type readArgs struct {
	Path     string `json:"path"`
	Offset   int    `json:"offset"`
	MaxLines int    `json:"max_lines"`
}

// ReadTool 读取工作目录内的文本文件。
type ReadTool struct{ env *Env }

// NewReadTool 创建 fs_read。
func NewReadTool(env *Env) *ReadTool { return &ReadTool{env: env} }

func (t *ReadTool) Name() string { return "fs_read" }
func (t *ReadTool) Slow() bool   { return false }
func (t *ReadTool) Description() string {
	return "读取工作目录内的文本文件（按行分页返回，带行号）。二进制文件会被拒绝。"
}

func (t *ReadTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"path":{"type":"string","description":"相对工作目录的文件路径"},` +
		`"offset":{"type":"integer","description":"起始行号，从 1 开始，默认 1"},` +
		`"max_lines":{"type":"integer","description":"最多读取行数，默认 400"}},` +
		`"required":["path"]}`
}

func (t *ReadTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a readArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	p, err := t.env.SafePath(a.Path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", fmt.Errorf("打开文件失败: %w", err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s 是目录，请用 fs_list", a.Path)
	}
	if t.env.Limits.MaxReadBytes > 0 && st.Size() > 8*int64(t.env.Limits.MaxReadBytes) {
		return "", fmt.Errorf("文件过大（%s），请用 fs_grep 定位或用 offset 分页", humanSize(st.Size()))
	}

	if isBinaryFile(f) {
		return "", fmt.Errorf("%s 看起来是二进制文件，无法按文本读取", a.Path)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}

	offset := a.Offset
	if offset <= 0 {
		offset = 1
	}
	maxLines := a.MaxLines
	if maxLines <= 0 {
		maxLines = 400
	}
	if maxLines > 2000 {
		maxLines = 2000
	}

	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	written := 0
	stoppedEarly := false
	for sc.Scan() {
		line++
		// 超过本次展示上限后**继续扫描但不再追加**：这样结尾能报出准确的总行数
		// （相当于 wc -l），而模型不必为了知道行数再单独读一遍文件。
		if written >= maxLines || b.Len() > t.env.Limits.MaxReadBytes {
			stoppedEarly = true
			continue
		}
		if line < offset {
			continue
		}
		fmt.Fprintf(&b, "%6d\t%s\n", line, sc.Text())
		written++
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("读取失败: %w", err)
	}
	if b.Len() == 0 {
		return fmt.Sprintf("（从第 %d 行开始没有内容；文件共 %d 行）", offset, line), nil
	}
	tail := ""
	if stoppedEarly {
		tail = fmt.Sprintf("...[本次只展示前 %d 行", written)
		if b.Len() > t.env.Limits.MaxReadBytes {
			tail += "（并达到字节上限）"
		}
		tail += fmt.Sprintf("；文件共 %d 行，可用 offset 继续]\n", line)
	} else {
		tail = fmt.Sprintf("...[文件共 %d 行]\n", line)
	}
	return b.String() + tail, nil
}

func isBinaryFile(f *os.File) bool {
	buf := make([]byte, 512)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false
	}
	for i := 0; i < n; i++ {
		if buf[i] == 0 {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// fs_grep：在项目里按正则检索
// -----------------------------------------------------------------------------

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Include    string `json:"include"`
	MaxHits    int    `json:"max_hits"`
	IgnoreCase bool   `json:"ignore_case"`
}

// GrepTool 在项目内按正则检索，输出 文件:行号:内容。
type GrepTool struct{ env *Env }

// NewGrepTool 创建 fs_grep。
func NewGrepTool(env *Env) *GrepTool { return &GrepTool{env: env} }

func (t *GrepTool) Name() string { return "fs_grep" }
func (t *GrepTool) Slow() bool   { return false }
func (t *GrepTool) Description() string {
	return "在项目内按正则检索文本，返回 文件:行号:内容。用于定位构建脚本、入口、端口、版本等关键信息。" +
		"include 是文件名通配（如 *.go 或 Dockerfile*），自动跳过 .git/node_modules 等目录与二进制文件。"
}

func (t *GrepTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"pattern":{"type":"string","description":"RE2 正则表达式"},` +
		`"path":{"type":"string","description":"检索起点，默认 ."},` +
		`"include":{"type":"string","description":"文件名通配，例如 *.go、*.yml、Dockerfile*"},` +
		`"max_hits":{"type":"integer","description":"最多返回命中行数，默认 80"},` +
		`"ignore_case":{"type":"boolean","description":"是否忽略大小写"}},` +
		`"required":["pattern"]}`
}

func (t *GrepTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a grepArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Pattern) == "" {
		return "", fmt.Errorf("pattern 不能为空")
	}
	pat := a.Pattern
	if a.IgnoreCase {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return "", fmt.Errorf("正则编译失败: %w", err)
	}
	root, err := t.env.SafePath(a.Path)
	if err != nil {
		return "", err
	}
	maxHits := a.MaxHits
	if maxHits <= 0 || maxHits > t.env.Limits.GrepMaxHits {
		maxHits = t.env.Limits.GrepMaxHits
	}

	type hit = grepHit
	var hits []hit
	hitLimitReached := false
	scanned := 0

	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if skipDirs[d.Name()] && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if len(hits) >= maxHits {
			hitLimitReached = true
			return errStopWalk
		}
		if a.Include != "" {
			ok, mErr := filepath.Match(a.Include, d.Name())
			if mErr != nil {
				return fmt.Errorf("include 通配非法: %w", mErr)
			}
			if !ok {
				return nil
			}
		}
		info, statErr := d.Info()
		if statErr != nil || info.Size() > t.env.Limits.GrepMaxFileBytes {
			return nil
		}
		f, openErr := os.Open(p)
		if openErr != nil {
			return nil
		}
		// 用闭包包住，确保每个文件读完立刻关闭，避免遍历大目录时耗尽句柄。
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			rel = p
		}
		fileHits, stop := scanFileHits(ctx, f, filepath.ToSlash(rel), re, maxHits-len(hits))
		f.Close()
		scanned++
		hits = append(hits, fileHits...)
		if stop || len(hits) >= maxHits {
			hitLimitReached = true
			return errStopWalk
		}
		return nil
	})
	if err != nil && err != errStopWalk {
		return "", err
	}

	if len(hits) == 0 {
		return fmt.Sprintf("（在 %s 下扫描 %d 个文件，未命中 %q）", a.Path, scanned, a.Pattern), nil
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s:%d: %s\n", h.file, h.line, h.text)
	}
	if hitLimitReached {
		fmt.Fprintf(&b, "...[命中达到 %d 上限，请缩小范围或加 include]\n", maxHits)
	}
	return truncateText(b.String(), 24000), nil
}

var errStopWalk = fmt.Errorf("stop walk")

// scanFileHits 在一个文件里找命中行。返回命中的行与「是否已到上限」。
func scanFileHits(ctx context.Context, f *os.File, rel string, re *regexp.Regexp, budget int) ([]grepHit, bool) {
	if budget <= 0 {
		return nil, true
	}
	if isBinaryFile(f) {
		return nil, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	var out []grepHit
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	lineNo := 0
	for sc.Scan() {
		if ctx.Err() != nil {
			return out, true
		}
		lineNo++
		text := sc.Text()
		if !re.MatchString(text) {
			continue
		}
		if len(text) > 300 {
			text = text[:300] + "..."
		}
		out = append(out, grepHit{file: rel, line: lineNo, text: text})
		if len(out) >= budget {
			return out, true
		}
	}
	return out, false
}

// grepHit 是一条命中。
type grepHit struct {
	file string
	line int
	text string
}

// -----------------------------------------------------------------------------
// 工具集装配
// -----------------------------------------------------------------------------

// NewFSRegistry 返回只包含文件系统工具的注册表。
func NewFSRegistry(env *Env) *Registry {
	r := NewRegistry()
	r.Add(NewListTool(env))
	r.Add(NewReadTool(env))
	r.Add(NewGrepTool(env))
	r.Add(NewFindTool(env))
	return r
}

// SortedNames 供日志展示。
func SortedNames(names []string) string {
	cp := append([]string(nil), names...)
	sort.Strings(cp)
	return strings.Join(cp, ", ")
}
