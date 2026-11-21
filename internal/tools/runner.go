package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// JobStatus 是后台任务状态。
type JobStatus string

const (
	JobRunning JobStatus = "running"
	JobDone    JobStatus = "done"
	JobFailed  JobStatus = "failed"
)

// Job 是一次后台工具执行。
type Job struct {
	ID        string
	Tool      string
	Status    JobStatus
	Output    string
	Error     string
	StartedAt time.Time
	EndedAt   time.Time
}

// Runner 把慢工具放到后台执行，让智能体在等待期间继续做别的事。
//
// 设计上刻意保持极简：只提供 Submit / Poll，不做优先级、不做并发上限之外的控制。
// 并发上限由 MaxConcurrent 约束，防止模型一口气提交几十个下载。
type Runner struct {
	ctx     context.Context
	timeout time.Duration
	maxConc int

	mu    sync.Mutex
	seq   int
	jobs  map[string]*Job
	order []string
	reg   *Registry
}

// NewRunner 创建后台执行器。ctx 结束时所有未完成任务被取消。
func NewRunner(ctx context.Context, timeout time.Duration, maxConcurrent int) *Runner {
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	return &Runner{
		ctx:     ctx,
		timeout: timeout,
		maxConc: maxConcurrent,
		jobs:    map[string]*Job{},
	}
}

// Bind 绑定工具注册表（注册表里包含后台工具本身，所以分两步）。
func (r *Runner) Bind(reg *Registry) { r.reg = reg }

// Submit 提交一次后台执行，立即返回任务号。
func (r *Runner) Submit(toolName string, args json.RawMessage) (string, error) {
	if r.reg == nil {
		return "", fmt.Errorf("后台执行器未绑定工具注册表")
	}
	tool, ok := r.reg.Get(toolName)
	if !ok {
		return "", fmt.Errorf("未知工具: %s", toolName)
	}
	if !tool.Slow() {
		return "", fmt.Errorf("工具 %s 不是慢操作，直接同步调用即可", toolName)
	}
	if r.runningCount() >= r.maxConc {
		return "", fmt.Errorf("后台任务已达并发上限 %d，请先 poll 已有任务", r.maxConc)
	}

	r.mu.Lock()
	r.seq++
	id := fmt.Sprintf("job-%d", r.seq)
	r.jobs[id] = &Job{ID: id, Tool: toolName, Status: JobRunning, StartedAt: time.Now()}
	r.order = append(r.order, id)
	r.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(r.ctx, r.timeout)
		defer cancel()
		out, err := tool.Run(ctx, args)

		r.mu.Lock()
		defer r.mu.Unlock()
		job := r.jobs[id]
		job.EndedAt = time.Now()
		if err != nil {
			job.Status = JobFailed
			job.Error = err.Error()
		} else {
			job.Status = JobDone
			job.Output = out
		}
	}()
	return id, nil
}

func (r *Runner) runningCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, j := range r.jobs {
		if j.Status == JobRunning {
			n++
		}
	}
	return n
}

// Poll 查询任务状态。
func (r *Runner) Poll(id string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return Job{}, false
	}
	return *j, true
}

// List 列出所有任务（按提交顺序）。
func (r *Runner) List() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Job, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, *r.jobs[id])
	}
	return out
}

// RunningJobs 返回仍在运行的任务数。
func (r *Runner) RunningJobs() int { return r.runningCount() }

// -----------------------------------------------------------------------------
// background_run：把慢工具丢到后台
// -----------------------------------------------------------------------------

type bgRunArgs struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

// BackgroundRunTool 在后台执行一个慢工具。
type BackgroundRunTool struct{ runner *Runner }

// NewBackgroundRunTool 创建 background_run。
func NewBackgroundRunTool(runner *Runner) *BackgroundRunTool {
	return &BackgroundRunTool{runner: runner}
}

