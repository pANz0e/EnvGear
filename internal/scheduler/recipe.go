package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"envgear/internal/agent"
	"envgear/internal/contracts"
)

// RecipeEntry 是一条「成功执行过、且当前仍然有效」的命令。
//
// 它是翻译 Dockerfile 的唯一数据来源，所以只收三种：
//   - 工具是 shell（其它工具不产生环境改动）
//   - 执行成功（失败的试错不写进产物）
//   - 所属 stage 最终通过了（否则产物里会混进被回滚掉的步骤）
type RecipeEntry struct {
	Seq       int    `json:"seq"`
	Container string `json:"container"`
	Stage     string `json:"stage"`
	Attempt   int    `json:"attempt"`
	Phase     string `json:"phase"` // build | runtime | verify
	// Kind 是 worker 自己标注的意图：build（改变环境）或 probe（只观测）。
	// 老配方没有这个字段，导出时退回启发式判断。
	Kind string `json:"kind,omitempty"`
	// Dockerfile 是 worker 对「这条命令是否进导出 Dockerfile」的提示：
	// include | exclude | unsure。只是提示，导出翻译仍会看到全部命令。
	Dockerfile string   `json:"dockerfile,omitempty"`
	Command    string   `json:"command"`
	Purpose    string   `json:"purpose,omitempty"`
	UsesMounts []string `json:"uses_mounts,omitempty"` // 命令里引用了哪些容器内挂载路径
	Ts         string   `json:"ts"`
}

// Recipe 是构建配方的收集器。
//
// 为什么单独做一份：worker 的 tool_calls.jsonl 记的是**全过程**（含失败与试错），
// 直接拿去翻译 Dockerfile 会把无效步骤写进产物。配方只保留「最终生效的命令序列」。
type Recipe struct {
	mu      sync.Mutex
	path    string
	entries []RecipeEntry
	seq     int
}

// NewRecipe 创建配方收集器。path 为空时 Flush 不落盘（用于测试）。
func NewRecipe(path string) *Recipe { return &Recipe{path: path} }

// Add 把一次成功 stage 里的 shell 命令追加进配方。
func (r *Recipe) Add(container string, stage *contracts.Stage, attempt int,
	mounts []contracts.Mount, records []agent.ToolRecord) {
	if r == nil || stage == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	seen := map[string]bool{}
	for _, rec := range records {
		if rec.Name != "shell" || rec.Error != "" {
			continue
		}
		var args struct {
			Command    string `json:"command"`
			Kind       string `json:"kind"`
			Dockerfile string `json:"dockerfile"`
			Purpose    string `json:"purpose"`
		}
		if err := json.Unmarshal([]byte(rec.Args), &args); err != nil {
			continue
		}
		cmd := strings.TrimSpace(args.Command)
		if cmd == "" {
			continue
		}
		// 只收**成功**的命令。判成功用工具回传的结构化退出码，不去猜文本。
		if !commandSucceeded(rec) {
			continue
		}
		// 同一 stage 内完全相同的命令只留第一次：worker 常重复探路，
		// 重复写进配方会在导出时产生无意义的重复层。
		if seen[cmd] {
			continue
		}
		seen[cmd] = true
		r.seq++
		r.entries = append(r.entries, RecipeEntry{
			Seq:        r.seq,
			Container:  container,
			Stage:      stage.ID,
			Attempt:    attempt,
			Phase:      stage.Phase,
			Kind:       commandKind(rec, args.Kind),
			Dockerfile: commandDockerfileHint(rec, args.Dockerfile),
			Command:    cmd,
			Purpose:    strings.TrimSpace(args.Purpose),
			UsesMounts: matchMounts(cmd, mounts),
			Ts:         time.Now().Format(time.RFC3339),
		})
	}
}

// commandKind 取命令意图：优先用工具写入的结构化元数据，其次用参数里的 kind。
//
// 取不到就返回空串——那表示记录来自旧版本，导出时回退到启发式判断。
func commandKind(rec agent.ToolRecord, fromArgs string) string {
	if k := strings.TrimSpace(rec.Meta["kind"]); k != "" {
		return k
	}
	return strings.ToLower(strings.TrimSpace(fromArgs))
}

// commandDockerfileHint 取 worker 对「是否进 Dockerfile」的标注。
// 优先级：工具结构化元数据 > 参数 > 空（旧配方，导出时视为 unsure）。
func commandDockerfileHint(rec agent.ToolRecord, fromArgs string) string {
	if k := strings.TrimSpace(rec.Meta["dockerfile"]); k != "" {
		return strings.ToLower(k)
	}
	return strings.ToLower(strings.TrimSpace(fromArgs))
}

// commandSucceeded 判断一条命令是否算「执行成功」。
//
// 优先用工具写入的结构化元数据（exit）；没有时退回解析输出首行的 exit=，
// 兼容旧记录。两条路都拿不到就当作未成功——宁可少记，也不要让失败的试错
// 混进导出产物。
func commandSucceeded(rec agent.ToolRecord) bool {
	if v, ok := rec.Meta["exit"]; ok {
		return strings.TrimSpace(v) == "0"
	}
	first := rec.Output
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	return strings.Contains(first, " exit=0 ")
}

// matchMounts 找出命令里引用到的容器内挂载路径。
//
// 导出时靠它决定「哪些物料要 COPY、COPY 到哪」：
// 例如命令里出现 /src/httpd-2.4.49.tar.gz，就把该物料 COPY 到 /src/。
func matchMounts(cmd string, mounts []contracts.Mount) []string {
	var used []string
	for _, m := range mounts {
		if m.To == "" {
			continue
		}
		if strings.Contains(cmd, m.To) {
			used = append(used, m.To)
		}
	}
	return used
}

// Retain 只保留指定容器上「仍然有效」的 stage 记录，返回被丢弃的条数。
//
// 回滚时调用：容器被重建回某个快照后，快照点之后那些 stage 的命令产物已经不存在，
// 留在配方里会让导出的 Dockerfile 多出无效步骤。
func (r *Recipe) Retain(container string, keepStages map[string]bool) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	kept := make([]RecipeEntry, 0, len(r.entries))
	dropped := 0
	for _, e := range r.entries {
		if e.Container == container && !keepStages[e.Stage] {
			dropped++
			continue
		}
		kept = append(kept, e)
	}
	r.entries = kept
	return dropped
}

// Entries 返回当前有效条目（按写入顺序）。
func (r *Recipe) Entries() []RecipeEntry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RecipeEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// Flush 把配方整份写回文件（JSONL，一行一条）。
//
// 整份重写而不是追加：回滚会让尾部记录失效，追加式写入无法表达「作废」。
func (r *Recipe) Flush() error {
	if r == nil || r.path == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, e := range r.entries {
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(line)
		b.WriteString("\n")
	}
	return os.WriteFile(r.path, []byte(b.String()), 0o644)
}
