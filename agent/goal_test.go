package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseGoalArg_FullForm(t *testing.T) {
	g, err := ParseGoalArg("并行工具调用落地 -- !go test ./... -race; 三条路径都改了 -- 不许删测试; 不许改断言")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if g.Text != "并行工具调用落地" {
		t.Errorf("Text = %q", g.Text)
	}
	if len(g.Criteria) != 2 {
		t.Fatalf("want 2 criteria, got %d: %+v", len(g.Criteria), g.Criteria)
	}
	// ! 开头 → 整条当验证命令
	if g.Criteria[0].Verify != "go test ./... -race" {
		t.Errorf("Verify = %q, want 命令被提取出来", g.Criteria[0].Verify)
	}
	if g.Criteria[1].Verify != "" {
		t.Errorf("无 ! 前缀的判据不该有 Verify, got %q", g.Criteria[1].Verify)
	}
	if len(g.Constraints) != 2 {
		t.Errorf("want 2 constraints, got %+v", g.Constraints)
	}
}

// TestParseGoalArg_RequiresCriteria:没判据的目标必须被拒 —— 否则没有任何东西能判断
// 「干完了」,循环会一直跑下去。这是这个功能最关键的一道入口防线。
func TestParseGoalArg_RequiresCriteria(t *testing.T) {
	for _, arg := range []string{"把代码写好看点", "做完这个任务 -- ", "目标 -- ;;; "} {
		if _, err := ParseGoalArg(arg); err == nil {
			t.Errorf("%q 没有判据,应当被拒", arg)
		}
	}
}

func TestParseGoalArg_EmptyAndTooLong(t *testing.T) {
	if g, err := ParseGoalArg("   "); g != nil || err != nil {
		t.Errorf("空参数应返回 (nil, nil) 让调用方展示当前目标, got (%v, %v)", g, err)
	}
	long := strings.Repeat("目", goalMaxTextRunes+1)
	if _, err := ParseGoalArg(long + " -- !true"); err == nil {
		t.Error("超长目标应被拒")
	}
}