func (t *BackgroundRunTool) Name() string { return "background_run" }
func (t *BackgroundRunTool) Slow() bool   { return false }
func (t *BackgroundRunTool) Description() string {
	return "把一个慢工具（web_fetch / web_search / download / unpack / git_clone）放到后台执行，" +
		"立即返回任务号。之后用 background_poll 取结果。适合同时并行取多个物料。"
}

func (t *BackgroundRunTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"tool":{"type":"string","description":"要后台执行的工具名"},` +
		`"args":{"type":"object","description":"该工具的参数对象"}},` +
		`"required":["tool","args"]}`
}

func (t *BackgroundRunTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a bgRunArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	id, err := t.runner.Submit(a.Tool, a.Args)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已提交后台任务 %s（工具=%s）。用 background_poll 查询进度。", id, a.Tool), nil
}

// -----------------------------------------------------------------------------
// background_poll：查询后台任务
// -----------------------------------------------------------------------------

type bgPollArgs struct {
	JobID       string `json:"job_id"`
	WaitSeconds int    `json:"wait_seconds"`
}

// BackgroundPollTool 查询后台任务结果。
//
// 它会**等待**任务完成（默认最多 45 秒）再返回，因此模型不需要反复轮询——
// 反复轮询是实测中出现过的浪费步数的主要来源。
type BackgroundPollTool struct{ runner *Runner }

// NewBackgroundPollTool 创建 background_poll。
func NewBackgroundPollTool(runner *Runner) *BackgroundPollTool {
	return &BackgroundPollTool{runner: runner}
}

func (t *BackgroundPollTool) Name() string { return "background_poll" }
func (t *BackgroundPollTool) Slow() bool   { return false }
func (t *BackgroundPollTool) Description() string {
	return "查询后台任务状态，并会等待任务完成（默认最多 45 秒）后返回结果。" +
		"job_id 留空时列出全部任务。**不要连续反复调用它来轮询**，它本身就会等待。"
}

func (t *BackgroundPollTool) Schema() string {
	return `{"type":"object","properties":{` +
		`"job_id":{"type":"string","description":"任务号，留空则列出全部任务"},` +
		`"wait_seconds":{"type":"integer","description":"最多等待秒数，默认 45，上限 120"}},` +
		`"required":[]}`
}

func (t *BackgroundPollTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var a bgPollArgs
	if err := decodeArgs(raw, &a); err != nil {
		return "", err
	}
	if a.JobID == "" {
		jobs := t.runner.List()
		if len(jobs) == 0 {
			return "（还没有后台任务）", nil
		}
		var b []string
		for _, j := range jobs {
			b = append(b, fmt.Sprintf("%s tool=%s status=%s", j.ID, j.Tool, j.Status))
		}
		return joinLines(b), nil
	}
	if _, ok := t.runner.Poll(a.JobID); !ok {
		return "", fmt.Errorf("没有这个任务号: %s", a.JobID)
	}

	wait := a.WaitSeconds
	if wait <= 0 {
		wait = 45
	}
	if wait > 120 {
		wait = 120
	}
	deadline := time.Now().Add(time.Duration(wait) * time.Second)

	for {
		job, ok := t.runner.Poll(a.JobID)
		if !ok {
			return "", fmt.Errorf("没有这个任务号: %s", a.JobID)
		}
		switch job.Status {
		case JobFailed:
			return fmt.Sprintf("%s 失败（工具=%s）: %s", job.ID, job.Tool, job.Error), nil
		case JobDone:
			return fmt.Sprintf("%s 完成（工具=%s）:\n%s", job.ID, job.Tool, job.Output), nil
		}
		if time.Now().After(deadline) {
			return fmt.Sprintf("%s 仍在运行（工具=%s，已耗时 %s）。请先做其它事情，稍后再查一次，不要连续轮询。",
				job.ID, job.Tool, time.Since(job.StartedAt).Round(time.Second)), nil
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func joinLines(items []string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += "\n"
		}
		out += s
	}
	return out
}
