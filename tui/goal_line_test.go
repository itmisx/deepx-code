package tui

import (
	"strings"
	"testing"

	"deepx/agent"
	"github.com/charmbracelet/x/ansi"
)

func setTestGoal(t *testing.T, criteria ...string) *agent.Goal {
	t.Helper()
	g, err := agent.NewGoal("把 issue #243 的并行工具调用落地", criteria, nil)
	if err != nil {
		t.Fatal(err)
	}
	agent.SetGoal(g)
	t.Cleanup(agent.ClearGoal)
	return g
}

// TestGoalDisplayLines_NoneWhenNoGoal:没目标就一行都不占 —— 它参与 body 高度核算,
// 凭空占一行会把对话区挤小。
func TestGoalDisplayLines_NoneWhenNoGoal(t *testing.T) {
	agent.ClearGoal()
	if got := (model{}).goalDisplayLines(80); got != nil {
		t.Errorf("无目标时应返回 nil, got %v", got)
	}
}

// TestGoalDisplayLines_ShowsGoalAndProgress:目标常驻一行,并按状态给出进度后缀。
func TestGoalDisplayLines_ShowsGoalAndProgress(t *testing.T) {
	setTestGoal(t, "!go test ./...", "三条路径都改了")

	// 还没核对过 → 0/N。刻意不是裸的 "(2)" —— 同一个括号位置交替出现 "(2)" 和 "(1/2)",
	// 形状一样含义不同,"(2)" 会被读成"第 2 条"。
	lines := model{}.goalDisplayLines(80)
	if len(lines) != 1 {
		t.Fatalf("want 1 line, got %d", len(lines))
	}
	plain := ansi.Strip(lines[0])
	if !strings.Contains(plain, "/goal") || !strings.Contains(plain, "并行工具调用落地") {
		t.Errorf("应含 /goal 与目标文本: %q", plain)
	}
	if !strings.Contains(plain, "(0/2)") {
		t.Errorf("未核对过应显示 (0/2): %q", plain)
	}

	// 核对过 → 达成/总数
	plain = ansi.Strip(model{goalMet: 1, goalTotal: 2}.goalDisplayLines(80)[0])
	if !strings.Contains(plain, "(1/2)") {
		t.Errorf("应显示 (1/2): %q", plain)
	}

	// 核对中 / 起草中 → 文字提示,不显示陈旧的进度数字
	plain = ansi.Strip(model{goalChecking: true, goalMet: 1, goalTotal: 2}.goalDisplayLines(80)[0])
	if strings.Contains(plain, "1/2") {
		t.Errorf("核对中不该显示上一次的进度数字(会让人以为是实时的): %q", plain)
	}
	// 这个目标带验证命令 → 说清在跑命令(Esc 要等当前命令跑完,笼统说"核对中"解释不了这段等待)
	if !strings.Contains(plain, T("goal.checking_cmd")) {
		t.Errorf("带验证命令的核对应说明在跑命令: %q", plain)
	}
	// 纯语义判据的目标 → 普通"核对判据中"
	agent.SetGoal(&agent.Goal{Text: "纯语义目标", Criteria: []agent.Criterion{{Text: "a"}}})
	semantic := ansi.Strip(model{goalChecking: true}.goalDisplayLines(80)[0])
	if !strings.Contains(semantic, T("goal.checking")) {
		t.Errorf("无验证命令时应为普通核对提示: %q", semantic)
	}
	setTestGoal(t, "!go test ./...", "三条路径都改了") // 复原,后面还要用
	plain = ansi.Strip(model{goalDrafting: true}.goalDisplayLines(80)[0])
	if !strings.Contains(plain, T("goal.drafting_short")) {
		t.Errorf("起草中应给文字提示: %q", plain)
	}
}

