package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func goalView() *GoalView {
	return &GoalView{
		Text:      "并行工具调用落地",
		Criteria:  []string{"`go test` 退出码为 0", "三条路径都改了"},
		TurnLimit: 20,
	}
}

// TestGoalSnapshot_SurvivesTurnStart:目标**不随开轮清空**。
// plan / step / toolCalls 都是每轮重来的,目标正相反 —— 它存在的意义就是跨轮保持不变,
// 开轮清掉就等于每轮都忘了目标,整个功能作废。
func TestGoalSnapshot_SurvivesTurnStart(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "goal", Goal: goalView()})
	h.Broadcast(Event{Kind: "plan", Plan: []PlanNode{{ID: "1", Title: "x"}}})
	// 开新一轮
	h.Broadcast(Event{Kind: "user_message", Text: "继续"})

	snap := h.SnapshotCopy()
	if len(snap.Plan) != 0 {
		t.Errorf("plan 应在开轮时清空, got %+v", snap.Plan)
	}
	if snap.Goal == nil {
		t.Fatal("目标不该随开轮清空")
	}
	if snap.Goal.Text != "并行工具调用落地" || len(snap.Goal.Criteria) != 2 {
		t.Errorf("目标内容被改坏: %+v", snap.Goal)
	}
}

// TestGoalCheck_UpdatesProgressNotGoal:核对事件只动进度,不动目标本体。
func TestGoalCheck_UpdatesProgressNotGoal(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "goal", Goal: goalView()})

	h.Broadcast(Event{Kind: "goal_check", GoalChecking: true})
	if g := h.SnapshotCopy().Goal; g == nil || !g.Checking {
		t.Fatalf("核对中标志没置上: %+v", g)
	}
	h.Broadcast(Event{Kind: "goal_check", GoalMet: 1, GoalTotal: 2, GoalUnmet: []int{2}})
	g := h.SnapshotCopy().Goal
	if g == nil {
		t.Fatal("目标丢了")
	}
	if g.Checking {
		t.Error("核对结束后 Checking 应归 false")
	}
	if g.Met != 1 || g.Total != 2 || len(g.Unmet) != 1 || g.Unmet[0] != 2 {
		t.Errorf("进度没更新对: %+v", g)
	}
	if g.Text != "并行工具调用落地" || len(g.Criteria) != 2 {
		t.Errorf("核对不该改动目标本体: %+v", g)
	}
}

// TestGoalCleared:空 Goal 的 goal 事件 = 清除(达成 / 熔断 / 手动 clear 都走它)。
func TestGoalCleared(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "goal", Goal: goalView()})
	h.Broadcast(Event{Kind: "goal"})
	if g := h.SnapshotCopy().Goal; g != nil {
		t.Errorf("空 goal 事件应清除目标, got %+v", g)
	}
}

// TestGoalSnapshotCopy_DeepCopies:快照必须深拷 Goal —— apply 会就地改进度字段,
// 共享指针会让已拿到快照的客户端在序列化时读到正在被改的值。
func TestGoalSnapshotCopy_DeepCopies(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "goal", Goal: goalView()})
	snap := h.SnapshotCopy()
	if snap.Goal == nil {
		t.Fatal("no goal")
	}
	h.Broadcast(Event{Kind: "goal_check", GoalMet: 2, GoalTotal: 2})
	if snap.Goal.Met != 0 {
		t.Error("快照里的 Goal 被后续事件改到了 —— 不是深拷")
	}
	// 切片也要深拷
	snap.Goal.Criteria[0] = "TAMPERED"
	if h.SnapshotCopy().Goal.Criteria[0] == "TAMPERED" {
		t.Error("Criteria 切片与 hub 共享底层数组")
	}
}

// TestNoticeEvent:系统提示内联进对话流,且**不**改动 streaming/状态 ——
// 这正是单开 notice 而不复用 error 的原因(error 的语义是"本轮失败")。
func TestNoticeEvent(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "token", Text: "hello"}) // 开一条 assistant 气泡
	h.Broadcast(Event{Kind: "notice", Text: "⚠ 至少要给一条达成判据"})
	h.Broadcast(Event{Kind: "token", Text: "world"})

	snap := h.SnapshotCopy()
	var notices, assistants int
	for _, m := range snap.Messages {
		switch m.Role {
		case "notice":
			notices++
			if m.Content != "⚠ 至少要给一条达成判据" {
				t.Errorf("notice 内容不对: %q", m.Content)
			}
		case "assistant":
			assistants++
		}
	}
	if notices != 1 {
		t.Errorf("want 1 notice, got %d", notices)
	}
	// notice 之后的 token 必须另起一条 assistant,不能续写到 notice 之前那条里
	if assistants != 2 {
		t.Errorf("notice 应打断当前 assistant 气泡,want 2 assistant 消息, got %d", assistants)
	}
}

// TestGoalEndpoint_StructuredFields:/api/goal 收结构化字段,判据里含 " -- " 或 ";"
// 也不会被当成分隔符 —— 这正是不走 `/goal a -- b; c` 文本的原因。
func TestGoalEndpoint_StructuredFields(t *testing.T) {
	var gotText string
	var gotCrit, gotCons []string
	s := &Server{OnSetGoal: func(text string, criteria, constraints []string) {
		gotText, gotCrit, gotCons = text, criteria, constraints
	}}
	body := `{"text":"目标","criteria":["!awk -F';' '{print}' x.csv","判据 -- 带分隔符"],"constraints":["不许删测试"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/goal?t=", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleGoal(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if gotText != "目标" {
		t.Errorf("text = %q", gotText)
	}
	if len(gotCrit) != 2 || gotCrit[0] != "!awk -F';' '{print}' x.csv" {
		t.Errorf("判据里的 ';' 被当分隔符切坏了: %+v", gotCrit)
	}
	if gotCrit[1] != "判据 -- 带分隔符" {
		t.Errorf("判据里的 ' -- ' 被当分隔符切坏了: %+v", gotCrit)
	}
	if len(gotCons) != 1 {
		t.Errorf("constraints = %+v", gotCons)
	}
}

// TestGoalEndpoint_EmptyCriteriaTriggersDraft:判据留空不是错误,是「请按目标起草一版」。
// 端点必须把空数组原样透传给回调,由 TUI 侧决定起草(两个入口共用 agent.NewGoal 的哨兵错误)。
func TestGoalEndpoint_EmptyCriteriaTriggersDraft(t *testing.T) {
	var gotText string
	var gotCrit []string
	called := false
	s := &Server{OnSetGoal: func(text string, criteria, constraints []string) {
		called, gotText, gotCrit = true, text, criteria
	}}
	req := httptest.NewRequest(http.MethodPost, "/api/goal?t=", strings.NewReader(`{"text":"把并行落地","criteria":[]}`))
	rec := httptest.NewRecorder()
	s.handleGoal(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if !called {
		t.Fatal("空判据也应触发回调(由上层起草),不该在端点层拒绝")
	}
	if gotText != "把并行落地" || len(gotCrit) != 0 {
		t.Errorf("text=%q criteria=%+v", gotText, gotCrit)
	}
}
