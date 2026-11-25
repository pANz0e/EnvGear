package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
)

// findArgs 是 fs_find 的参数。
//
// 为什么单独做一个工具而不是给 fs_list 塞 pattern：
//   - fs_list 的语义是「看结构」（树形、带缩进），输出长度随目录规模爆炸；
//   - fs_find 的语义是「按名字定位文件」，跨任意深度、结果扁平、条数可控。
//
// 两者混在一起会让一个工具带两种输出形态，模型很难用对。
type findArgs struct {
	Path       string `json:"path"`
	Pattern    string `json:"pattern"`
	Kind       string `json:"kind"`
	MaxResults int    `json:"max_results"`
}

// FindTool 按文件名通配递归查找。
//
// 它覆盖了 recon 里最常见的一类问题：「构建入口/配置文件/产物到底在哪」。
// 相比用 shell 跑 find，它有三个好处：跨平台一致、结果条数有上限、
// 路径被 SafePath 限制在工作目录内。
type FindTool struct{ env *Env }

// NewFindTool 创建 fs_find。
func NewFindTool(env *Env) *FindTool { return &FindTool{env: env} }

func (t *FindTool) Name() string { return "fs_find" }
func (t *FindTool) Slow() bool   { return false }

func (t *FindTool) Description() string {
	return "按文件名通配（如 go.mod、*.jar、Dockerfile*）递归查找文件或目录，返回相对路径与大小。" +
		"比 fs_grep 更合适「找某个文件在哪」这类问题：fs_grep 搜的是文件内容。自动跳过 .git/node_modules 等目录。"
}

func (t *FindTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"pattern":{"type":"string","description":"文件名通配，例如 go.mod、*.jar、Dockerfile*、*.md"},` +
		`"path":{"type":"string","description":"查找起点，默认 ."},` +
		`"kind":{"type":"string","enum":["file","dir","any"],"description":"只找文件/只找目录/都要，默认 any"},` +
		`"max_results":{"type":"integer","description":"最多返回条数，默认 100"}},` +
		`"required":["pattern"]}`
}

func (t *FindTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a findArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	pattern := strings.TrimSpace(a.Pattern)
	if pattern == "" {
		return "", fmt.Errorf("pattern 不能为空（例如 *.jar 或 go.mod）")
	}
	root, err := t.env.SafePath(a.Path)
	if err != nil {
		return "", err
	}

	wantKind := strings.ToLower(strings.TrimSpace(a.Kind))
	if wantKind == "" {
		wantKind = "any"
	}
	if wantKind != "file" && wantKind != "dir" && wantKind != "any" {
		return "", fmt.Errorf("kind 取值非法: %q（应为 file / dir / any）", a.Kind)
	}

	maxResults := a.MaxResults
	if maxResults <= 0 || maxResults > t.env.Limits.MaxListItems {
		maxResults = t.env.Limits.MaxListItems
	}

	type matched struct {
		rel  string
		size int64
		dir  bool
	}
	var hits []matched
	truncated := false

	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			// 起点本身不过滤，子目录才按 skipDirs 剪枝。
			if p != root && skipDirs[d.Name()] {
				return fs.SkipDir
			}
		}
		if len(hits) >= maxResults {
			truncated = true
			return errStopWalk
		}

		name := d.Name()
		ok, matchErr := filepath.Match(pattern, name)
		if matchErr != nil {
			return fmt.Errorf("pattern 通配非法: %w", matchErr)
		}
		if !ok {
			return nil
		}
		isDir := d.IsDir()
		if wantKind == "file" && isDir {
			return nil
		}
		if wantKind == "dir" && !isDir {
			return nil
		}

		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			rel = p
		}
		size := int64(-1)
		if info, statErr := d.Info(); statErr == nil {
			size = info.Size()
		}
		hits = append(hits, matched{rel: filepath.ToSlash(rel), size: size, dir: isDir})
		return nil
	})
	if err != nil && err != errStopWalk {
		return "", err
	}

	if len(hits) == 0 {
		return fmt.Sprintf("（在 %s 下未找到匹配 %q 的条目）", a.Path, pattern), nil
	}

	// 排序：目录在前，然后按路径字典序，便于人读。
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].dir != hits[j].dir {
			return hits[i].dir
		}
		return hits[i].rel < hits[j].rel
	})

	var b strings.Builder
	fmt.Fprintf(&b, "匹配 %q：%d 条\n", pattern, len(hits))
	for _, h := range hits {
		if h.dir {
			fmt.Fprintf(&b, "%s/\n", h.rel)
			continue
		}
		fmt.Fprintf(&b, "%s (%s)\n", h.rel, humanSize(h.size))
	}
	if truncated {
		fmt.Fprintf(&b, "...[达到 %d 条上限，请缩小 path 或换更精确的 pattern]\n", maxResults)
	}
	return truncateText(b.String(), 20000), nil
}