// TestGoalDisplayLines_NeverOverflows:窄窗口下必须截断而不是把行撑出左列 ——
// 这行和排队区一样逐行锁 leftW,溢出会把分隔线顶歪(对照"控制字符顶歪分割线"那次修复)。
func TestGoalDisplayLines_NeverOverflows(t *testing.T) {
	setTestGoal(t, "!go test ./...", "a", "b")
	for _, w := range []int{20, 34, 50, 80, 120} {
		for _, m := range []model{{}, {goalMet: 1, goalTotal: 3}, {goalChecking: true}} {
			for _, ln := range m.goalDisplayLines(w) {
				if got := ansi.StringWidth(ansi.Strip(ln)); got > w {
					t.Errorf("w=%d: 行宽 %d 溢出: %q", w, got, ansi.Strip(ln))
				}
			}
		}
	}
}

// TestGoalDisplayLines_FlattensNewlines:目标文本里的换行必须压成空格 ——
// 它只占一行,带 \n 会把后续行数算错、整个左列错位。
func TestGoalDisplayLines_FlattensNewlines(t *testing.T) {
	g, err := agent.NewGoal("第一行\n第二行", []string{"!true"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	agent.SetGoal(g)
	t.Cleanup(agent.ClearGoal)
	lines := model{}.goalDisplayLines(80)
	if len(lines) != 1 {
		t.Fatalf("多行目标也必须压成 1 行, got %d", len(lines))
	}
	if strings.Contains(lines[0], "\n") {
		t.Errorf("行内不得含换行: %q", lines[0])
	}
}

// TestGoalLineAppearsWhileDrafting:只给目标、不给判据时要先派子 agent 起草判据,
// 那一步要翻仓库找验证命令,几秒到几十秒。期间 agent.CurrentGoal() 还是 nil ——
// 如果目标行只认它,用户回车后就是干等,体感是"按了没反应"(真实反馈)。
// 所以起草中必须靠 goalDraftText 先把这行亮出来。
func TestGoalLineAppearsWhileDrafting(t *testing.T) {
	agent.ClearGoal() // 没有已生效的目标,只有正在起草的
	m := model{goalDrafting: true, goalDraftText: "获取今日深圳的天气"}
	lines := m.goalDisplayLines(80)
	if len(lines) == 0 {
		t.Fatal("起草中没有任何目标行 —— 用户回车后看不到任何反馈")
	}
	plain := ansi.Strip(lines[0])
	if !strings.Contains(plain, "获取今日深圳的天气") {
		t.Errorf("起草中应显示刚敲进去的目标正文: %q", plain)
	}
	if !strings.Contains(plain, T("goal.drafting_short")) {
		t.Errorf("起草中应标明在起草: %q", plain)
	}
	// 宽度契约同样要守住(这条路径绕过了 g != nil,容易漏)
	for _, w := range []int{20, 34, 80} {
		for _, ln := range m.goalDisplayLines(w) {
			if got := ansi.StringWidth(ansi.Strip(ln)); got > w {
				t.Errorf("w=%d 起草中的目标行溢出: %d 列", w, got)
			}
		}
	}
}

// TestGoalLineDraftOverridesCurrent:已有目标时又设一条新的,起草期间该显示**新**的那条 ——
// 显示旧目标会让人以为命令没生效。
func TestGoalLineDraftOverridesCurrent(t *testing.T) {
	old := setTestGoal(t, "a").Text
	plain := ansi.Strip(model{goalDrafting: true, goalDraftText: "新目标"}.goalDisplayLines(80)[0])
	if strings.Contains(plain, old) || !strings.Contains(plain, "新目标") {
		t.Errorf("起草中应显示新目标: %q", plain)
	}
}

// TestQueuedDisplayLines_NeverOverflows:排队区和目标行一样逐行锁 leftW,
// 溢出会把右边那条分隔线顶歪。原先窄窗口下把可用宽兜到 8,等于主动让它超宽。
func TestQueuedDisplayLines_NeverOverflows(t *testing.T) {
	m := model{queuedInput: []string{
		"这是一条很长的排队消息,长到任何窄窗口都放不下它",
		"第二条", "第三条", "第四条", "第五条", "第六条", "第七条",
	}}
	for _, w := range []int{4, 8, 12, 20, 34, 50, 80} {
		for _, ln := range m.queuedDisplayLines(w) {
			if got := ansi.StringWidth(ansi.Strip(ln)); got > w {
				t.Errorf("w=%d 排队行溢出: %d 列 %q", w, got, ansi.Strip(ln))
			}
		}
	}
}
