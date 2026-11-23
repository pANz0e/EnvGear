package contracts

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// NodeState 是图节点的运行状态。
//
// 注意：没有 "Ready" 这个状态。「就绪」是一个查询结果（前驱是否满足），
// 不是存储的状态——把它做成状态就要在每次前驱变化时推送更新，徒增复杂度。
// 派发循环用 Ready() 查一次即可。
type NodeState int

const (
	// NodePending 是初始状态：等待前驱。
	NodePending NodeState = iota
	// NodeRunning 表示已派发给 worker，正在执行。
	NodeRunning
	// NodePassed 表示探针全部通过（soft 失败不算）。
	NodePassed
	// NodeSkipped 表示前置检查已满足，整段跳过；对下游等价于通过。
	NodeSkipped
	// NodeFailed 表示本次尝试失败，等待修复决策。
	NodeFailed
	// NodeBlocked 表示上游被放弃，本节点不再尝试。
	NodeBlocked
)

// String 返回可读状态名。
func (s NodeState) String() string {
	switch s {
	case NodePending:
		return "pending"
	case NodeRunning:
		return "running"
	case NodePassed:
		return "passed"
	case NodeSkipped:
		return "skipped"
	case NodeFailed:
		return "failed"
	case NodeBlocked:
		return "blocked"
	default:
		return "unknown"
	}
}

// Satisfied 表示该状态对下游算「已满足」。
func (s NodeState) Satisfied() bool {
	return s == NodePassed || s == NodeSkipped
}

// ProbeResult 是一次探针执行的观测与判定结果。
type ProbeResult struct {
	Cmd      string
	Passed   bool
	Soft     bool
	ExitCode int
	TimedOut bool
	Reason   string
	Observed string
	Evidence string
	Duration time.Duration
}

// StageOutcome 是一次 stage 执行（worker + 探针）的完整结果。
type StageOutcome struct {
	StageID string
	Probes  []ProbeResult
	Passed  bool
	Notes   string
}

// Node 是图中的一个节点：一个 stage 加上它的运行期信息。
type Node struct {
	Stage *Stage

	// Deps 是前驱 ID，Dependents 是后继 ID（物化时补出来的反向边）。
	Deps       []string
	Dependents []string

	State NodeState

	// Round 是当前修复轮次，Attempts 是累计尝试次数。
	Round    int
	Attempts int

	// Snapshot 是该 stage 成功后拍下的镜像标签，用于回滚。
	Snapshot string

	// LastReport 是上一次失败的原因，重试时附给 worker 作为上下文。
	LastReport string
	// LastProbes 是最近一次探针结果，供证据包与报告使用。
	LastProbes []ProbeResult
}

// StageGraph 是 stages 的运行期物化形态。
//
// 声明形（Guide.Stages）只有前驱与业务字段；这里凭空补出四样东西：
// 反向边、稳定拓扑序、运行状态、按容器索引。它们都是运行期才需要的。
type StageGraph struct {
	// mu 保护所有状态变更：派发循环与多个容器 goroutine 会并发访问图。
	mu       sync.Mutex
	order    []string
	nodes    map[string]*Node
	byTarget map[string][]string
}

// Materialize 把计划里的 stages 物化成可执行的图。
//
// 会在以下情况返回错误：stage 缺 ID、ID 重复、依赖不存在的节点、依赖成环。
// 其中大部分计划校验器已经查过，这里是二次保险——图自己必须自洽，才能拿它跑调度。
func Materialize(g *Guide) (*StageGraph, error) {
	if g == nil {
		return nil, fmt.Errorf("计划为空，无法物化")
	}
	graph := &StageGraph{
		nodes:    make(map[string]*Node, len(g.Stages)),
		byTarget: map[string][]string{},
	}

	for i := range g.Stages {
		s := &g.Stages[i]
		if strings.TrimSpace(s.ID) == "" {
			return nil, fmt.Errorf("第 %d 个 stage 缺少 id", i+1)
		}
		if _, dup := graph.nodes[s.ID]; dup {
			return nil, fmt.Errorf("stage id 重复: %s", s.ID)
		}
		graph.nodes[s.ID] = &Node{
			Stage: s,
			Deps:  append([]string(nil), s.Depends...),
			State: NodePending,
		}
	}

	// 补反向边。
	for id, n := range graph.nodes {
		for _, dep := range n.Deps {
			parent, ok := graph.nodes[dep]
			if !ok {
				return nil, fmt.Errorf("stage %s 依赖不存在的 stage %s", id, dep)
			}
			parent.Dependents = append(parent.Dependents, id)
		}
	}
	for _, n := range graph.nodes {
		sort.Strings(n.Dependents)
	}

	order, err := topoOrder(graph.nodes)
	if err != nil {
		return nil, err
	}
	graph.order = order

	for _, id := range order {
		t := graph.nodes[id].Stage.Target
		graph.byTarget[t] = append(graph.byTarget[t], id)
	}
	return graph, nil
}

