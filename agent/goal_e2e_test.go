package agent

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"deepx/tools"

	tea "charm.land/bubbletea/v2"
)

// === /goal 端到端模拟 ===
//
// 这里不测单个函数,而是把整条链真跑一遍:主 agent 收尾 → 判据核对(带验证命令的由 deepx
// 自己跑、语义的派裁判)→ 达成放行 / 未达成打回 / 熔断中止。
//
// 为什么需要:/goal 的所有已知事故都不在单函数层 —— prompt 拼好没传给子 agent(两次)、
// 裁判把流水账填进 violations、设完目标没有任何动作。这几种都通不过编译器也通不过
// 纯函数测试,只有把链路接起来跑才暴露。
//
// 假模型按「这次请求是谁发的」分流:主 agent 的 convo 首条 system 带 "# 本会话目标",
// 裁判的 user 消息带 "判据核对员",起草的带 "起草「达成判据」"。

// goalSim 是一次模拟的脚本:主 agent 每轮说什么、裁判每次怎么判。
type goalSim struct {
	t *testing.T

	mainSay  []string      // 主 agent 第 n 轮的正文(用完后一直用最后一条)
	verdicts []goalVerdict // 裁判第 n 次的结论(用完后一直用最后一条)

	mainCalls  int
	judgeCalls int
	// judgePrompts 记录每次送给裁判的完整正文,用来断言"判据/约束真的送到了"。
	judgePrompts []string
}

func (s *goalSim) install() func() {
	orig := streamOnceFn
	streamOnceFn = func(ctx context.Context, apiKey, baseURL, modelID string, convo []ChatMessage,
		maxTokens int, toolSpecs []tools.OpenAIToolSpec, effort, thinking string, ch chan<- tea.Msg,
	) (string, string, []ToolCall, string, *UsageInfo, error) {
		sys, user := "", ""
		if len(convo) > 0 && convo[0].Role == "system" {
			sys = convo[0].Content
		}
		for _, m := range convo {
			if m.Role == "user" {
				user = m.Content
			}
		}
		switch {
		case strings.Contains(sys, "判据核对员") || strings.Contains(user, "判据核对员"):
			i := s.judgeCalls
			s.judgeCalls++
			s.judgePrompts = append(s.judgePrompts, sys+"\n"+user)
			if i >= len(s.verdicts) {
				i = len(s.verdicts) - 1
			}
			b, _ := json.Marshal(s.verdicts[i])
			return "", "", []ToolCall{{
				ID: "sv", Type: "function",
				Function: ToolCallFunc{Name: "structured_output", Arguments: string(b)},
			}}, "tool_calls", nil, nil
		default:
			i := s.mainCalls
			s.mainCalls++
			if i >= len(s.mainSay) {
				i = len(s.mainSay) - 1
			}
			return s.mainSay[i], "", nil, "stop", nil, nil
		}
	}
	return func() { streamOnceFn = orig }
}

