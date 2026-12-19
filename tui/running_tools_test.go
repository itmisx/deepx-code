package tui

import "testing"

// === 状态行的并发工具显示(issue #243)===

// TestActiveToolLabel:0 个不显示、1 个显示工具名(与并行化之前一致)、多个显示 "首个 +N"。
func TestActiveToolLabel(t *testing.T) {
	var m model
	if got := m.activeToolLabel(); got != "" {
		t.Errorf("无工具在跑时应为空串, got %q", got)
	}
	m.runningTools = []runningTool{{ID: "call_0", Name: "Read"}}
	if got := m.activeToolLabel(); got != "Read" {
		t.Errorf("单个工具应显示工具名, got %q", got)
	}
	m.runningTools = append(m.runningTools,
		runningTool{ID: "call_1", Name: "Grep"},
		runningTool{ID: "call_2", Name: "Read"},
	)
	if got := m.activeToolLabel(); got != "Read +2" {
		t.Errorf(`并发应显示 "Read +2", got %q`, got)
	}
}

// TestDropRunningTool_ByIDNotName:并发下同名工具会有多个,出列必须按 ID ——
// 按名字删会把还在跑的那个也抹掉,状态行提前变空。
func TestDropRunningTool_ByIDNotName(t *testing.T) {
	m := model{runningTools: []runningTool{
		{ID: "call_0", Name: "Read"},
		{ID: "call_1", Name: "Read"},
		{ID: "call_2", Name: "Read"},
	}}
	m.dropRunningTool("call_1") // 中间那个先回结果
	if len(m.runningTools) != 2 {
		t.Fatalf("want 2 running, got %d", len(m.runningTools))
	}
	if m.runningTools[0].ID != "call_0" || m.runningTools[1].ID != "call_2" {
		t.Errorf("出列错了项: %+v", m.runningTools)
	}
	m.dropRunningTool("call_0")
	m.dropRunningTool("call_2")
	if len(m.runningTools) != 0 {
		t.Errorf("全部回结果后应清空, got %+v", m.runningTools)
	}
}

// TestDropRunningTool_UnknownIDIsNoop:Todo / AskUser 压根没入列(见 ToolCallStartMsg 分支),
// 它们的结果走到 dropRunningTool 是正常的 no-op,不能误删别人。
func TestDropRunningTool_UnknownIDIsNoop(t *testing.T) {
	m := model{runningTools: []runningTool{{ID: "call_0", Name: "Read"}}}
	m.dropRunningTool("call_todo")
	m.dropRunningTool("")
	if len(m.runningTools) != 1 || m.runningTools[0].ID != "call_0" {
		t.Errorf("未知 id 不应改动在跑列表: %+v", m.runningTools)
	}
}
