package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"deepx/tools"

	tea "charm.land/bubbletea/v2"
)

// === /goal:声明目标 + 判据,主 agent 循环到达成为止(issue: /goal)===
//
// 解决三个今天就会出问题的地方:
//   - 聊久了会压缩,keepRecentTurns=2 只保证留最近 2 轮,开头那句"要干成什么"会被摘要糊掉;
//   - 派子 agent 时 latestUserTask 取的是**最后一条** user 消息,长会话里常常是"继续""那这个呢";
//   - completionGate 只拦「输出被截断」和「Todo 有未完成项」,没建 Todo 就没人拦它做一半收尾。
//
// 三条设计要点:
//
//  1. **静态部分进 system prompt,动态部分不进**。目标正文 / 判据原文 / 约束是静态的,写进
//     system prompt → compact.go:319 已写明「history 仅含会话消息(不含 system)」,压缩后由
//     llm.go 重建 system prompt,所以扛过压缩**一行代码都不用写**。而判据的达成状态是动态的,
//     绝不能进 system prompt —— 每勾一条就改一次前缀 = 前缀缓存 miss 一次。它走"临时注入的
//     user 消息",和 completionGate 现有的 nudge 完全同一个机制。
//
//  2. **判定交给独立子 agent,不让主 agent 自评**。主 agent 核对自己的工作必然虚报"做完了"。
//     裁判是 runSubAgent + Schema(structured_output),独立上下文、不吃主上下文预算,而且它有
//     Read/Bash —— 判据带命令时它真去跑,看退出码,不靠语义猜。
//
//  3. **只在「一轮对话结束」时判一次**,即 llm.go 的 len(toolCalls)==0 分支。不是每个工具轮都判:
//     裁判是个完整的子 agent 循环(会读文件、跑命令),按工具轮判的话,几十轮 × 一次全量测试
//     (本仓库 `go test ./agent/ -race` 实测 169s)能把任务拖垮。按对话轮判,一个任务通常只判 1~3 次。

// Criterion 是一条"算干完"的判据。
//
// Verify 非空 → 这条判据就是「该命令退出码为 0」,裁判直接跑它看退出码,不做语义判断。
// 这是整个功能最关键的一处设计:所有公开资料都在说同一个失败模式 —— 模糊目标 = 无限烧 token。
// 「代码更清晰了」这种判据裁判只能瞎猜,循环永不收敛;`go test ./... -race` 退出码为 0 则一跑便知。
type Criterion struct {
	Text   string `json:"text"`
	Verify string `json:"verify,omitempty"`
	// Unvetted=true 表示这条判据的验证命令**不是本机用户在终端敲进来的** ——
	// 要么是起草子 agent 现编的,要么是经 /api/goal 从浏览器送进来的。
	// deepx 会在**首次执行前**走一次人工确认(见 approveVerify)。
	//
	// 为什么要分:验证命令由 deepx 直接执行,全程不经模型、也不受 AgentMode 限制 ——
	// 这是整个功能里唯一一条"文本直接变成 shell 命令"的通道。本机用户自己敲的 `!cmd`
	// 等同于他自己跑一条命令,再弹确认只是噪音;模型编的和远端送来的则没有任何人读过。
	Unvetted bool `json:"unvetted,omitempty"`
}

// Goal 是一次 /goal 声明的完整内容:目标 + 判据 + 约束 + 轮数上限。
//
// Constraints(护栏)不是可选装饰:能自己接着跑的循环,为了让判据变绿什么都干得出来 ——
// 删测试、改断言、注释掉报错。对标 Codex 官方示例里的
// "without modifying any file outside the /auth directory"。
type Goal struct {
	Text        string      `json:"text"`
	Criteria    []Criterion `json:"criteria"`
	Constraints []string    `json:"constraints,omitempty"`
	// MaxTurns 是"最多再推进多少轮对话"的上限,从目标文本里解析(见 parseMaxTurns);
	// 0 = 用 goalDefaultMaxTurns。
	MaxTurns int `json:"maxTurns,omitempty"`
}

const (
	// goalDefaultMaxTurns:用户没在目标里写上限时的默认值。取 20 —— 够一个真实任务来回推进几轮,
	// 又不至于在判据写模糊时烧一整夜。用户可在目标文本里写"最多 N 轮 / stop after N turns"覆盖。
	goalDefaultMaxTurns = 20

	// goalMaxTextRunes:目标文本总长上限(对标 Claude Code 的 4000 字符)。超长的"目标"
	// 通常是把整个需求文档粘进来了 —— 那是任务描述,不是判据,该走普通对话。
	goalMaxTextRunes = 4000
)

// goalCache:会话内的目标快照。BuildSystemPrompt 每轮读它(同 prefsCache 的做法),
// 这样不必给 BuildSystemPrompt 加参数去改 4 个调用点,EstimatePromptTokens 的估算也自动准。
var goalCache atomic.Value // 存 *Goal(nil 表示无目标)

// MarkUnvetted 把所有判据标成"未经本机用户审阅"。
//
// 两个调用点:起草子 agent 的产物(DraftCriteria → goalDraftMsg)和 /api/goal。
// 刻意做成"调用方显式标记"而不是"NewGoal 加参数":漏标的后果是少一道确认(可察觉),
// 而给 NewGoal 加个 bool 参数,四个调用点里任何一个传错都是静默的。
func (g *Goal) MarkUnvetted() {
	if g == nil {
		return
	}
	for i := range g.Criteria {
		if strings.TrimSpace(g.Criteria[i].Verify) != "" {
			g.Criteria[i].Unvetted = true
		}
	}
}

// SetGoal 设定当前会话目标。
//
// 存的是 *Goal(含 nil):atomic.Value 只在存**无类型 nil** 时 panic,存类型化的
// (*Goal)(nil) 是合法的,且前后两次 Store 的具体类型一致 —— 不需要绕一层 **Goal。
func SetGoal(g *Goal) {
	resetVerifyApprovals() // 换目标 = 之前批准过的命令作废,新目标的命令要重新确认
	goalCache.Store(g)
}

// ClearGoal 清除当前目标(判据全部达成时自动调用,对齐 Claude Code 的自动清除)。
func ClearGoal() {
	resetVerifyApprovals()
	goalCache.Store((*Goal)(nil))
}

// CurrentGoal 返回当前目标(无则 nil)。TUI 读它渲染状态行 / `/goal` 看板。
func CurrentGoal() *Goal {
	if v := goalCache.Load(); v != nil {
		if g, ok := v.(*Goal); ok {
			return g
		}
	}
	return nil
}