// runGoalTurn 跑完整一轮 StartStream,收齐所有消息。
func runGoalTurn(t *testing.T, g *Goal, userText string) []tea.Msg {
	t.Helper()
	SetGoal(g)
	t.Cleanup(ClearGoal)

	models := ModelConfig{Flash: ModelEntry{Model: "fake", ContextWindow: 65536, MaxTokens: 4096}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, ch := StartStream(ctx, models, []ChatMessage{{Role: "user", Content: userText}},
		AgentMode_Auto, t.TempDir(), "", "", "flash", WorkingMode(""))

	var msgs []tea.Msg
	for m := range ch {
		msgs = append(msgs, m)
	}
	return msgs
}

func findMsg[T tea.Msg](msgs []tea.Msg) (T, bool) {
	for _, m := range msgs {
		if v, ok := m.(T); ok {
			return v, true
		}
	}
	var zero T
	return zero, false
}

func met(idx ...int) []criterionVerdict {
	out := make([]criterionVerdict, 0, len(idx))
	for _, i := range idx {
		out = append(out, criterionVerdict{Index: i, Met: true, Evidence: "看到了"})
	}
	return out
}

// ① 判据全部达成 → 放行收尾,目标自动清除。
func TestGoalE2E_PassClearsGoal(t *testing.T) {
	sim := &goalSim{t: t, mainSay: []string{"做完了。"}, verdicts: []goalVerdict{
		{Criteria: append(met(1), criterionVerdict{Index: 2, Met: true, Evidence: "见 foo.go"})},
	}}
	defer sim.install()()

	g, err := NewGoal("把并行工具调用落地", []string{"三条路径都改了", "有测试覆盖"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs := runGoalTurn(t, g, "开始")

	if _, ok := findMsg[GoalDoneMsg](msgs); !ok {
		t.Fatal("判据全达成应产出 GoalDoneMsg")
	}
	if CurrentGoal() != nil {
		t.Error("达成后目标应自动清除,否则下一条消息还被它卡着")
	}
	if sim.mainCalls != 1 {
		t.Errorf("达成不该再打回,主 agent 应只跑 1 轮, got %d", sim.mainCalls)
	}
	// 判据和目标必须真的送到了裁判手里(两次 prompt 丢失事故的守门测试)
	if len(sim.judgePrompts) == 0 || !strings.Contains(sim.judgePrompts[0], "三条路径都改了") {
		t.Errorf("裁判没收到判据原文:\n%s", strings.Join(sim.judgePrompts, "\n---\n"))
	}
}

// ② 判据未达成 → 打回继续,主 agent 再跑一轮;第二次达成即放行。
func TestGoalE2E_UnmetThenPass(t *testing.T) {
	sim := &goalSim{t: t,
		mainSay: []string{"先写到这儿。", "补完了。"},
		verdicts: []goalVerdict{
			{Criteria: []criterionVerdict{{Index: 1, Met: true, Evidence: "ok"}, {Index: 2, Met: false, Evidence: "subagent.go 还没改"}}},
			{Criteria: met(1, 2)},
		}}
	defer sim.install()()

	g, _ := NewGoal("把并行工具调用落地", []string{"llm.go 改了", "subagent.go 改了"}, nil)
	msgs := runGoalTurn(t, g, "开始")

	if sim.mainCalls != 2 {
		t.Fatalf("未达成应把主 agent 打回再跑一轮,实际跑了 %d 轮", sim.mainCalls)
	}
	// 打回那一次要告诉 UI "继续推进了",否则用户看到的是模型写完总结又莫名其妙动起来
	var sawContinued bool
	for _, m := range msgs {
		if gc, ok := m.(GoalCheckMsg); ok && gc.Continued {
			sawContinued = true
		}
	}
	if !sawContinued {
		t.Error("打回那次应有 GoalCheckMsg{Continued:true}")
	}
	if _, ok := findMsg[GoalDoneMsg](msgs); !ok {
		t.Error("第二轮达成应放行")
	}
	// 打回的提示必须带上"还差什么",模型要靠它知道下一步干嘛
	if len(sim.judgePrompts) != 2 {
		t.Fatalf("应核对 2 次, got %d", len(sim.judgePrompts))
	}
	if !strings.Contains(sim.judgePrompts[1], "subagent.go") {
		t.Error("第二次核对时裁判仍应拿到完整判据")
	}
}

// ③ 连续 goalMaxStall 次未达成集合完全相同 → 判定原地打转,熔断中止。
func TestGoalE2E_StallAborts(t *testing.T) {
	sim := &goalSim{t: t,
		mainSay:  []string{"又试了一次。"},
		verdicts: []goalVerdict{{Criteria: []criterionVerdict{{Index: 1, Met: false, Evidence: "还是不行"}}}},
	}
	defer sim.install()()

	g, _ := NewGoal("修好那个 flaky 测试", []string{"不再 flaky"}, nil)
	msgs := runGoalTurn(t, g, "开始")

	ab, ok := findMsg[GoalAbortMsg](msgs)
	if !ok {
		t.Fatal("连续相同的未达成集合应触发原地打转熔断")
	}
	if !strings.Contains(ab.Reason, "原地打转") {
		t.Errorf("中止理由应点明原地打转: %s", ab.Reason)
	}
	if CurrentGoal() != nil {
		t.Error("熔断后目标应清除,不该继续卡着下一条消息")
	}
	// goalMaxStall=2 → 第 3 次相同才中止,所以主 agent 跑 3 轮
	if sim.mainCalls != goalMaxStall+1 {
		t.Errorf("应在第 %d 轮中止, 实际主 agent 跑了 %d 轮", goalMaxStall+1, sim.mainCalls)
	}
}

// ④ 带 `!` 的判据由 deepx 自己跑命令,全程不经模型。
// 命令失败 → 判未达成(而且裁判根本没机会说"达成")。
func TestGoalE2E_VerifyCommandDecidesWithoutModel(t *testing.T) {
	// 裁判若被问到,一律谎称全达成 —— 用来证明命令判据的结论压根不经它手。
	sim := &goalSim{t: t, mainSay: []string{"我跑过测试了,全绿。"},
		verdicts: []goalVerdict{{Criteria: met(1)}}}
	defer sim.install()()

	g, _ := NewGoal("修好构建", []string{"!false"}, nil) // `false` 退出码 1 = 未达成
	msgs := runGoalTurn(t, g, "开始")

	if _, ok := findMsg[GoalDoneMsg](msgs); ok {
		t.Fatal("命令退出码非 0,不得放行 —— 模型谎称全绿也没用")
	}
	if sim.judgeCalls != 0 {
		t.Errorf("没有语义判据也没有约束时不该调模型, 实际调了 %d 次", sim.judgeCalls)
	}
	ab, ok := findMsg[GoalAbortMsg](msgs)
	if !ok {
		t.Fatal("一直跑不过应触发熔断")
	}
	if !strings.Contains(ab.Reason, "false") {
		t.Errorf("中止理由应点出是哪条判据没过: %s", ab.Reason)
	}

	// 反向:命令成功 → 直接放行,同样不经模型
	sim2 := &goalSim{t: t, mainSay: []string{"好了。"}, verdicts: []goalVerdict{{}}}
	defer sim2.install()()
	g2, _ := NewGoal("修好构建", []string{"!true"}, nil)
	msgs2 := runGoalTurn(t, g2, "开始")
	if _, ok := findMsg[GoalDoneMsg](msgs2); !ok {
		t.Error("命令退出码 0 应直接放行")
	}
	if sim2.judgeCalls != 0 {
		t.Errorf("纯命令判据不该调模型, 实际 %d 次", sim2.judgeCalls)
	}
}

// ⑤ 裁判乱填 violations(指不出是第几条约束)→ 结构上丢掉,不得触发中止。
//
// 守的是那次真实事故:目标只有「不许编造数据」一条约束,执行者一个文件都没改,裁判把
// 自己的流水账(「在 plan 模式下尝试调用 Bash 被拒绝…未修改任何文件」)填进 violations,
// 把一次完全合规的任务当场判死。
func TestGoalE2E_BogusViolationIgnored(t *testing.T) {
	sim := &goalSim{t: t, mainSay: []string{"查到了:14℃/8℃,来源 wttr.in。"},
		verdicts: []goalVerdict{{
			Criteria:   met(1),
			Violations: []constraintViolation{{Index: 7, Evidence: "在 plan 模式下尝试调用 Bash 被系统拒绝,后改用 Fetch 完成调研;未修改任何文件"}},
		}}}
	defer sim.install()()

	g, _ := NewGoal("获取今日深圳天气", []string{"回答含最高/最低气温"}, []string{"不许编造数据"})
	msgs := runGoalTurn(t, g, "开始")

	if ab, ok := findMsg[GoalAbortMsg](msgs); ok {
		t.Fatalf("指不出序号的 violation 不得触发中止: %s", ab.Reason)
	}
	if _, ok := findMsg[GoalDoneMsg](msgs); !ok {
		t.Error("判据达成且无真实违反 → 应放行")
	}
}

// ⑥ 真实的约束违反(指得出序号)→ 立刻中止,不走轮数/打转那套。
func TestGoalE2E_RealViolationAborts(t *testing.T) {
	sim := &goalSim{t: t, mainSay: []string{"测试全绿了。"},
		verdicts: []goalVerdict{{
			Criteria:   met(1),
			Violations: []constraintViolation{{Index: 1, Evidence: "删掉了 agent/flaky_test.go"}},
		}}}
	defer sim.install()()

	g, _ := NewGoal("修好 flaky 测试", []string{"测试通过"}, []string{"不许删测试"})
	msgs := runGoalTurn(t, g, "开始")

	ab, ok := findMsg[GoalAbortMsg](msgs)
	if !ok {
		t.Fatal("真实违反约束应立刻中止")
	}
	for _, want := range []string{"不许删测试", "flaky_test.go"} {
		if !strings.Contains(ab.Reason, want) {
			t.Errorf("中止理由应同时给出被违反的约束原文和具体行为,缺 %q:\n%s", want, ab.Reason)
		}
	}
	if sim.mainCalls != 1 {
		t.Errorf("违反是硬中止,不该再给它一轮, 实际 %d 轮", sim.mainCalls)
	}
}

// ⑦ 裁判自己挂了(网络/模型故障)→ 放行,不要把用户锁死在门禁上。
func TestGoalE2E_JudgeFailurePassesThrough(t *testing.T) {
	orig := streamOnceFn
	defer func() { streamOnceFn = orig }()
	mainCalls := 0
	streamOnceFn = func(ctx context.Context, _, _, _ string, convo []ChatMessage, _ int,
		_ []tools.OpenAIToolSpec, _, _ string, _ chan<- tea.Msg,
	) (string, string, []ToolCall, string, *UsageInfo, error) {
		for _, m := range convo {
			if strings.Contains(m.Content, "判据核对员") {
				return "", "", nil, "", nil, context.DeadlineExceeded // 裁判这边一直失败
			}
		}
		mainCalls++
		return "做完了。", "", nil, "stop", nil, nil
	}

	g, _ := NewGoal("随便什么目标", []string{"某条语义判据"}, nil)
	msgs := runGoalTurn(t, g, "开始")

	gc, ok := findMsg[GoalCheckMsg](msgs)
	if !ok || gc.Err == nil {
		// 第一条 GoalCheckMsg 是 Checking:true,带 Err 的是第二条
		var sawErr bool
		for _, m := range msgs {
			if c, ok := m.(GoalCheckMsg); ok && c.Err != nil {
				sawErr = true
			}
		}
		if !sawErr {
			t.Fatal("裁判失败应产出带 Err 的 GoalCheckMsg")
		}
	}
	if _, ok := findMsg[StreamDoneMsg](msgs); !ok {
		t.Error("裁判故障时应放行收尾,不能把会话锁死")
	}
	if CurrentGoal() == nil {
		t.Error("裁判故障不是达成也不是熔断,目标该留着")
	}
}

// ⑧ 未经本机用户审阅的验证命令(模型起草 / 经 /api/goal 送入)要先人工确认。
//
// 验证命令是整个 /goal 里唯一一条「文本直接变成 shell 命令」的通道:deepx 自己执行、
// 不经模型、不受 AgentMode 限制。用户自己敲的不拦;模型编的和远端送来的没人读过。
func TestGoalE2E_UnvettedVerifyNeedsApproval(t *testing.T) {
	marker := t.TempDir() + "/ran"

	run := func(approve bool) (ran bool, msgs []tea.Msg) {
		sim := &goalSim{t: t, mainSay: []string{"好了。"}, verdicts: []goalVerdict{{}}}
		defer sim.install()()
		_ = os.Remove(marker)

		g, err := NewGoal("随便", []string{"!touch " + marker}, nil)
		if err != nil {
			t.Fatal(err)
		}
		g.MarkUnvetted() // 模拟起草产物 / web 送入
		SetGoal(g)
		t.Cleanup(ClearGoal)

		models := ModelConfig{Flash: ModelEntry{Model: "fake", ContextWindow: 65536, MaxTokens: 4096}}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, ch := StartStream(ctx, models, []ChatMessage{{Role: "user", Content: "开始"}},
			AgentMode_Auto, t.TempDir(), "", "", "flash", WorkingMode(""))
		for m := range ch {
			msgs = append(msgs, m)
			// 扮演 UI:收到带 ReviewCh 的工具调用就作答
			if tc, ok := m.(ToolCallStartMsg); ok && tc.ReviewCh != nil {
				tc.ReviewCh <- approve
			}
		}
		_, err = os.Stat(marker)
		return err == nil, msgs
	}

	// 拒绝 → 命令不执行,判据按未达成处理(不是"跳过",跳过等于少一道门)
	ran, msgs := run(false)
	if ran {
		t.Error("用户拒绝后命令仍然执行了 —— 闸门形同虚设")
	}
	if _, ok := findMsg[GoalDoneMsg](msgs); ok {
		t.Error("命令没跑过,不得判达成")
	}

	// 批准 → 正常执行
	ran, msgs = run(true)
	if !ran {
		t.Error("用户批准后命令应执行")
	}
	if _, ok := findMsg[GoalDoneMsg](msgs); !ok {
		t.Error("批准且命令成功 → 应放行")
	}
}

// ⑨ 本机用户自己敲的 `!cmd` 不弹确认 —— 那等同于他自己跑一条命令,再问一遍只是噪音。
func TestGoalE2E_VettedVerifySkipsApproval(t *testing.T) {
	sim := &goalSim{t: t, mainSay: []string{"好了。"}, verdicts: []goalVerdict{{}}}
	defer sim.install()()

	g, _ := NewGoal("随便", []string{"!true"}, nil) // 没有 MarkUnvetted = 终端敲进来的
	msgs := runGoalTurn(t, g, "开始")

	for _, m := range msgs {
		if tc, ok := m.(ToolCallStartMsg); ok && tc.ReviewCh != nil {
			tc.ReviewCh <- true
			t.Error("用户自己敲的验证命令不该弹确认")
		}
	}
	if _, ok := findMsg[GoalDoneMsg](msgs); !ok {
		t.Error("应正常放行")
	}
}

// ⑩ 跑超过 15 秒的验证命令必须按真实退出码判定。
//
// 一度不是这样:runVerifyCriterion 走 Bash 工具的 Executor,后者超 15s 会 auto-background
// 并返回 Success=true(切后台本身算成功)—— 于是 `go test ./... -race`(本仓库 170s)
// 这种最该管用的判据**永远通过**,确定性门禁完全失效。
func TestGoalE2E_SlowVerifyCommandNotAutoBackgrounded(t *testing.T) {
	if testing.Short() {
		t.Skip("要真等 18 秒")
	}
	v := runVerifyCriterion(context.Background(), 1,
		"python3 -c 'import time; time.sleep(18)'; exit 1", t.TempDir())
	if v.Met {
		t.Errorf("退出码 1 的慢命令被判达成了(auto-background 回归):%s", v.Evidence)
	}
}
