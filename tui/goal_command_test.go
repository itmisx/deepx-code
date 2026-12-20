package tui

import (
	"strings"
	"testing"

	"deepx/agent"
)

// TestGoalCommandRegistered 守住 palette.go 文件头要求的「三处同步」:
// 注册表、handleSlashCommand 的分发、/help 正文。漏任一处的表现都是静默的 ——
// palette 里有但不分发 = 命令被当普通消息发给模型;分发了但 /help 没写 = 用户不知道它存在。
func TestGoalCommandRegistered(t *testing.T) {
	var found bool
	for _, c := range slashCommands() {
		if c.name == "/goal" {
			found = true
			if strings.TrimSpace(c.desc) == "" || strings.HasPrefix(c.desc, "cmd.") {
				t.Errorf("/goal 的描述没翻译: %q", c.desc)
			}
		}
	}
	if !found {
		t.Error("/goal 未注册进 slashCommands()")
	}
	// 分发:带参与裸命令都要能被识别成命令(否则会被当普通消息发给模型)
	for _, in := range []string{"/goal", "/goal 目标 -- !go test ./...", "/goal clear"} {
		if !isExactSlashCommand(in) {
			t.Errorf("isExactSlashCommand(%q) = false,命令不会被分发", in)
		}
	}
	// /help 正文
	for _, lang := range []Lang{LangZH, LangEN} {
		SetLang(lang)
		if !strings.Contains(T("help.body"), "/goal") {
			t.Errorf("lang=%v: /help 正文里没有 /goal", lang)
		}
	}
	SetLang(LangZH)
}

// TestGoalNotNeedsArg:/goal 无参时是「展示当前目标」,不该被 slashCommandNeedsArg
// 当成"补全进输入框等用户敲参数"。
func TestGoalNotNeedsArg(t *testing.T) {
	if slashCommandNeedsArg("/goal") {
		t.Error("/goal 无参应直接执行(展示当前目标),不该要求先补参数")
	}
}

// TestGoalDraftI18nKeys:起草流程用到的文案在中英两档都得有 —— 缺键会直接把 key 原文
// 打到用户屏幕上(T() 没有兜底翻译),而这条路径只在"只给目标不给判据"时才走到,容易漏测。
func TestGoalDraftI18nKeys(t *testing.T) {
	keys := []string{
		"goal.drafting_short", "goal.draft_failed", "goal.draft_busy",
	}
	for _, lang := range []Lang{LangZH, LangEN} {
		SetLang(lang)
		for _, k := range keys {
			v := T(k)
			if v == "" || v == k {
				t.Errorf("lang=%v: 文案 %q 缺失(会把 key 原文显示给用户)", lang, k)
			}
		}
	}
	SetLang(LangZH)
}

// TestGoalSetStartsTurn:设定目标后必须**立刻开跑**一轮,而不是干等用户再补一句"开始"。
//
// 这条曾经真的漏过:目标只写进 system prompt,而 system prompt 不触发对话轮;判据核对又挂在
// llm.go 的 len(toolCalls)==0 分支上 —— 没有对话轮就没有核对,表现是"回车后只多了一行标志,
// 然后什么都不发生"。症状极其安静,只能靠测试守。
func TestGoalSetStartsTurn(t *testing.T) {
	defer agent.ClearGoal()
	agent.ClearGoal()

	m := model{chatContent: newChatLog(1 << 20), currentReply: &strings.Builder{}}
	cmd := m.handleGoalCommand("/goal 获取今日深圳的天气 -- 回答里有最高/最低气温")

	if agent.CurrentGoal() == nil {
		t.Fatal("目标没设上")
	}
	if cmd == nil {
		t.Error("设定目标后没有返回启动这一轮的 cmd(= 设完没动静)")
	}
	if !m.streaming {
		t.Error("设定目标后没进入 streaming(= 没真的发起一轮)")
	}
	var sent bool
	for _, h := range m.history {
		if h.Role == "user" && strings.Contains(h.Content, "获取今日深圳的天气") {
			sent = true
		}
	}
	if !sent {
		t.Errorf("目标正文没作为 user 消息发出,history=%+v", m.history)
	}
}