// topoOrder 用 Kahn 算法算稳定拓扑序：同层按 ID 字典序取出，
// 保证同一份计划每次得到相同的顺序（可复现、可评测）。
func topoOrder(nodes map[string]*Node) ([]string, error) {
	indeg := make(map[string]int, len(nodes))
	for id, n := range nodes {
		indeg[id] = len(n.Deps)
	}

	var ready []string
	for id, d := range indeg {
		if d == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)

	order := make([]string, 0, len(nodes))
	for len(ready) > 0 {
		sort.Strings(ready)
		id := ready[0]
		ready = ready[1:]
		order = append(order, id)
		for _, child := range nodes[id].Dependents {
			indeg[child]--
			if indeg[child] == 0 {
				ready = append(ready, child)
			}
		}
	}

	if len(order) != len(nodes) {
		var missing []string
		for id := range nodes {
			found := false
			for _, o := range order {
				if o == id {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, id)
			}
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("stage 依赖成环，无法排出拓扑序；涉及的 stage: %s",
			strings.Join(missing, ", "))
	}
	return order, nil
}

// Order 返回稳定拓扑序。
func (g *StageGraph) Order() []string { return append([]string(nil), g.order...) }

// Node 按 ID 取节点。
func (g *StageGraph) Node(id string) (*Node, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n, ok := g.nodes[id]
	return n, ok
}

// Nodes 按拓扑序返回全部节点。
func (g *StageGraph) Nodes() []*Node {
	out := make([]*Node, 0, len(g.order))
	for _, id := range g.order {
		out = append(out, g.nodes[id])
	}
	return out
}

// Targets 返回计划里出现过的执行目标（容器名与 "@control"），按字典序。
func (g *StageGraph) Targets() []string {
	out := make([]string, 0, len(g.byTarget))
	for t := range g.byTarget {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// StageIDsIn 返回某个执行目标上的节点，按拓扑序。
func (g *StageGraph) StageIDsIn(target string) []string {
	return append([]string(nil), g.byTarget[target]...)
}

// Ready 返回当前可执行的节点，按拓扑序排列。
//
// 判定只看**直接前驱**是否已满足——不做传递闭包。前驱能变成 Passed，
// 就说明它自己的前驱早已满足，所以这个条件天然覆盖整条上游链。
func (g *StageGraph) Ready() []*Node {
	var out []*Node
	for _, id := range g.order {
		n := g.nodes[id]
		if n.State != NodePending {
			continue
		}
		if g.depsSatisfied(n) {
			out = append(out, n)
		}
	}
	return out
}

func (g *StageGraph) depsSatisfied(n *Node) bool {
	for _, dep := range n.Deps {
		d, ok := g.nodes[dep]
		if !ok {
			return false
		}
		if !d.State.Satisfied() {
			return false
		}
	}
	return true
}

// RunningIn 判断某个执行目标上是否已有节点在跑。
// 一个容器同时只能跑一个 stage —— 这是「一个容器一个长会话 worker」的硬约束。
func (g *StageGraph) RunningIn(target string) bool {
	for _, id := range g.byTarget[target] {
		if g.nodes[id].State == NodeRunning {
			return true
		}
	}
	return false
}

// PendingIn 判断某个执行目标上是否有待执行或待修复的节点。
func (g *StageGraph) PendingIn(target string) bool {
	for _, id := range g.byTarget[target] {
		switch g.nodes[id].State {
		case NodePending, NodeRunning, NodeFailed:
			return true
		}
	}
	return false
}

// MarkRunning 把节点标记为运行中。
func (g *StageGraph) MarkRunning(id string) error {
	n, ok := g.nodes[id]
	if !ok {
		return fmt.Errorf("没有这个 stage: %s", id)
	}
	switch n.State {
	case NodePending, NodeFailed:
	default:
		return fmt.Errorf("stage %s 当前状态是 %s，不能开始执行", id, n.State)
	}
	n.State = NodeRunning
	n.Attempts++
	return nil
}

// MarkSkipped 标记为「前置检查已满足，整段跳过」。
func (g *StageGraph) MarkSkipped(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[id]; ok {
		n.State = NodeSkipped
		n.LastProbes = nil
		n.LastReport = ""
	}
}

// MarkPassed 标记为通过，并记录快照与探针结果。
func (g *StageGraph) MarkPassed(id, snapshot string, probes []ProbeResult) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[id]; ok {
		n.State = NodePassed
		n.Snapshot = snapshot
		n.LastProbes = probes
		n.LastReport = ""
	}
}

// MarkFailed 标记本次尝试失败，并把原因留作重试时的上下文。
func (g *StageGraph) MarkFailed(id, report string, probes []ProbeResult) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[id]; ok {
		n.State = NodeFailed
		n.LastReport = report
		n.LastProbes = probes
	}
}

// Requeue 把失败节点放回待执行，进入下一轮修复。
func (g *StageGraph) Requeue(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[id]; ok && n.State == NodeFailed {
		n.State = NodePending
		n.Round++
	}
}

// Block 表示放弃该节点，并把阻塞沿依赖链传播下去。
// 返回本次被连带阻塞的节点 ID（按拓扑序）。
func (g *StageGraph) Block(id string) []string {
	n, ok := g.nodes[id]
	if !ok {
		return nil
	}
	n.State = NodeBlocked
	var blocked []string
	seen := map[string]bool{id: true}

	var walk func(cur string)
	walk = func(cur string) {
		for _, childID := range g.nodes[cur].Dependents {
			if seen[childID] {
				continue
			}
			child := g.nodes[childID]
			// 已经通过或跳过的节点不该被上游拖累（它的前驱当时是满足的）。
			if child.State.Satisfied() || child.State == NodeBlocked {
				continue
			}
			seen[childID] = true
			child.State = NodeBlocked
			blocked = append(blocked, childID)
			walk(childID)
		}
	}
	walk(id)
	sort.Slice(blocked, func(i, j int) bool { return g.indexOf(blocked[i]) < g.indexOf(blocked[j]) })
	return blocked
}

func (g *StageGraph) indexOf(id string) int {
	for i, o := range g.order {
		if o == id {
			return i
		}
	}
	return len(g.order)
}

// AllSettled 判断是否已经没有「待执行 / 在跑 / 待修复」的节点。
func (g *StageGraph) AllSettled() bool {
	for _, n := range g.nodes {
		switch n.State {
		case NodePending, NodeRunning, NodeFailed:
			return false
		}
	}
	return true
}

// AllPassed 判断是否所有节点都已满足（通过或跳过）。
func (g *StageGraph) AllPassed() bool {
	for _, n := range g.nodes {
		if !n.State.Satisfied() {
			return false
		}
	}
	return true
}

// Progress 返回 (已完成, 总数)。
func (g *StageGraph) Progress() (done, total int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, n := range g.nodes {
		if n.State.Satisfied() {
			done++
		}
	}
	return done, len(g.nodes)
}

// ByState 按状态筛选节点 ID，按拓扑序。
func (g *StageGraph) ByState(state NodeState) []string {
	var out []string
	for _, id := range g.order {
		if g.nodes[id].State == state {
			out = append(out, id)
		}
	}
	return out
}

// SnapshotPoints 返回最近一个成功节点的快照标签，用于回滚到「最近干净状态」。
func (g *StageGraph) SnapshotPoints() []string {
	var out []string
	for _, id := range g.order {
		if n := g.nodes[id]; n.Snapshot != "" && n.State.Satisfied() {
			out = append(out, n.Snapshot)
		}
	}
	return out
}

// LatestSnapshot 返回拓扑序里最后一个成功快照；没有则返回空串。
func (g *StageGraph) LatestSnapshot() string {
	points := g.SnapshotPoints()
	if len(points) == 0 {
		return ""
	}
	return points[len(points)-1]
}

// Summary 渲染一段人类可读的图状态，便于日志与报告。
func (g *StageGraph) Summary() string {
	var b strings.Builder
	done, total := g.Progress()
	fmt.Fprintf(&b, "%d/%d 已完成\n", done, total)
	for _, id := range g.order {
		n := g.nodes[id]
		fmt.Fprintf(&b, "  %-6s %-10s target=%s", id, n.State, n.Stage.Target)
		if n.Round > 0 {
			fmt.Fprintf(&b, " round=%d", n.Round)
		}
		if n.LastReport != "" {
			fmt.Fprintf(&b, "  last=%s", clipText(n.LastReport, 80))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func clipText(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