// goalSystemPrompt 渲染注入 system prompt 的**静态**目标段。
// 刻意不含任何达成状态 —— 那会让前缀每轮都变、缓存全 miss(见本文件顶部要点 1)。
func goalSystemPrompt() string {
	g := CurrentGoal()
	if g == nil || strings.TrimSpace(g.Text) == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("# 本会话目标(/goal 设定,未达成前不得收尾)\n")
	b.WriteString(g.Text)
	if len(g.Criteria) > 0 {
		b.WriteString("\n\n## 达成判据(必须逐条满足)\n")
		for i, c := range g.Criteria {
			if c.Verify != "" {
				fmt.Fprintf(&b, "%d. %s(验证命令:`%s` 退出码为 0)\n", i+1, c.Text, c.Verify)
			} else {
				fmt.Fprintf(&b, "%d. %s\n", i+1, c.Text)
			}
		}
	}
	if len(g.Constraints) > 0 {
		b.WriteString("\n## 约束(违反即判失败,不许为了让判据变绿而绕过)\n")
		for _, c := range g.Constraints {
			fmt.Fprintf(&b, "- %s\n", c)
		}
	}
	b.WriteString("\n**判据未全部满足前不要写最终总结收尾** —— 继续调用工具推进。" +
		"每次你停下来,都会有独立的核对流程逐条验证判据;没达成会把你打回来继续,白白多花一轮。")
	return b.String()
}

// === 解析 /goal 参数 ===
//
// 格式:`/goal <目标> -- <判据1>; <判据2> -- <约束1>; <约束2>`
//
//	段用 " -- " 分隔,段内用 ";" 分隔。第 2、3 段可省。
//	判据以 "!" 开头 → 整条当验证命令,语义是「该命令退出码为 0」。
//
// 例:
//
//	/goal 并行工具调用落地 -- !go test ./... -race; 三条路径都改了 -- 不许删测试或改断言
//
// 刻意不做自然语言解析:命令解析必须确定性。目标文本本身是自由文本,判据/约束要结构化。
//
// 末尾的 `(?:\s+|$)` 不能省:参数会先 TrimSpace,所以 `/goal 目标 -- `(判据写了分隔符却留空)
// 到这里是 "目标 --",只认 `\s+--\s+` 的话整串匹配不上,目标文本会变成 "目标 --" ——
// 带着个尾巴去起草判据。
var goalSectionSep = regexp.MustCompile(`\s+--(?:\s+|$)`)

// ParseGoalArg 把 /goal 的参数解析成 Goal。返回 nil 表示参数为空(调用方据此展示当前目标)。
func ParseGoalArg(arg string) (*Goal, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return nil, nil
	}
	if n := len([]rune(arg)); n > goalMaxTextRunes {
		return nil, fmt.Errorf(gT(
			"目标文本过长(%d 字符,上限 %d)。把需求文档粘进来的话,那是任务描述不是判据 —— 用普通对话说明,/goal 只写「要干成什么 + 怎么算干完」",
			"goal text too long (%d chars, max %d). If you pasted a spec, that's a task description, not criteria — say it in normal chat; /goal takes only \"what to achieve + how to tell it's done\""), n, goalMaxTextRunes)
	}
	parts := goalSectionSep.Split(arg, 3)
	var criteria, constraints []string
	if len(parts) > 1 {
		criteria = splitSemicolon(parts[1])
	}
	if len(parts) > 2 {
		constraints = splitSemicolon(parts[2])
	}
	return NewGoal(strings.TrimSpace(parts[0]), criteria, constraints)
}

// GoalTextOf 取 /goal 参数里"目标文本"那一段(第一个 " -- " 之前)。
// 起草判据时要用它:用户可能写了 " -- " 却把判据留空,此时目标仍然是前半段。
func GoalTextOf(arg string) string {
	parts := goalSectionSep.Split(strings.TrimSpace(arg), 2)
	return strings.TrimSpace(parts[0])
}