// TestGoalClearDoesNotStartTurn:清除 / 查看目标都不该发起对话轮 —— 它们是查询和撤销,
// 不是下任务。开跑只属于「显式设定」这一条路径。
func TestGoalClearDoesNotStartTurn(t *testing.T) {
	defer agent.ClearGoal()

	for _, arg := range []string{"/goal clear", "/goal"} {
		agent.ClearGoal()
		m := model{chatContent: newChatLog(1 << 20), currentReply: &strings.Builder{}}
		if cmd := m.handleGoalCommand(arg); cmd != nil {
			t.Errorf("%q 不该返回启动一轮的 cmd", arg)
		}
		if m.streaming || len(m.history) != 0 {
			t.Errorf("%q 不该发起对话轮:streaming=%v history=%d", arg, m.streaming, len(m.history))
		}
	}
}

// TestGoalClearAliases:中文界面下用户会敲「/goal 清除」。不认的话那三个字会被当成
// 新目标送去起草判据 —— 想清除却设了个叫"清除"的目标。
func TestGoalClearAliases(t *testing.T) {
	defer agent.ClearGoal()
	for _, arg := range []string{"clear", "CLEAR", " clear ", "清除", "取消", "关闭", "off", "none"} {
		g, err := agent.NewGoal("占位目标", []string{"a"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		agent.SetGoal(g)
		m := model{chatContent: newChatLog(1 << 20), currentReply: &strings.Builder{}}
		m.handleGoalCommand("/goal " + arg)
		if agent.CurrentGoal() != nil {
			t.Errorf("%q 应清除目标", arg)
		}
		if m.streaming {
			t.Errorf("%q 是清除,不该发起一轮", arg)
		}
	}
}

// TestGoalSetResetsProgress:进度属于上一个目标,设新目标必须清零 ——
// 否则刚设的 2 条判据的新目标会顶着旧目标的 (1/3)。
func TestGoalSetResetsProgress(t *testing.T) {
	defer agent.ClearGoal()
	m := model{chatContent: newChatLog(1 << 20), currentReply: &strings.Builder{}, goalMet: 1, goalTotal: 3}
	m.handleGoalCommand("/goal 新目标 -- !true; 另一条")
	if m.goalMet != 0 || m.goalTotal != 0 {
		t.Errorf("设新目标后进度应清零, got %d/%d", m.goalMet, m.goalTotal)
	}
}

// TestGoalBoardSeparatesConstraints:判据和约束语义相反(一个"要达成"、一个"不许做"),
// 看板里必须能一眼区分 —— 直接用 "- " 接在有序列表后面会被读成判据的第三项。
func TestGoalBoardSeparatesConstraints(t *testing.T) {
	g, err := agent.NewGoal("目标", []string{"判据一"}, []string{"不许删测试"})
	if err != nil {
		t.Fatal(err)
	}
	board := renderGoalBoard(g)
	if !strings.Contains(board, "⛔ 不许删测试") {
		t.Errorf("约束应带区分标记:\n%s", board)
	}
	if strings.Contains(board, "\n- 不许删测试") {
		t.Errorf("约束不该和判据用同一种裸列表项:\n%s", board)
	}
}

// TestGoalSetOrdersBubbleBeforeNotice:设目标会把目标正文作为 user 气泡发出去。
// 确认行必须排在气泡**之后** —— 反过来的话 scrollback 读下来是
// 「◆ 目标已设定」→「你说:<目标>」,确认跑到了被确认的那句话前面。
func TestGoalSetOrdersBubbleBeforeNotice(t *testing.T) {
	defer agent.ClearGoal()
	agent.ClearGoal()
	m := model{chatContent: newChatLog(1 << 20), currentReply: &strings.Builder{}}
	m.handleGoalCommand("/goal 把并行工具调用落地 -- !go test ./...")

	segs := m.chatContent.segments
	if len(segs) < 2 {
		t.Fatalf("应有「用户气泡 + 确认行」两段, got %d", len(segs))
	}
	if segs[0].kind != kindUser || !strings.Contains(segs[0].raw, "把并行工具调用落地") {
		t.Errorf("第一段应是目标正文的用户气泡, got kind=%s raw=%q", segs[0].kind, segs[0].raw)
	}
	if segs[1].kind != kindSystem || !strings.Contains(segs[1].raw, "目标已设定") {
		t.Errorf("第二段应是确认行(系统提示), got kind=%s raw=%q", segs[1].kind, segs[1].raw)
	}
}
