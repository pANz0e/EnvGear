package agent

import (
	"strings"
	"testing"

	"envgear/internal/llm"
)

func TestEstimateCharsGrowsWithContent(t *testing.T) {
	small := []llm.Message{{Role: llm.RoleUser, Content: "hi"}}
	big := []llm.Message{{Role: llm.RoleUser, Content: strings.Repeat("x", 1000)}}
	if estimateChars(big) <= estimateChars(small) {
		t.Fatal("更长的内容应当估算出更大的体积")
	}
}

func TestLeadingSystem(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "a"},
		{Role: llm.RoleSystem, Content: "b"},
		{Role: llm.RoleUser, Content: "c"},
	}
	if got := leadingSystem(msgs); got != 2 {
		t.Fatalf("应当识别出 2 条系统消息，实际 %d", got)
	}
}

// 这是压缩逻辑里最容易出错的地方：切点不能落在工具消息上，
// 否则会留下没有对应调用的工具结果，请求会被服务商拒绝。
func TestPickCutNeverStartsTailWithToolMessage(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "fs_list"}}},
		{Role: llm.RoleTool, ToolCallID: "1", Name: "fs_list", Content: "r1"},
		{Role: llm.RoleTool, ToolCallID: "2", Name: "fs_grep", Content: "r2"},
		{Role: llm.RoleAssistant, Content: "中间结论"},
		{Role: llm.RoleUser, Content: "继续"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "3", Name: "fs_read"}}},
		{Role: llm.RoleTool, ToolCallID: "3", Name: "fs_read", Content: "r3"},
	}
	head := 2 // 系统 + 任务原文
	for keepRecent := 1; keepRecent <= 4; keepRecent++ {
		cut := pickCut(msgs, head, keepRecent)
		if cut == 0 {
			continue // 表示无法安全压缩，这是允许的结果
		}
		if cut >= len(msgs) {
			t.Fatalf("keepRecent=%d 切点越界", keepRecent)
		}
		if msgs[cut].Role == llm.RoleTool {
			t.Fatalf("keepRecent=%d 切点落在工具消息上（索引 %d），会产生孤立工具结果", keepRecent, cut)
		}
		if cut <= head+1 {
			t.Fatalf("keepRecent=%d 切点太靠前（%d），压缩没有意义", keepRecent, cut)
		}
	}
}

func TestPickCutReturnsZeroWhenNothingToCompact(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "1", Name: "x"}}},
		{Role: llm.RoleTool, ToolCallID: "1", Name: "x", Content: "r"},
	}
	// keepRecent 很大，没有可丢的中间段。
	if cut := pickCut(msgs, 2, 10); cut != 0 {
		t.Fatalf("没有可压缩区间时应返回 0，实际 %d", cut)
	}
}

func TestRepeatGuardBlocksAfterThree(t *testing.T) {
	g := newRepeatGuard()
	for i := 1; i <= 3; i++ {
		if blocked, _ := g.hit("fs_read", `{"path":"a"}`); blocked {
			t.Fatalf("第 %d 次不该被拦", i)
		}
	}
	if blocked, n := g.hit("fs_read", `{"path":"a"}`); !blocked {
		t.Fatal("第 4 次应当被拦")
	} else if n != 4 {
		t.Fatalf("计数应为 4，实际 %d", n)
	}
	// 不同参数不受影响。
	if blocked, _ := g.hit("fs_read", `{"path":"b"}`); blocked {
		t.Fatal("不同参数不该被拦")
	}
}

func TestAllFailed(t *testing.T) {
	if allFailed(nil) {
		t.Fatal("空记录不应算作全失败")
	}
	if !allFailed([]ToolRecord{{Error: "a"}, {Error: "b"}}) {
		t.Fatal("全部带错误应算作全失败")
	}
	if allFailed([]ToolRecord{{Error: "a"}, {}}) {
		t.Fatal("有一条成功就不算全失败")
	}
}