// splitSemicolon 按 ";" 切并去掉空项。
func splitSemicolon(s string) []string {
	var out []string
	for _, raw := range strings.Split(s, ";") {
		if t := strings.TrimSpace(raw); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ErrGoalNeedsCriteria 表示"目标给了但一条判据都没有"。
//
// 单列一个哨兵错误是因为这个情况有两种合理处置,由调用方选:报错让用户自己写,
// 或派子 agent 起草一版给用户确认(见 DraftCriteria)。其它解析错误没有这个二义性。
var ErrGoalNeedsCriteria = errors.New("至少要给一条达成判据,否则没有任何东西能判断「干完了」—— 循环会一直跑下去")

// NewGoal 由已拆好的字段构造 Goal,是**唯一**解释判据语义的地方。
//
// 两个入口共用它:TUI 的 /goal(文本解析后调进来)和 web 的 /api/goal(表单字段直接调进来)。
// 必须共用 —— 否则"什么算验证命令""判据能不能为空"这些规则会在两边各长一套然后漂移。
func NewGoal(text string, criteria, constraints []string) (*Goal, error) {
	g := &Goal{Text: strings.TrimSpace(text)}
	if g.Text == "" {
		return nil, fmt.Errorf("%s", gT("目标不能为空", "the goal text is empty"))
	}
	if n := len([]rune(g.Text)); n > goalMaxTextRunes {
		return nil, fmt.Errorf(gT("目标文本过长(%d 字符,上限 %d)", "goal text too long (%d chars, max %d)"), n, goalMaxTextRunes)
	}
	for _, raw := range criteria {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		// "!" 前缀 = 这条判据就是「该命令退出码为 0」。
		if cmd := strings.TrimSpace(strings.TrimPrefix(c, "!")); strings.HasPrefix(c, "!") && cmd != "" {
			g.Criteria = append(g.Criteria, Criterion{Text: "`" + cmd + "` 退出码为 0", Verify: cmd})
			continue
		}
		g.Criteria = append(g.Criteria, Criterion{Text: c})
	}
	for _, raw := range constraints {
		if c := strings.TrimSpace(raw); c != "" {
			g.Constraints = append(g.Constraints, c)
		}
	}
	if len(g.Criteria) == 0 {
		// 包成 ErrGoalNeedsCriteria:调用方据此决定是"直接报错"还是"派子 agent 起草一版给用户确认"
		// (见 tui 的 /goal 处理)。文案仍然留着 —— 起草失败时要原样展示给用户。
		return nil, fmt.Errorf("%w。\n"+gT(
			"用法:/goal <目标> -- <判据1>; <判据2>\n"+
				"判据以 ! 开头表示验证命令(退出码为 0 即达成),如:!go test ./... -race",
			"Usage: /goal <goal> -- <criterion1>; <criterion2>\n"+
				"A criterion starting with ! is a verification command (met when it exits 0), e.g. !go test ./... -race"),
			ErrGoalNeedsCriteria)
	}
	g.MaxTurns = parseMaxTurns(g.Text)
	return g, nil
}

// goalTurnLimitPat 匹配用户写在目标文本里的轮数上限。
// 中英都收:「最多 20 轮」「20 轮内」「stop after 20 turns」「within 20 turns」。
//
// **必须锚在句尾**(`\s*[。.!!]?\s*$`)。不锚的话,描述「被改造对象」轮数的目标会被误读成
// 循环上限,而且静默生效:
//
//	实现一个最多 10 轮的对话游戏   → 上限被设成 10
//	让压缩在 2 轮内完成           → 上限被设成 2(任务刚起步就熔断中止)
//
// 这类误判偏偏集中在调度 / 重试 / 循环类目标上 —— 正是最该用 /goal 的场景。
// 锚到句尾后,只有「修好测试,最多 5 轮」这种**独立尾句**才生效,那也正是用户写它的位置。
var goalTurnLimitPat = regexp.MustCompile(`(?i)(?:(?:最多|不超过|stop after|within|max)\s*(\d+)\s*(?:轮|turns?)|(\d+)\s*(?:轮以内|轮内))\s*[。.!!]?\s*$`)

// parseMaxTurns 从目标文本里取轮数上限;没写或非法返回 0(调用方用 goalDefaultMaxTurns)。
func parseMaxTurns(text string) int {
	m := goalTurnLimitPat.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	for _, s := range m[1:] {
		if s == "" {
			continue
		}
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// HasVerifyCommands 报告这个目标里有没有"要真的跑命令"的判据。
// UI 用它区分两种核对:跑命令那种可能几分钟且 Esc 要等当前命令结束,只读那种很快。
func (g *Goal) HasVerifyCommands() bool {
	if g == nil {
		return false
	}
	for _, c := range g.Criteria {
		if strings.TrimSpace(c.Verify) != "" {
			return true
		}
	}
	return false
}

// TurnLimit 返回生效的轮数上限(用户未指定则为默认值)。
func (g *Goal) TurnLimit() int {
	if g == nil {
		return 0
	}
	if g.MaxTurns > 0 {
		return g.MaxTurns
	}
	return goalDefaultMaxTurns
}

// === 判据裁判 ===

// goalVerdictSchema 是裁判子 agent 的 structured_output 参数 schema。
// 强制逐条给结论 + 证据:只要 met=true 就必须拿得出证据(命令输出 / 文件内容),
// 堵住"笼统说一句都做完了"。
var goalVerdictSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "criteria": {
      "type": "array",
      "description": "逐条对应输入判据,顺序一致、数量一致",
      "items": {
        "type": "object",
        "properties": {
          "index":    {"type": "integer", "description": "判据序号,从 1 开始"},
          "met":      {"type": "boolean", "description": "是否已达成"},
          "evidence": {"type": "string",  "description": "判定依据:命令退出码/输出摘要、或看到的文件内容。未达成时写还差什么"}
        },
        "required": ["index", "met", "evidence"]
      }
    },
    "violations": {
      "type": "array",
      "description": "违反的约束(没有则空数组)。只填执行者**确实做了**的、违反某条已列出约束的行为;你自己的工具权限 / 被拒绝的调用不算",
      "items": {
        "type": "object",
        "properties": {
          "index":    {"type": "integer", "description": "被违反的约束在「约束」清单里的序号,从 1 开始"},
          "evidence": {"type": "string",  "description": "执行者具体做了什么导致违反:哪个文件的哪一处改动"}
        },
        "required": ["index", "evidence"]
      }
    }
  },
  "required": ["criteria"]
}`)

// criterionVerdict 单条判据的判定结果。
type criterionVerdict struct {
	Index    int    `json:"index"`
	Met      bool   `json:"met"`
	Evidence string `json:"evidence"`
}

// constraintViolation 是裁判报出的一条约束违反。
//
// Index 指向 Goal.Constraints 里的某一条(1 起),**不是自由文本**。这是刻意的结构约束:
// 以前这里是 []string,裁判会把自己的流水账写进来(真实案例:"在 plan 模式下尝试调用 Bash
// 被系统拒绝,后改用 Fetch 完成调研;未修改任何文件" —— 这明明是**没有**违反)。
// 违反 = 立刻中止且不可恢复,是最重的那道熔断,不能让一段叙述就触发它。
// 逼它指认"违反的是第几条",越界的序号在 judgeSemantic 里直接丢掉。
type constraintViolation struct {
	Index    int    `json:"index"`
	Evidence string `json:"evidence"`
}

// goalVerdict 一次完整核对的结果。
type goalVerdict struct {
	Criteria   []criterionVerdict    `json:"criteria"`
	Violations []constraintViolation `json:"violations"`
}

// AllMet 返回"判据全部达成且无约束违反"。
//
// 关键:裁判漏报(返回的条目数少于判据数)一律当**未达成**。宁可多跑一轮,
// 也不能因为裁判偷懒少答几条就放行 —— 那等于没有门禁。
func (v goalVerdict) AllMet(total int) bool {
	if len(v.Violations) > 0 || len(v.Criteria) < total {
		return false
	}
	seen := make(map[int]bool, total)
	for _, c := range v.Criteria {
		if c.Met {
			seen[c.Index] = true
		}
	}
	for i := 1; i <= total; i++ {
		if !seen[i] {
			return false
		}
	}
	return true
}

// unmetKey 生成"当前未达成判据集合"的指纹,用于原地打转检测:
// 连续两次核对给出**完全相同**的未达成集合 = 这一轮什么也没推进,再跑也是白跑。
// 比单纯数次数准 —— 卡在同一条判据上三轮,说明方向错了而不是还差点火候。
func (v goalVerdict) unmetKey(total int) string {
	met := make(map[int]bool, total)
	for _, c := range v.Criteria {
		if c.Met {
			met[c.Index] = true
		}
	}
	var b strings.Builder
	for i := 1; i <= total; i++ {
		if !met[i] {
			fmt.Fprintf(&b, "%d,", i)
		}
	}
	b.WriteString("|")
	for _, vi := range v.Violations {
		fmt.Fprintf(&b, "%d:%s|", vi.Index, vi.Evidence)
	}
	return b.String()
}

// === 验证命令的人工确认 ===
//
// 验证命令是整个 /goal 里唯一一条「文本直接变成 shell 命令」的通道:deepx 自己执行,
// 不经模型、不受 AgentMode 限制(Plan 模式拦的是模型发起的 Bash,拦不到这里)。
// 本机用户自己敲的命令不拦 —— 那等同于他自己跑一条。模型起草的、/api/goal 送来的要拦:
// 前者没有任何人读过,后者在 web token 泄露时就是一条直通的远程执行通道。
//
// 粒度是「每条命令每个目标确认一次」。判据会被反复核对(一个任务通常 1~3 次,循环里更多),
// 每次都弹没法用;而换目标就作废(SetGoal/ClearGoal 里 reset),所以批准不会跨目标继承。
// 进程重启同样清空 —— 批准是内存态,盘上的目标恢复回来后要重新确认。
var verifyApprovals sync.Map // command string → bool(已批准)

func resetVerifyApprovals() { verifyApprovals = sync.Map{} }

// approveVerify 在首次执行前征求确认。返回 false = 用户拒绝 / 会话已取消。
//
// 复用 review 那套 channel 骨架(ToolCallStartMsg{ReviewCh} → UI 弹确认 → 回写 bool),
// 和 isWorkflowRun 强制确认走的是同一条路 —— 那里的理由也一样:会执行模型生成的东西。
// ch 为 nil(没有 UI 可问)时**拒绝执行**,不静默放行。
func approveVerify(ctx context.Context, ch chan<- tea.Msg, cmd string) bool {
	if v, ok := verifyApprovals.Load(cmd); ok {
		return v.(bool)
	}
	if ch == nil {
		return false
	}
	reviewCh := make(chan bool, 1)
	ch <- ToolCallStartMsg{
		ID:   "goal-verify",
		Name: "Bash",
		// 按 Bash 工具的参数形态发,UI 那边的渲染/摘要逻辑就不用为这一条开特例。
		Args:     fmt.Sprintf(`{"command":%s,"_goal_verify":true}`, strconv.Quote(cmd)),
		ReviewCh: reviewCh,
	}
	select {
	case ok := <-reviewCh:
		verifyApprovals.Store(cmd, ok) // 拒绝也记住:否则下一轮核对又弹一次,等于反复骚扰
		return ok
	case <-ctx.Done():
		return false
	}
}

// judgeGoal 核对全部判据。分两条路,**刻意不让同一个东西既能跑命令又能改文件**:
//
//  1. 带 Verify 的判据 → **deepx 自己跑命令看退出码,全程不经模型**。确定性、便宜,
//     而且没有任何模型能"把判据改成达成"。
//  2. 其余语义判据 + 约束检查 → 派子 agent,跑在 **AgentMode_Plan(硬只读)**。
//
// 为什么这么切:裁判若跑在 auto 模式,它就同时拥有 Bash 和 Write/Update —— 一个会改文件的
// 裁判可以把任何判据"改成"达成,而且是静默的。prompt 里写"你只负责核对"压不住这个
// (#108 的教训:硬不给比信任模型自觉更稳)。拆开之后:要跑命令的那半没有模型,
// 有模型的那半跑不了命令也写不了文件。
//
// 代价:语义裁判没有 Bash,查不了 `git diff` 这类。所以需要执行命令的判据/约束都应该写成
// `!` 形式 —— 这本来也是更好的写法(可验证命令 > 散文描述)。
func judgeGoal(ctx context.Context, models ModelConfig, g *Goal, workspace, skillCatalog, claim string, ch chan<- tea.Msg) (goalVerdict, error) {
	var v goalVerdict
	var semantic []int // 需要语义判定的判据下标(0-based)

	for i, c := range g.Criteria {
		if strings.TrimSpace(c.Verify) == "" {
			semantic = append(semantic, i)
			continue
		}
		// 每跑一条前查一次 ctx。验证命令本身**停不下来** —— tools 的 Executor 签名是
		// map[string]any → ToolResult,没有 ctx 这个口子,而单条超时是 600 秒。
		// 所以 Esc 的最坏等待是"当前这一条跑完",而不是"全部 N 条跑完"。
		if err := ctx.Err(); err != nil {
			return goalVerdict{}, err
		}
		// 没经本机用户审阅的命令(模型起草 / 浏览器送来)要先确认。拒绝 → 判未达成,
		// 不是"跳过":跳过会让这条判据凭空消失,AllMet 就少了一道门。
		if c.Unvetted && !approveVerify(ctx, ch, c.Verify) {
			v.Criteria = append(v.Criteria, criterionVerdict{
				Index: i + 1, Met: false,
				Evidence: fmt.Sprintf(gT(
					"验证命令 `%s` 未获确认,按未达成处理。这条判据不是你本人敲进来的"+
						"(模型起草或经 /api/goal 送入)—— 确认它安全后重新 /goal 设定,或改写成不需要跑命令的判据。",
					"verification command `%s` was not approved, treated as unmet. You did not type this criterion yourself "+
						"(it was drafted by the model or submitted via /api/goal) — re-run /goal once you've vetted it, or rewrite it without a command."),
					c.Verify),
			})
			continue
		}
		v.Criteria = append(v.Criteria, runVerifyCriterion(ctx, i+1, c.Verify, workspace))
	}

	// 没有语义判据、也没有约束要查 → 全部由命令退出码判完,连模型都不用调。
	if len(semantic) == 0 && len(g.Constraints) == 0 {
		return v, nil
	}

	sv, err := judgeSemantic(ctx, models, g, semantic, workspace, skillCatalog, claim)
	if err != nil {
		return goalVerdict{}, err
	}
	v.Criteria = append(v.Criteria, sv.Criteria...)
	v.Violations = sv.Violations
	sort.Slice(v.Criteria, func(a, b int) bool { return v.Criteria[a].Index < v.Criteria[b].Index })
	return v, nil
}

// goalVerifyTimeoutSec 是单条验证命令的超时(秒)。取 600:判据常是整套测试,
// 本仓库 `go test ./... -race` 就要几分钟。比 Bash 工具默认的 60 秒宽得多 ——
// 默认值是给模型随手跑命令用的,判据验证是另一回事,超时误判成"未达成"会让循环白跑一轮。
const goalVerifyTimeoutSec = 600

// runVerifyCriterion 直接执行一条验证命令,按退出码给判定。不经模型。
//
// 走 tools.RunCommandSync 而**不是** Bash 工具的 Executor:后者是给模型用的,超 15 秒
// 不退出就 auto-background 并返回 Success=true(切后台本身算成功)。一度就是这么写的,
// 后果是任何跑超过 15 秒的判据都被判"退出码 0 · 已达成" —— 实测
// `python3 -c 'time.sleep(20)'; exit 1` 15 秒时就判达成了。
// 本仓库 `go test ./... -race` 要 170 秒,也就是说最该管用的那条判据永远通过。
func runVerifyCriterion(ctx context.Context, index int, cmd, workspace string) criterionVerdict {
	res := tools.RunCommandSync(ctx, cmd, workspace, goalVerifyTimeoutSec)
	// 退出码非 0 时 Success=false 并把 "[exit] …" 附在输出里,所以 Success 直接就是"退出码为 0"。
	ev := fmt.Sprintf(gT("执行 `%s`:%s", "ran `%s`: %s"), cmd,
		map[bool]string{true: gT("退出码 0", "exit 0"), false: gT("未通过", "failed")}[res.Success])
	if out := strings.TrimSpace(res.Output); out != "" {
		ev += "\n" + clampVerifyOutput(out)
	}
	return criterionVerdict{Index: index, Met: res.Success, Evidence: ev}
}

// goalVerifyOutputMaxRunes 限制写进 evidence 的命令输出:它会进 convo(打回提示里),
// 一整套测试的输出几万行,原样带上会把上下文撑爆。失败时尾部信息最有用,所以留尾不留头。
const goalVerifyOutputMaxRunes = 1500

func clampVerifyOutput(s string) string {
	r := []rune(s)
	if len(r) <= goalVerifyOutputMaxRunes {
		return s
	}
	return gT("…(已截断,保留尾部)", "…(truncated, tail kept)") + "\n" + string(r[len(r)-goalVerifyOutputMaxRunes:])
}

// buildJudgePrompt 拼裁判的任务正文。单独拆出来是为了能直接测 —— 里面那几条规则
// (它没有 Bash / violations 只记执行者的行为)出事时极其安静,只能靠测试钉住。
func buildJudgePrompt(g *Goal, semantic []int, claim string) string {
	var b strings.Builder
	b.WriteString("你是**判据核对员**,只负责查证、不负责修改。\n")
	b.WriteString("你能用的工具只有 Read / Grep / Glob / List / Tree / CodeGraph;" +
		"Bash、Write、Update **对你不可用,调用会被系统拒绝 —— 这是正常的,不是异常,也和判定无关**。\n")
	b.WriteString("查证完调用 structured_output 提交结论。\n\n")
	fmt.Fprintf(&b, "## 目标\n%s\n", g.Text)

	if len(semantic) > 0 {
		b.WriteString("\n## 需要你判定的判据(**务必用下列原始序号**,不要重新编号)\n")
		for _, i := range semantic {
			fmt.Fprintf(&b, "%d. %s\n", i+1, g.Criteria[i].Text)
		}
	}
	// 带验证命令的判据已由 deepx 跑过,这里只告知结论,免得它重复判定(它也跑不了命令)。
	if done := len(g.Criteria) - len(semantic); done > 0 {
		b.WriteString("\n## 已由系统执行命令判定的判据(**不要再给这些序号的结论**)\n")
		for i, c := range g.Criteria {
			if strings.TrimSpace(c.Verify) != "" {
				fmt.Fprintf(&b, "%d. %s(已自动验证)\n", i+1, c.Text)
			}
		}
	}
	if len(g.Constraints) > 0 {
		b.WriteString("\n## 约束(检查有没有被违反,典型手法:删测试、改断言、注释掉报错来让判据变绿)\n")
		for i, c := range g.Constraints {
			fmt.Fprintf(&b, "%d. %s\n", i+1, c)
		}
		// 违反 = 立刻中止、不可恢复,是最重的一道熔断。所以这里的门槛要和判据**反过来**:
		// 判据拿不准判未达成(多跑一轮而已),违反拿不准就别报(报错了整个任务当场死)。
		b.WriteString("\n### violations 字段怎么填(填错代价极大,看清楚)\n" +
			"- 只填**执行者确实做了**、且违反上面某一条约束的行为,index 写那条约束的序号;\n" +
			"- evidence 写具体改了哪个文件的哪一处,不是转述你的推理过程;\n" +
			"- **你自己**的工具权限、被拒绝的调用、你怎么查的,统统与此无关,一个字都不要写进来;\n" +
			"- 执行者**遵守了**约束 → 留空数组,不要写\"未违反\"之类的说明;\n" +
			"- 拿不准 → 留空。报一条违反会让整个任务当场中止且无法恢复," +
			"误报的代价远大于漏报(漏报还有判据未达成那条路兜着)。\n")
	}
	if strings.TrimSpace(claim) != "" {
		b.WriteString("\n## 执行者的说法(**仅作线索,不得采信**,一切以你亲自查证的结果为准)\n")
		b.WriteString(clampGoalClaim(claim))
		b.WriteString("\n")
	}
	b.WriteString("\n## 要求\n" +
		"- 只对上面「需要你判定的判据」给结论,**序号用原始序号**;\n" +
		"- 未达成的,在 evidence 里写清**还差什么**(执行者会读到这句话并据此继续干,写具体些);\n" +
		"- 达成的,在 evidence 里写出**你看到的凭据**(哪个文件的哪一段);\n" +
		"- 拿不准的一律判**未达成** —— 误放行比多跑一轮代价大得多。")
	return b.String()
}

// judgeSubAgentInput 组装裁判子 agent 的入参。
//
// 单独拆出来是因为这里曾经漏过最致命的一处:prompt 拼好了却**没传给子 agent** ——
// 裁判只收到 NodeTitle="核对目标判据" 和目标正文,判据、约束、执行者说法一个字都没看见,
// 于是自己瞎调研一通,把流水账填进 violations,把一次完全合规的任务当场判死。
// 编译不报(strings.Builder 写了就算用过),跑起来也不报,只有结论莫名其妙。
// 拆成函数后可以直接断言"判据和约束确实在送进去的那段文本里"。
func judgeSubAgentInput(models ModelConfig, g *Goal, semantic []int, workspace, skillCatalog, claim string) subAgentInput {
	return subAgentInput{
		Models: models,
		Entry:  resolveModelEntry("flash", models),
		NodeID: "goal-judge",
		// 整段 prompt 走 NodeTitle(= 子 agent 的 user 消息),同 workflow_exec 把 call.Prompt
		// 放这里的做法。subAgentInput 没有单独的 prompt 字段,这是唯一能把任务正文送进去的口子。
		NodeTitle:    buildJudgePrompt(g, semantic, claim),
		UserTask:     g.Text,
		Workspace:    workspace,
		SkillCatalog: skillCatalog,
		Mode:         AgentMode_Plan, // 硬只读,见 judgeSemantic 注释
		FullOutput:   true,
		WantJSON:     true,
		Schema:       goalVerdictSchema,
	}
}

// judgeSemantic 派只读子 agent 判定"没有验证命令"的那些判据,并检查约束有没有被违反。
//
// 跑在 AgentMode_Plan:Write / Update / Bash 在 executeTool 层被硬拦(issue #108 那道兜底),
// 所以即便模型幻觉出一个 Write 调用也执行不了 —— 这不是靠 prompt,是执行层拦截。
func judgeSemantic(ctx context.Context, models ModelConfig, g *Goal, semantic []int, workspace, skillCatalog, claim string) (goalVerdict, error) {
	res := runSubAgent(ctx, judgeSubAgentInput(models, g, semantic, workspace, skillCatalog, claim))
	if res.Err != nil {
		return goalVerdict{}, res.Err
	}
	var v goalVerdict
	if err := json.Unmarshal([]byte(res.Summary), &v); err != nil {
		return goalVerdict{}, fmt.Errorf(gT("裁判返回的不是合法 JSON: %w", "the judge did not return valid JSON: %w"), err)
	}
	// 只保留它该判的那些序号:它可能多嘴给已自动验证的判据下结论,那会覆盖掉命令的真实退出码。
	want := make(map[int]bool, len(semantic))
	for _, i := range semantic {
		want[i+1] = true
	}
	kept := v.Criteria[:0]
	for _, c := range v.Criteria {
		if want[c.Index] {
			kept = append(kept, c)
		}
	}
	v.Criteria = kept

	v.Violations = filterViolations(g, v.Violations)
	return v, nil
}

// filterViolations 丢掉指不出"违反了第几条约束"的指控。两种情况:压根没写约束
// (那就不存在违反),和序号越界(裁判在编)。
//
// 结构上堵住"拿一段叙述触发最重熔断"这条路 —— 光靠 prompt 不够。真实案例:裁判把
// 自己的流水账("在 plan 模式下尝试调用 Bash 被系统拒绝,后改用 Fetch 完成调研;
// 未修改任何文件")填进了 violations,于是一个**完全合规**的任务被当场中止。
func filterViolations(g *Goal, vs []constraintViolation) []constraintViolation {
	out := vs[:0]
	for _, x := range vs {
		if x.Index >= 1 && x.Index <= len(g.Constraints) {
			out = append(out, x)
		}
	}
	return out
}

// goalClaimMaxRunes 限制塞给裁判的"执行者说法"长度:它只是线索,不值得为它撑大裁判的上下文。
const goalClaimMaxRunes = 2000

func clampGoalClaim(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= goalClaimMaxRunes {
		return string(r)
	}
	return string(r[:goalClaimMaxRunes]) + "\n…(已截断)"
}

// === 循环状态与熔断 ===

// goalLoop 跟踪一次 StartStream 调用内的目标推进状态。
//
// 作用域刻意是「一次 StartStream」= 一轮用户消息:用户中途插话说明他要介入,
// 计数归零是对的 —— 不该把上一条消息攒的"已尝试 N 次"带到新指令上。
type goalLoop struct {
	attempts   int    // 已被判据挡回的次数
	lastUnmet  string // 上次核对的未达成指纹,用于原地打转检测
	stallCount int    // 连续"未达成集合完全没变"的次数
}

// goalMaxStall:连续这么多次核对结果**完全没变**就判定原地打转。取 2 ——
// 一次相同可能只是这轮改的地方没碰到判据,两次相同基本可以确定方向错了。
const goalMaxStall = 2

// goalDecision 是 completionGate 对一次收尾尝试的处置。
type goalDecision int

const (
	goalPass     goalDecision = iota // 判据达成,放行收尾
	goalContinue                     // 未达成,打回继续
	goalAbort                        // 触发熔断,停下来交给用户
)

// advance 记录一次核对结果,返回处置 + 给模型/用户看的文本。
//
// 三道熔断,按从具体到兜底的顺序:
//  1. 约束被违反 → 立刻中止。这是最该早停的:它已经在用错误手段推进了,多跑一轮只会错得更远。
//  2. 原地打转(连续 goalMaxStall 次未达成集合完全相同)→ 中止。比数次数准。
//  3. 轮数上限 → 中止。用户可在目标文本里写"最多 N 轮"覆盖默认值。
//
// 另有两道现成的不用重复造:maxNoProgressRounds(工具全失败的循环)、上下文窗口(convo 单调增长)。
func (l *goalLoop) advance(g *Goal, v goalVerdict) (goalDecision, string) {
	total := len(g.Criteria)
	if v.AllMet(total) {
		return goalPass, ""
	}

	if len(v.Violations) > 0 {
		// 段落之间一律空行:这段会原样进 TUI 的 markdown 渲染,单个 \n 是 soft break,
		// 「中止原因」「违反清单」「怎么办」会被压成一坨。
		return goalAbort, gT("⛔ 目标已中止:核对发现**违反了约束**。\n\n", "⛔ Goal aborted: a **constraint was violated**.\n\n") +
			formatViolations(g, v.Violations) +
			gT("\n\n约束被违反说明正在用错误的手段让判据变绿(删测试 / 改断言 / 绕过检查),"+
				"继续推进只会错得更远。请人工确认后再决定怎么办。",
				"\n\nA violated constraint means the criteria are being turned green the wrong way "+
					"(deleting tests / weakening assertions / bypassing checks). Going further only makes it worse — review this yourself before deciding.")
	}

	key := v.unmetKey(total)
	if key == l.lastUnmet {
		l.stallCount++
	} else {
		l.stallCount = 0
		l.lastUnmet = key
	}
	if l.stallCount >= goalMaxStall {
		return goalAbort, fmt.Sprintf(gT(
			"⛔ 目标已中止:连续 %d 次核对的未达成判据**完全相同**,判定原地打转。\n\n%s\n\n"+
				"卡在同一处说明方向不对,而不是还差点火候 —— 再跑下去只是烧 token。"+
				"请换个思路,或把判据改得更可操作(带验证命令的判据最不容易卡)。",
			"⛔ Goal aborted: %d checks in a row returned the **exact same** unmet set — it's spinning in place.\n\n%s\n\n"+
				"Stuck on the same spot means the approach is wrong, not that it's almost there — further rounds just burn tokens. "+
				"Try a different angle, or make the criteria more actionable (command-backed criteria stall least)."),
			l.stallCount+1, formatUnmet(g, v))
	}

	l.attempts++
	if limit := g.TurnLimit(); l.attempts >= limit {
		return goalAbort, fmt.Sprintf(gT(
			"⛔ 目标已中止:已推进 %d 轮仍未达成全部判据(上限 %d 轮)。\n\n%s\n\n"+
				"可以用 /goal 重设目标并提高上限(在目标文本里写「最多 N 轮」),或先人工处理卡住的那条。",
			"⛔ Goal aborted: %d rounds in and the criteria still aren't all met (limit %d).\n\n%s\n\n"+
				"Re-run /goal with a higher cap (write \"stop after N turns\" in the goal text), or deal with the stuck criterion by hand."),
			l.attempts, limit, formatUnmet(g, v))
	}

	// 打回继续。写给模型的提示刻意紧凑:只列未达成项 + 还差什么,不贴裁判的完整推理 ——
	// 这条消息会**永久留在 convo 里**(同 completionGate 的 nudge),来回几次就会堆起来。
	// 留着是有价值的(模型能看到"上次说做完了但被打回,原因是 X",避免重复犯同一个错),
	// 但要控制单条体积;真撑大了有 reclaim(issue #201)按 token 预算兜底回收。
	return goalContinue, fmt.Sprintf(
		"(目标尚未达成 —— 已独立核对,%d/%d 条判据满足。任务没结束,不要写总结收尾,继续调用工具推进。\n%s\n"+
			"还剩 %d 轮上限。)",
		countMet(v), total, formatUnmet(g, v), g.TurnLimit()-l.attempts)
}

func countMet(v goalVerdict) int {
	n := 0
	for _, c := range v.Criteria {
		if c.Met {
			n++
		}
	}
	return n
}

// formatUnmet 列出未达成的判据 + 裁判给的"还差什么"。
func formatUnmet(g *Goal, v goalVerdict) string {
	met := make(map[int]bool, len(v.Criteria))
	why := make(map[int]string, len(v.Criteria))
	for _, c := range v.Criteria {
		if c.Met {
			met[c.Index] = true
		} else {
			why[c.Index] = strings.TrimSpace(c.Evidence)
		}
	}
	var b strings.Builder
	b.WriteString(gT("未达成:", "Unmet:"))
	for i := range g.Criteria {
		n := i + 1
		if met[n] {
			continue
		}
		// 「判据 + 还差什么」挤在**同一行**,不换行再缩进。熔断文案会走 TUI 的 markdown
		// 渲染,单个 \n 是 soft break:换行写出来的 "→ 还差什么" 会被粘回上一行,
		// 多条未达成时就分不清哪条对哪条了。
		reason := why[n]
		if reason == "" {
			// 裁判漏答这条 → AllMet 已按未达成处理,这里也要说清楚,否则模型会困惑"它到底要我干嘛"。
			reason = gT("核对未给出结论,按未达成处理", "the check returned no verdict; treated as unmet")
		}
		fmt.Fprintf(&b, "\n- **%d. %s** → %s", n, g.Criteria[i].Text, reason)
	}
	return b.String()
}

// formatViolations 按「约束原文 → 具体行为」渲染,而不是直接倒裁判那段话:
// 用户要先看到被违反的是自己写的哪一条,才能判断这个指控成不成立。
func formatViolations(g *Goal, vs []constraintViolation) string {
	var b strings.Builder
	b.WriteString(gT("违反的约束:", "Violated constraints:"))
	for _, v := range vs {
		text := ""
		if v.Index >= 1 && v.Index <= len(g.Constraints) {
			text = g.Constraints[v.Index-1]
		}
		if text != "" {
			// 同 formatUnmet:约束原文和具体行为写在同一行。换行缩进在 markdown 里会被
			// 粘回去,多条违反时「哪条约束对应哪个行为」就糊成一团。
			fmt.Fprintf(&b, "\n- 「%s」 → %s", text, v.Evidence)
		} else {
			fmt.Fprintf(&b, "\n  - %s", v.Evidence)
		}
	}
	return b.String()
}

// === UI 消息 ===

// GoalCheckMsg 通知 UI 正在核对 / 核对完成。
// Checking=true 是"开始核对"(裁判要跑验证命令,可能几十秒,必须给用户反馈,否则看起来像卡死);
// Verdict 非空是核对结果;Err 非空是裁判本身失败(此时门禁放行)。
type GoalCheckMsg struct {
	// Continued=true 表示判据没达成、这一轮被打回继续推进。UI 据此给一行说明 ——
	// 没有它,用户看到的是"模型写完总结了,然后毫无征兆地又开始调工具"。
	Continued bool

	Checking bool
	Verdict  *goalVerdict
	Total    int
	Err      error
}

// MetCount 返回已达成判据数(Verdict 为空时返回 0),供 UI 渲染 "goal 2/3"。
func (m GoalCheckMsg) MetCount() int {
	if m.Verdict == nil {
		return 0
	}
	return countMet(*m.Verdict)
}

// GoalDoneMsg:判据全部达成,目标已自动清除。
type GoalDoneMsg struct{ Goal *Goal }

// GoalAbortMsg:触发熔断,目标已清除,原因已写进对话。
type GoalAbortMsg struct{ Reason string }

// UnmetIndexes 返回未达成判据的序号(1-based),供 UI 高亮。
// 裁判漏答的序号也算未达成(与 AllMet 同一判据,别让两处对"漏答"的解释产生分歧)。
func (m GoalCheckMsg) UnmetIndexes() []int {
	if m.Verdict == nil {
		return nil
	}
	met := make(map[int]bool, len(m.Verdict.Criteria))
	for _, c := range m.Verdict.Criteria {
		if c.Met {
			met[c.Index] = true
		}
	}
	var out []int
	for i := 1; i <= m.Total; i++ {
		if !met[i] {
			out = append(out, i)
		}
	}
	return out
}

// === 判据起草 ===
//
// 只给目标、不给判据时,派只读子 agent **看着真实仓库**起草几条判据。
//
// 为什么必须看仓库而不是凭目标文本生成:判据的价值几乎全在"可执行的验证命令"上,而
// 这个仓库到底是 `go test ./...` 还是 `npm test`、有没有 `-race`、lint 怎么跑,只能去看
// go.mod / package.json / Makefile / CI 配置。凭空猜一条跑不起来的命令,比不给判据更糟 ——
// 命令执行失败会被判成"判据未达成",循环会卡在一条根本不存在的命令上直到熔断。
//
// 起草结果**直接生效**并立刻开跑(见 tui 的 goalDraftMsg → applyGoal):插一道"请确认判据"
// 的关卡只是把模型刚写的东西原样念一遍给用户点头,打断心流却换不到真正的审查。
// 兜底交给熔断 —— 起草的命令在本仓库跑不起来时,连续两轮未达成集合不变即触发原地打转熔断
// (goalMaxStall),最多白跑两轮就会停下来说清楚卡在哪条。

// goalDraftSchema 是起草子 agent 的 structured_output schema。
//
// criteria 是**字符串数组**而不是结构化的 {text, verify}:要和用户手写的格式完全一致
// (以 "!" 开头 = 验证命令),这样起草结果能原样回填进 /goal 命令行,用户看到什么就是什么。
// 多一种中间表示就多一处会漂移的语义。
var goalDraftSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "criteria": {
      "type": "array",
      "description": "2~4 条达成判据。能用命令验证的写成 \"!<命令>\"(该命令退出码为 0 即达成);其余写成一句可查证的陈述",
      "items": {"type": "string"}
    },
    "notes": {
      "type": "string",
      "description": "可选:对判据的简短说明,或指出目标里哪些部分无法被验证"
    }
  },
  "required": ["criteria"]
}`)

// goalDraftMaxCriteria 是起草条数上限。超过这个数,判据就从"验收标准"滑向"任务清单"了 ——
// 那是 Todo 工具的活;判据越多,循环越难全绿,越容易卡在无关紧要的一条上熔断。
const goalDraftMaxCriteria = 4

// DraftCriteria 为一个只有目标文本的 /goal 起草判据,返回"原始形态"的判据串
// (以 "!" 开头者为验证命令),供调用方回填给用户确认。
func DraftCriteria(ctx context.Context, models ModelConfig, goalText, workspace, skillCatalog string) ([]string, error) {
	if strings.TrimSpace(goalText) == "" {
		return nil, fmt.Errorf("%s", gT("目标不能为空", "the goal text is empty"))
	}
	res := runSubAgent(ctx, draftSubAgentInput(models, goalText, workspace, skillCatalog))
	if res.Err != nil {
		return nil, res.Err
	}
	var out struct {
		Criteria []string `json:"criteria"`
		Notes    string   `json:"notes"`
	}
	if err := json.Unmarshal([]byte(res.Summary), &out); err != nil {
		return nil, fmt.Errorf(gT("起草结果不是合法 JSON: %w", "drafted criteria are not valid JSON: %w"), err)
	}
	criteria := make([]string, 0, len(out.Criteria))
	for _, c := range out.Criteria {
		if t := strings.TrimSpace(c); t != "" {
			criteria = append(criteria, t)
		}
	}
	if len(criteria) == 0 {
		return nil, fmt.Errorf("%s", gT(
			"没能起草出任何判据 —— 这个目标可能太模糊,请自己写明「怎样算干完」",
			"could not draft any criteria — the goal may be too vague; spell out what \"done\" means"))
	}
	if len(criteria) > goalDraftMaxCriteria {
		criteria = criteria[:goalDraftMaxCriteria]
	}
	return criteria, nil
}

// draftSubAgentInput 组装起草子 agent 的入参。
//
// 同 judgeSubAgentInput:拆出来是因为这里**也**漏过同一处 —— prompt 拼好了没传进去,
// 起草 agent 只收到 "起草达成判据" 五个字和目标正文。下面这些规则(先查仓库真实的测试命令、
// 能用命令验证的一律写成 `!<命令>`、不要写主观判据)它一条都没看到,
// 于是既慢(没方向地乱翻仓库)又容易起草出"代码更清晰"这种判不了的判据。
func draftSubAgentInput(models ModelConfig, goalText, workspace, skillCatalog string) subAgentInput {
	var b strings.Builder
	b.WriteString("为下面这个编码目标起草「达成判据」—— 即**怎样才算真的干完了**。\n\n")
	fmt.Fprintf(&b, "## 目标\n%s\n\n", goalText)
	b.WriteString("## 怎么做\n" +
		"1. 先查这个仓库:看 go.mod / package.json / Makefile / CI 配置 / 现有测试,搞清楚**本项目实际怎么跑测试、构建、lint**;\n" +
		"2. 据此写判据。**能用命令验证的一律写成 `!<命令>`**(语义是「该命令退出码为 0」),这是最可靠的判据形式;\n" +
		"3. 实在无法用命令验证的,写成一句**可查证**的陈述(能靠读文件确认的那种);\n" +
		"4. 目标跟这个仓库无关时(比如查资料、问天气),**跳过第 1 步,别翻仓库** —— 直接写判据。\n\n")
	fmt.Fprintf(&b, "## 要求\n"+
		"- 最多 %d 条,宁少勿多 —— 判据是验收标准,不是任务清单(拆步骤是 Todo 的活);\n"+
		"- 命令必须是**这个仓库真的能跑起来**的,别照抄其它项目的惯例(猜一条跑不起来的命令,"+
		"会让核对永远判未达成、把循环卡死在一条不存在的命令上);\n"+
		"- 不要写无法验证的主观判据(「代码更清晰」「性能更好」)—— 那种判据会让循环一直烧下去;\n"+
		"- 完成后调用 structured_output 提交。", goalDraftMaxCriteria)

	return subAgentInput{
		Models: models,
		Entry:  resolveModelEntry("flash", models),
		NodeID: "goal-draft",
		// 整段 prompt 走 NodeTitle(= 子 agent 的 user 消息),同 judgeSubAgentInput。
		NodeTitle:    b.String(),
		UserTask:     goalText,
		Workspace:    workspace,
		SkillCatalog: skillCatalog,
		Mode:         AgentMode_Plan, // 只读:起草只需要看仓库,不该改任何东西
		FullOutput:   true,
		WantJSON:     true,
		Schema:       goalDraftSchema,
	}
}