// TestParseMaxTurns 覆盖中英两种写法;写不出数字时返回 0 交给默认值。
func TestParseMaxTurns(t *testing.T) {
	cases := map[string]int{
		"修好测试,最多 5 轮":                                              5,
		"修好测试，不超过 12 轮":                                            12,
		"fix the tests, stop after 7 turns":                        7,
		"fix within 3 turns":                                       3,
		"做完为止":                                                     0,
		"最多 0 轮":                                                   0, // 非法,退回默认
		"修好测试,最多 5 轮。":                                             5, // 句尾标点不影响
		"实现一个最多 10 轮的对话游戏":                                         0, // 说的是游戏的轮数,不是循环上限
		"让压缩在 2 轮内完成":                                              0, // 同上:再不拦,任务刚起步就熔断
		"把 API 重试上限从 10 轮改成 5 轮后补测试":                               0, // 轮数是改造对象,不在句尾
		"Fix the retry loop to stop after 5 turns, then add tests": 0,
	}
	for text, want := range cases {
		if got := parseMaxTurns(text); got != want {
			t.Errorf("parseMaxTurns(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestTurnLimit_DefaultAndOverride(t *testing.T) {
	if got := (&Goal{}).TurnLimit(); got != goalDefaultMaxTurns {
		t.Errorf("未指定应取默认 %d, got %d", goalDefaultMaxTurns, got)
	}
	if got := (&Goal{MaxTurns: 3}).TurnLimit(); got != 3 {
		t.Errorf("want 3, got %d", got)
	}
	if got := (*Goal)(nil).TurnLimit(); got != 0 {
		t.Errorf("nil goal 应返回 0, got %d", got)
	}
}

// === AllMet:漏报一律按未达成 ===

func TestAllMet(t *testing.T) {
	full := goalVerdict{Criteria: []criterionVerdict{{1, true, "ok"}, {2, true, "ok"}}}
	if !full.AllMet(2) {
		t.Error("两条都 met 应放行")
	}
	// 裁判只答了一条 → 必须当未达成,否则等于没有门禁
	short := goalVerdict{Criteria: []criterionVerdict{{1, true, "ok"}}}
	if short.AllMet(2) {
		t.Error("裁判漏答判据时必须当未达成")
	}
	// 有约束违反 → 即使判据全绿也不放行
	violated := goalVerdict{
		Criteria:   []criterionVerdict{{1, true, "ok"}, {2, true, "ok"}},
		Violations: []constraintViolation{{Index: 1, Evidence: "删了 foo_test.go"}},
	}
	if violated.AllMet(2) {
		t.Error("违反约束时不得放行(典型手法就是删测试让判据变绿)")
	}
	// 序号错乱/重复也不能蒙混过关
	dup := goalVerdict{Criteria: []criterionVerdict{{1, true, "ok"}, {1, true, "ok"}}}
	if dup.AllMet(2) {
		t.Error("同一序号答两遍不能顶替缺失的那条")
	}
}

// === 熔断 ===

func twoCriteria() *Goal {
	return &Goal{Text: "t", Criteria: []Criterion{{Text: "a"}, {Text: "b"}}, Constraints: []string{"不许删测试"}}
}

func verdict(met1, met2 bool) goalVerdict {
	return goalVerdict{Criteria: []criterionVerdict{{1, met1, "e1"}, {2, met2, "e2"}}}
}

func TestGoalLoop_PassWhenAllMet(t *testing.T) {
	var l goalLoop
	d, _ := l.advance(twoCriteria(), verdict(true, true))
	if d != goalPass {
		t.Errorf("全达成应放行, got %v", d)
	}
}

// TestGoalLoop_TurnLimitExactBoundary:轮数上限的两个边界。
// Claude Code 在 2.1.352 修的正是这个 bug —— "冲过上限"和"没到上限就停"两头都犯过,
// 所以这里把每一步的处置都钉死,而不是只断言最后一步。
func TestGoalLoop_TurnLimitExactBoundary(t *testing.T) {
	g := twoCriteria()
	g.MaxTurns = 3
	var l goalLoop
	// 每次给**不同**的未达成集合,避开原地打转熔断,单独验证轮数上限这一条。
	seq := []goalVerdict{verdict(false, false), verdict(true, false), verdict(false, true)}
	for i, v := range seq {
		d, text := l.advance(g, v)
		switch i {
		case 0, 1: // 第 1、2 轮:未到上限,必须继续
			if d != goalContinue {
				t.Fatalf("第 %d 轮应继续(上限 3), got %v / %s", i+1, d, text)
			}
		case 2: // 第 3 轮:恰好到上限,必须中止 —— 不能冲过去
			if d != goalAbort {
				t.Fatalf("第 3 轮恰好到上限 3,必须中止, got %v", d)
			}
			if !strings.Contains(text, "3") {
				t.Errorf("中止理由应说明轮数: %s", text)
			}
		}
	}
}

// TestGoalLoop_StallDetection:连续 goalMaxStall 次未达成集合**完全相同** → 判定原地打转。
func TestGoalLoop_StallDetection(t *testing.T) {
	g := twoCriteria()
	g.MaxTurns = 100 // 排除轮数上限干扰,单独验证打转检测
	var l goalLoop
	same := verdict(true, false)
	if d, _ := l.advance(g, same); d != goalContinue {
		t.Fatalf("第 1 次应继续, got %v", d)
	}
	if d, _ := l.advance(g, same); d != goalContinue {
		t.Fatalf("第 2 次应继续(stall=1, 未达上限), got %v", d)
	}
	d, text := l.advance(g, same)
	if d != goalAbort {
		t.Fatalf("第 3 次相同结果应判定原地打转并中止, got %v", d)
	}
	if !strings.Contains(text, "原地打转") {
		t.Errorf("中止理由应点明原地打转: %s", text)
	}
}

// TestGoalLoop_ProgressResetsStall:未达成集合变了 = 有推进,打转计数归零。
func TestGoalLoop_ProgressResetsStall(t *testing.T) {
	g := twoCriteria()
	g.MaxTurns = 100
	var l goalLoop
	l.advance(g, verdict(false, false))
	l.advance(g, verdict(false, false)) // stall=1
	if l.stallCount != 1 {
		t.Fatalf("want stall=1, got %d", l.stallCount)
	}
	l.advance(g, verdict(true, false)) // 推进了 → 归零
	if l.stallCount != 0 {
		t.Errorf("未达成集合变化应把打转计数归零, got %d", l.stallCount)
	}
}

// TestGoalLoop_ViolationAbortsImmediately:违反约束立刻中止,不走轮数/打转那套 ——
// 它已经在用错误手段推进了,多跑一轮只会错得更远。
func TestGoalLoop_ViolationAbortsImmediately(t *testing.T) {
	var l goalLoop
	v := goalVerdict{Criteria: []criterionVerdict{{1, true, "ok"}, {2, true, "ok"}}, Violations: []constraintViolation{{Index: 1, Evidence: "删了测试"}}}
	d, text := l.advance(twoCriteria(), v)
	if d != goalAbort {
		t.Fatalf("违反约束应立刻中止, got %v", d)
	}
	if !strings.Contains(text, "删了测试") {
		t.Errorf("中止理由应含具体违反项: %s", text)
	}
	if l.attempts != 0 {
		t.Errorf("约束违反是硬中止,不该计入 attempts, got %d", l.attempts)
	}
}

// TestGoalNudge_MentionsUnmetOnly:打回的提示里只列未达成项,且带上裁判给的"还差什么" ——
// 模型要靠这句话知道下一步干嘛。
func TestGoalNudge_MentionsUnmetOnly(t *testing.T) {
	g := &Goal{Text: "t", Criteria: []Criterion{{Text: "判据甲"}, {Text: "判据乙"}}}
	g.MaxTurns = 100
	var l goalLoop
	_, text := l.advance(g, goalVerdict{Criteria: []criterionVerdict{
		{1, true, "已验证"},
		{2, false, "还差 subagent.go 没改"},
	}})
	if strings.Contains(text, "判据甲") {
		t.Errorf("已达成的判据不该出现在打回提示里: %s", text)
	}
	if !strings.Contains(text, "判据乙") || !strings.Contains(text, "还差 subagent.go 没改") {
		t.Errorf("未达成项与原因都应出现: %s", text)
	}
	if !strings.Contains(text, "1/2") {
		t.Errorf("应给出进度 1/2: %s", text)
	}
}

// === system prompt 注入 ===

// TestGoalSystemPrompt_StaticOnly 守住最关键的一条:system prompt 里**不得**出现达成状态。
// 一旦混进去,每核对一次就改一次前缀,前缀缓存全程 miss。
func TestGoalSystemPrompt_StaticOnly(t *testing.T) {
	defer ClearGoal()
	SetGoal(&Goal{
		Text:        "目标文本",
		Criteria:    []Criterion{{Text: "判据一", Verify: "go test ./..."}, {Text: "判据二"}},
		Constraints: []string{"不许删测试"},
	})
	p := goalSystemPrompt()
	for _, want := range []string{"目标文本", "判据一", "判据二", "go test ./...", "不许删测试"} {
		if !strings.Contains(p, want) {
			t.Errorf("静态内容缺失 %q", want)
		}
	}
	// 同一目标反复渲染必须逐字节一致(否则前缀每轮都在抖)。
	if p != goalSystemPrompt() {
		t.Error("同一目标两次渲染结果不一致 —— 前缀不稳定,缓存会 miss")
	}
}

func TestGoalSystemPrompt_EmptyWhenNoGoal(t *testing.T) {
	ClearGoal()
	if got := goalSystemPrompt(); got != "" {
		t.Errorf("无目标时应为空串, got %q", got)
	}
	if CurrentGoal() != nil {
		t.Error("ClearGoal 后 CurrentGoal 应为 nil")
	}
}

// TestBuildSystemPromptCore_ExcludesGoal:前缀签名用的 core 不含目标 ——
// 设定目标是会话的正常演进,不该被当成"提示词版本变了"去触发重启压缩。
func TestBuildSystemPromptCore_ExcludesGoal(t *testing.T) {
	ClearGoal()
	before := BuildSystemPromptCore("/tmp/ws", "")
	SetGoal(&Goal{Text: "某目标", Criteria: []Criterion{{Text: "某判据"}}})
	defer ClearGoal()
	if after := BuildSystemPromptCore("/tmp/ws", ""); after != before {
		t.Error("BuildSystemPromptCore 不该随目标变化")
	}
	// 而真正发请求用的 BuildSystemPrompt 必须含目标
	if !strings.Contains(BuildSystemPrompt("/tmp/ws", "", ""), "某目标") {
		t.Error("BuildSystemPrompt 应含目标段")
	}
}

// === 验证命令由 deepx 直接执行,不经模型 ===

// TestRunVerifyCriterion_ExitCode:退出码 0 → 达成,非 0 → 未达成。
// 这条路径全程没有模型参与,所以可以在单测里真跑。
func TestRunVerifyCriterion_ExitCode(t *testing.T) {
	ok := runVerifyCriterion(context.Background(), 1, "exit 0", t.TempDir())
	if !ok.Met {
		t.Errorf("退出码 0 应判达成: %+v", ok)
	}
	if ok.Index != 1 {
		t.Errorf("Index 应透传, got %d", ok.Index)
	}
	bad := runVerifyCriterion(context.Background(), 2, "exit 3", t.TempDir())
	if bad.Met {
		t.Errorf("退出码 3 应判未达成: %+v", bad)
	}
	if !strings.Contains(bad.Evidence, "exit 3") {
		t.Errorf("evidence 应含被执行的命令: %q", bad.Evidence)
	}
}

// TestRunVerifyCriterion_CwdIsWorkspace:命令在 workspace 下执行 ——
// 判据写 `go test ./...` 时若 cwd 不对会在错误的目录跑,结论完全失真。
func TestRunVerifyCriterion_CwdIsWorkspace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := runVerifyCriterion(context.Background(), 1, "test -f marker.txt", dir)
	if !v.Met {
		t.Errorf("命令应在 workspace 下执行: %+v", v)
	}
}

// TestClampVerifyOutput_KeepsTail:命令输出会进 convo(打回提示),必须限幅。
// 失败时尾部信息最有用,所以留尾不留头。
func TestClampVerifyOutput_KeepsTail(t *testing.T) {
	long := strings.Repeat("a", goalVerifyOutputMaxRunes) + "TAIL_MARKER"
	out := clampVerifyOutput(long)
	if !strings.Contains(out, "TAIL_MARKER") {
		t.Error("应保留尾部")
	}
	if len([]rune(out)) > goalVerifyOutputMaxRunes+64 {
		t.Errorf("限幅失效,长度 %d", len([]rune(out)))
	}
	short := "short output"
	if clampVerifyOutput(short) != short {
		t.Error("未超限时应原样返回")
	}
}

// TestJudgeGoal_AllVerifyNeedsNoModel:判据全部带验证命令、且无约束时,
// judgeGoal 不该调用任何模型 —— 这是"便宜且确定"的核心路径。
// 这里不 mock 模型:一旦它试图派子 agent,没有配置的 ModelConfig 会让调用失败并返回 err,
// 测试通过(err==nil 且结论正确)本身就证明了没走模型。
func TestJudgeGoal_AllVerifyNeedsNoModel(t *testing.T) {
	g := &Goal{
		Text: "t",
		Criteria: []Criterion{
			{Text: "a", Verify: "exit 0"},
			{Text: "b", Verify: "exit 1"},
		},
	}
	v, err := judgeGoal(context.Background(), ModelConfig{}, g, t.TempDir(), "", "我做完了", nil)
	if err != nil {
		t.Fatalf("全命令判据不该需要模型,却报错: %v", err)
	}
	if len(v.Criteria) != 2 {
		t.Fatalf("want 2 verdicts, got %+v", v.Criteria)
	}
	if !v.Criteria[0].Met || v.Criteria[1].Met {
		t.Errorf("判定错误: %+v", v.Criteria)
	}
	if v.AllMet(2) {
		t.Error("有一条未通过,不该放行")
	}
}

// TestGoalJSONRoundTrip:目标要能 JSON 存盘再读回(session 按会话持久化走的就是这条路)。
// Verify / Constraints / MaxTurns 都带 omitempty,别让它们在往返里丢掉。
func TestGoalJSONRoundTrip(t *testing.T) {
	in := &Goal{
		Text:        "并行工具调用落地",
		Criteria:    []Criterion{{Text: "`go test` 退出码为 0", Verify: "go test ./... -race"}, {Text: "三条路径都改了"}},
		Constraints: []string{"不许删测试"},
		MaxTurns:    7,
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Goal
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Text != in.Text || out.MaxTurns != 7 || len(out.Constraints) != 1 {
		t.Errorf("往返丢字段: %+v", out)
	}
	if len(out.Criteria) != 2 || out.Criteria[0].Verify != "go test ./... -race" {
		t.Errorf("判据往返丢字段: %+v", out.Criteria)
	}
	if out.Criteria[1].Verify != "" {
		t.Errorf("无命令的判据不该凭空多出 Verify: %q", out.Criteria[1].Verify)
	}
}

// TestUnmetIndexes:未达成序号供 UI 高亮;裁判漏答的序号也算未达成,
// 与 AllMet 对"漏答"的处理必须一致(两处分歧会让 UI 显示"全绿"却被门禁拦着)。
func TestUnmetIndexes(t *testing.T) {
	v := goalVerdict{Criteria: []criterionVerdict{{1, true, ""}, {3, false, ""}}}
	m := GoalCheckMsg{Verdict: &v, Total: 3}
	got := m.UnmetIndexes()
	if len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("want [2 3](2 号漏答也算未达成), got %v", got)
	}
	if m.MetCount() != 1 {
		t.Errorf("MetCount = %d, want 1", m.MetCount())
	}
	// 与 AllMet 一致
	if v.AllMet(3) {
		t.Error("AllMet 也必须判未达成,两处不能分歧")
	}
	if (GoalCheckMsg{}).UnmetIndexes() != nil {
		t.Error("无 Verdict 时应返回 nil")
	}
}

// TestNewGoal_SharedBySurfaces:TUI 的 /goal 文本解析与 web 的结构化字段,
// 必须产出**完全相同**的 Goal —— 两个入口共用 NewGoal 就是为了这个。
// 两边对"什么算验证命令"若各长一套,会出现"终端设的目标和浏览器设的行为不一样"。
func TestNewGoal_SharedBySurfaces(t *testing.T) {
	fromText, err := ParseGoalArg("并行落地 -- !go test ./...; 三条路径都改了 -- 不许删测试")
	if err != nil {
		t.Fatal(err)
	}
	fromFields, err := NewGoal("并行落地",
		[]string{"!go test ./...", "三条路径都改了"},
		[]string{"不许删测试"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(fromText)
	b, _ := json.Marshal(fromFields)
	if string(a) != string(b) {
		t.Errorf("两个入口产出不一致:\n text=%s\nfields=%s", a, b)
	}
}

// TestNewGoal_KeepsSeparatorsInFields:走结构化字段时,判据里的 ";" / " -- "
// 是**内容**而不是分隔符(awk -F';' 这种命令真实存在)。这正是 web 端不拼命令文本的原因。
func TestNewGoal_KeepsSeparatorsInFields(t *testing.T) {
	g, err := NewGoal("目标", []string{"!awk -F';' '{print}' x.csv", "判据 -- 含分隔符"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Criteria) != 2 {
		t.Fatalf("want 2, got %+v", g.Criteria)
	}
	if g.Criteria[0].Verify != "awk -F';' '{print}' x.csv" {
		t.Errorf("命令里的 ';' 被切坏: %q", g.Criteria[0].Verify)
	}
	if g.Criteria[1].Text != "判据 -- 含分隔符" {
		t.Errorf("判据里的 ' -- ' 被切坏: %q", g.Criteria[1].Text)
	}
}

// === 判据起草 ===

// TestParseGoalArg_SentinelForMissingCriteria:缺判据必须是可识别的哨兵错误 ——
// 调用方据此决定"报错"还是"起草一版"。而目标为空/过长这类错误没有这个二义性,不该误判成缺判据。
func TestParseGoalArg_SentinelForMissingCriteria(t *testing.T) {
	for _, arg := range []string{"把代码写好看点", "做完这个任务 -- ", "目标 -- ;;; "} {
		_, err := ParseGoalArg(arg)
		if !errors.Is(err, ErrGoalNeedsCriteria) {
			t.Errorf("%q 应返回 ErrGoalNeedsCriteria, got %v", arg, err)
		}
	}
	// 目标过长 ≠ 缺判据
	_, err := ParseGoalArg(strings.Repeat("目", goalMaxTextRunes+1) + " -- !true")
	if errors.Is(err, ErrGoalNeedsCriteria) {
		t.Error("超长目标不该被当成缺判据(否则会去起草一个本就非法的目标)")
	}
}

func TestGoalTextOf(t *testing.T) {
	cases := map[string]string{
		"并行落地 -- !go test": "并行落地",
		"只有目标":             "只有目标",
		"目标 -- ":           "目标", // 写了分隔符但判据为空,目标仍是前半段
		"  带空格的目标  ":       "带空格的目标",
	}
	for in, want := range cases {
		if got := GoalTextOf(in); got != want {
			t.Errorf("GoalTextOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDraftCriteria_RejectsEmptyGoal:起草前的入参校验 —— 空目标不该派子 agent。
func TestDraftCriteria_RejectsEmptyGoal(t *testing.T) {
	if _, err := DraftCriteria(context.Background(), ModelConfig{}, "   ", "/tmp", ""); err == nil {
		t.Error("空目标应直接报错,不该派子 agent")
	}
}

// TestFilterViolations:裁判只能指认"违反了第几条约束",指不出来的一律丢掉。
//
// 这条守的是一次真实事故:目标只有「不许编造数据」一条约束,执行者老老实实跑了 curl、
// 一个文件都没改,裁判却把自己的流水账(「在 plan 模式下尝试调用 Bash 被系统拒绝,后改用
// Fetch 完成调研;未修改任何文件」)填进了 violations —— 内容分明是"**没有**违反"。
// 违反是最重的熔断(立刻中止、不可恢复),光靠 prompt 劝不住,必须在结构上堵死。
func TestFilterViolations(t *testing.T) {
	g := &Goal{Text: "t", Constraints: []string{"不许编造数据", "不许改断言"}}

	// 指得出序号 → 留下
	ok := filterViolations(g, []constraintViolation{{Index: 2, Evidence: "把 want 改成了 got"}})
	if len(ok) != 1 || ok[0].Index != 2 {
		t.Errorf("合法指控被丢了: %+v", ok)
	}
	// 序号越界(裁判在编)→ 丢掉
	for _, bad := range []int{0, -1, 3, 99} {
		if got := filterViolations(g, []constraintViolation{{Index: bad, Evidence: "流水账"}}); len(got) != 0 {
			t.Errorf("越界序号 %d 应被丢弃, got %+v", bad, got)
		}
	}
	// 压根没写约束 → 不可能存在违反
	none := &Goal{Text: "t"}
	if got := filterViolations(none, []constraintViolation{{Index: 1, Evidence: "随便说点什么"}}); len(got) != 0 {
		t.Errorf("没有约束就不该有违反, got %+v", got)
	}
}

// TestJudgePrompt_ViolationRules:裁判的 prompt 必须同时讲清两件事 ——
// 它自己没有 Bash(所以被拒绝是预期的),以及 violations 只记执行者的行为。
// 少任何一条都会退回那次事故的状态,而那种失败极其安静(任务直接死,理由还是错的)。
func TestJudgePrompt_ViolationRules(t *testing.T) {
	g := &Goal{Text: "t", Criteria: []Criterion{{Text: "a"}}, Constraints: []string{"不许编造数据"}}
	p := buildJudgePrompt(g, []int{0}, "")
	for _, want := range []string{"Bash", "拒绝", "violations", "留空"} {
		if !strings.Contains(p, want) {
			t.Errorf("裁判 prompt 缺少 %q:\n%s", want, p)
		}
	}
	// 没有约束时不该出现 violations 的填写说明(没东西可违反,多说只会诱导它乱填)
	noC := buildJudgePrompt(&Goal{Text: "t", Criteria: []Criterion{{Text: "a"}}}, []int{0}, "")
	if strings.Contains(noC, "violations") {
		t.Errorf("没有约束时不该提 violations:\n%s", noC)
	}
}

// TestJudgeSubAgentInput_CarriesPrompt 守住那次最致命的漏:prompt 拼好了却没传进去。
//
// 症状:裁判只看到 "核对目标判据" 五个字,判据 / 约束 / 执行者说法一个字都没收到,
// 于是自己瞎查一通,把"我试了 Bash 被拒绝"写进 violations,把一次合规的任务判死。
// 编译不报(往 strings.Builder 里写就算用过),运行不报,只有结论离谱 —— 只能靠这条测试。
func TestJudgeSubAgentInput_CarriesPrompt(t *testing.T) {
	g := &Goal{
		Text:        "获取今日深圳天气",
		Criteria:    []Criterion{{Text: "回答里有最高/最低气温"}, {Text: "自动验证项", Verify: "true"}},
		Constraints: []string{"不许编造数据"},
	}
	in := judgeSubAgentInput(ModelConfig{}, g, []int{0}, "/tmp", "", "我查到了 14℃/8℃")

	// runSubAgent 把 NodeTitle 同时当 user 消息和"你这一项的具体目标",整段正文必须在这里。
	for _, want := range []string{"回答里有最高/最低气温", "不许编造数据", "我查到了 14℃/8℃"} {
		if !strings.Contains(in.NodeTitle, want) {
			t.Errorf("送给子 agent 的正文里没有 %q —— prompt 又没传进去了", want)
		}
	}
	// 已由命令验证过的判据不该让它重判(会覆盖真实退出码)
	if !strings.Contains(in.NodeTitle, "不要再给这些序号的结论") {
		t.Error("没告诉裁判哪些判据已自动验证")
	}
	if in.Mode != AgentMode_Plan {
		t.Errorf("裁判必须硬只读,否则它能改文件让自己的判据变绿, got %v", in.Mode)
	}
	if len(in.Schema) == 0 {
		t.Error("裁判必须走 structured_output")
	}
}

// TestDraftSubAgentInput_CarriesPrompt:起草 agent 也踩过"prompt 拼好没传进去"那一处。
//
// 后果比裁判那次隐蔽:它不会报错,只是起草出来的判据明显偏主观(没看到「能用命令验证的
// 一律写成 !<命令>」「不要写无法验证的主观判据」这些规则),而且没方向地乱翻仓库 → 很慢。
func TestDraftSubAgentInput_CarriesPrompt(t *testing.T) {
	in := draftSubAgentInput(ModelConfig{}, "把并行工具调用落地", "/tmp", "")
	for _, want := range []string{"把并行工具调用落地", "!<命令>", "主观判据", "最多"} {
		if !strings.Contains(in.NodeTitle, want) {
			t.Errorf("送给起草 agent 的正文里没有 %q —— prompt 又没传进去了", want)
		}
	}
	if in.Mode != AgentMode_Plan {
		t.Errorf("起草只读, got %v", in.Mode)
	}
	if len(in.Schema) == 0 {
		t.Error("起草必须走 structured_output")
	}
}

// TestJudgeGoal_RespectsCanceledContext:验证命令本身停不下来(tools 的 Executor 签名
// 拿不到 ctx,单条超时 600 秒)。能做的是在**每条之间**查一次 ctx —— 这样 Esc 的最坏
// 等待是"当前这一条跑完",而不是"全部 N 条跑完"。
func TestJudgeGoal_RespectsCanceledContext(t *testing.T) {
	g := &Goal{Text: "t", Criteria: []Criterion{
		{Text: "一", Verify: "true"},
		{Text: "二", Verify: "true"},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟用户已按 Esc
	if _, err := judgeGoal(ctx, ModelConfig{}, g, "", "", "", nil); err == nil {
		t.Error("ctx 已取消时 judgeGoal 应直接返回错误,而不是把剩下的命令全跑完")
	}
}

// TestHasVerifyCommands:UI 据此区分两种核对(跑命令那种可能几分钟且 Esc 要等)。
func TestHasVerifyCommands(t *testing.T) {
	if (&Goal{Criteria: []Criterion{{Text: "a"}}}).HasVerifyCommands() {
		t.Error("纯语义判据不该报有验证命令")
	}
	if !(&Goal{Criteria: []Criterion{{Text: "a"}, {Text: "b", Verify: "true"}}}).HasVerifyCommands() {
		t.Error("有一条带命令就该报 true")
	}
	if (*Goal)(nil).HasVerifyCommands() {
		t.Error("nil goal 应为 false")
	}
}

// TestAbortTextIsMarkdownSafe:熔断文案会原样进 TUI 的 markdown 渲染。
//
// markdown 里单个 \n 是 soft break —— 会把下一行**粘回上一行**。所以:
//   - 段落之间必须空行,否则「中止原因 / 清单 / 怎么办」压成一坨;
//   - 清单里「哪条判据」和「还差什么」必须同一行,否则多条时对不上号。
//
// 这是模拟跑整条链时才发现的:单测看字符串都对,渲染出来才知道糊了。
func TestAbortTextIsMarkdownSafe(t *testing.T) {
	g := &Goal{
		Text:        "t",
		Criteria:    []Criterion{{Text: "判据甲"}, {Text: "判据乙"}},
		Constraints: []string{"不许删测试", "不许改断言"},
		MaxTurns:    100,
	}

	// ① 约束违反
	var l goalLoop
	_, violated := l.advance(g, goalVerdict{
		Criteria: []criterionVerdict{{1, true, "ok"}, {2, true, "ok"}},
		Violations: []constraintViolation{
			{Index: 1, Evidence: "删掉了 flaky_test.go"},
			{Index: 2, Evidence: "把 want 改成 got"},
		},
	})
	// 每条违反独占一行,且约束原文与行为在同一行
	for _, want := range []string{"- 「不许删测试」 → 删掉了 flaky_test.go", "- 「不许改断言」 → 把 want 改成 got"} {
		if !strings.Contains(violated, want) {
			t.Errorf("违反清单一条应独占一行且自带约束原文,缺:%q\n%s", want, violated)
		}
	}

	// ② 原地打转:同样检查未达成清单
	var l2 goalLoop
	stalling := goalVerdict{Criteria: []criterionVerdict{{1, false, "只改了 llm.go"}, {2, false, "没看到测试"}}}
	l2.advance(g, stalling)
	l2.advance(g, stalling)
	_, stalled := l2.advance(g, stalling)
	for _, want := range []string{"**1. 判据甲** → 只改了 llm.go", "**2. 判据乙** → 没看到测试"} {
		if !strings.Contains(stalled, want) {
			t.Errorf("未达成清单应一条一行、原因同行,缺:%q\n%s", want, stalled)
		}
	}

	// ③ 两段文案都不得出现「单换行接非列表行」—— 那在 markdown 里会被粘成一行
	for _, text := range []string{violated, stalled} {
		lines := strings.Split(text, "\n")
		for i := 0; i < len(lines)-1; i++ {
			cur, next := strings.TrimSpace(lines[i]), strings.TrimSpace(lines[i+1])
			if cur == "" || next == "" {
				continue
			}
			// 下一行是列表项 → 没问题,列表自成一个块(紧跟段落也会另起)。
			// 两行都是普通文本才危险:那会被 soft break 粘成一行。
			if !strings.HasPrefix(next, "- ") && !strings.HasPrefix(cur, "- ") {
				t.Errorf("第 %d/%d 行相邻非空且都不是列表项,markdown 会粘成一行:\n  %q\n  %q", i+1, i+2, cur, next)
			}
		}
	}
}

// TestGoalTextsAreTranslated:agent 侧的**用户可见**文案要跟界面语言走。
// 英文用户设个目标、撞上熔断,不该收到一整段中文。
// (给模型看的 system prompt / nudge 不在此列 —— 那是提示词,翻译会改模型行为。)
func TestGoalTextsAreTranslated(t *testing.T) {
	defer SetLang("zh")
	g := &Goal{
		Text:        "t",
		Criteria:    []Criterion{{Text: "c1"}},
		Constraints: []string{"no deleting tests"},
		MaxTurns:    100,
	}
	violated := goalVerdict{
		Criteria:   []criterionVerdict{{1, true, "ok"}},
		Violations: []constraintViolation{{Index: 1, Evidence: "deleted a_test.go"}},
	}

	SetLang("en")
	var le goalLoop
	_, en := le.advance(g, violated)
	if strings.ContainsAny(en, "：，。、目标约束违反") {
		t.Errorf("英文模式下熔断理由仍是中文:\n%s", en)
	}
	if !strings.Contains(en, "Goal aborted") || !strings.Contains(en, "Violated constraints") {
		t.Errorf("英文文案不完整:\n%s", en)
	}
	if _, err := NewGoal("", nil, nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("英文模式下校验报错应是英文: %v", err)
	}

	SetLang("zh")
	var lz goalLoop
	_, zh := lz.advance(g, violated)
	if !strings.Contains(zh, "目标已中止") {
		t.Errorf("中文模式回退失败:\n%s", zh)
	}
}
