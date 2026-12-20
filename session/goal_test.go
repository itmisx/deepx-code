package session

import (
	"os"
	"path/filepath"
	"testing"
)

// /goal 目标按**子会话**(convDir)持久化:不同对话各记各的,缺失返回空串。
// 对照 TestModelPinPerConversation —— 同一个 state.json,同一套语义。
func TestGoalPerConversation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	ws := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := New(ws)
	if err != nil {
		t.Fatal(err)
	}

	if got := m.LoadGoal(); got != "" {
		t.Errorf("初始应为空串,得到 %q", got)
	}

	const g1 = `{"text":"并行工具调用落地","criteria":[{"text":"a","verify":"go test ./..."}]}`
	m.SaveGoal(g1)
	if got := m.LoadGoal(); got != g1 {
		t.Errorf("应逐字节读回,得到 %q", got)
	}

	// 新建对话(/new):不继承上一条对话的目标 —— 否则新对话一开口就被旧目标拦着不让收尾。
	if _, err := m.NewConversation(); err != nil {
		t.Fatal(err)
	}
	if got := m.LoadGoal(); got != "" {
		t.Errorf("新对话不该继承目标,得到 %q", got)
	}

	// 清除 = 存空串
	m.SaveGoal(`{"text":"x"}`)
	m.SaveGoal("")
	if got := m.LoadGoal(); got != "" {
		t.Errorf("空串应表示已清除,得到 %q", got)
	}

	// 与 state.json 里其它字段互不干扰
	m.SaveWorkingMode("openspec")
	m.SaveModelPin("flash")
	m.SaveGoal(g1)
	if got := m.LoadWorkingMode(); got != "openspec" {
		t.Errorf("写 goal 不应覆盖 working_mode,得到 %q", got)
	}
	if got := m.LoadModelPin(); got != "flash" {
		t.Errorf("写 goal 不应覆盖 model_pin,得到 %q", got)
	}
	if got := m.LoadGoal(); got != g1 {
		t.Errorf("goal 应为 %q,得到 %q", g1, got)
	}
}
