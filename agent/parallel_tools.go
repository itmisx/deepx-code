package agent

import (
	"sync"

	"deepx/tools"

	tea "charm.land/bubbletea/v2"
)

// === 单轮多 tool_calls 的并行执行(issue #243)===
//
// 背景:协议层一直支持一条 assistant 消息带多个 tool_calls —— 流式按 index 归并、配对、
// 入历史、校验都没问题(见 toolBuf / sanitizeToolPairs),唯独执行层是严格串行,总耗时等于
// 各工具耗时之和,而不是其中最慢的那个。对一批纯读取(Read×5 / Grep×3)来说这是纯浪费:
// 它们彼此无依赖,I/O 本可以完全重叠。explore.go 的系统提示词本来就在鼓励模型"一次发多个
// 搜索/读取",此前只兑现了"省掉多轮 API 往返",没兑现"工具 I/O 并发"。
//
// 并行的边界刻意保守,三条:
//
//  1. 只并行**显式 allowlist** 里的工具(parallelSafeToolNames),判据比"只读"更严。
//
//  2. 只并行**连续**的安全调用,绝不跨越串行调用重排顺序。[Read, Write, Read] 退化成三段
//     串行,不会把两个 Read 提到 Write 前面 —— 模型在一条消息里的调用顺序是它表达的意图,
//     重排是语义改写,这点收益换不来那个风险。
//
//  3. 结果一律按**原 toolCalls 顺序**写回 convo,与串行执行逐字节一致。顺序稳定 =
//     前缀缓存不受影响,这是不能让步的硬约束(整个 llm.go 都围着它设计)。
//
// 所有共享状态(lastFile / turnToolBytes / roundProgress / convo)都留在调用方,在 join
// 之后按原顺序串行更新 —— 并发只发生在 executeTool 内部,不碰 agent 循环的任何状态。

// parallelSafeToolNames 是允许并发执行的工具。显式 allowlist,理由同 exploreToolNames:
// tools.Tool.ReadOnly 字段不能拿来判断 —— CreatePlan / UpdatePlanStatus / Memory /
// LoadSkill 都标了 ReadOnly:true,却是编排/状态工具。这里的判据是**纯 I/O、无进程内可变
// 共享状态、不被 agent 循环拦截、不需要人工确认**。
//
// 刻意不含:
//   - Write / Update / Bash / KillBash / Remember:有副作用;前三个在 review 模式还要人工确认
//   - OCR:执行前要读 convo 判断"这张图是否已内联 / 已 OCR 过",命中时还要写 pendingImageInjects
//   - Explore / Workflow / CreatePlan:派子 agent,内部自己已有并发,且被循环拦截
//   - AskUser:阻塞等用户输入,并发弹 N 个框 UI 无从承载
//   - Todo / UpdatePlanStatus / SwitchModel / structured_output:被循环拦截,改的是 agent 自身状态
//   - Memory / LoadSkill / BashOutput:读包级注入状态或后台进程缓冲区,并发收益≈0,不值得担风险
//   - mcp__* 前缀:第三方 server 行为未知,保守当可写(与 mcp/manager.go 的 ReadOnly:false 一致)
var parallelSafeToolNames = map[string]bool{
	"Read":      true,
	"Glob":      true,
	"Grep":      true,
	"List":      true,
	"Tree":      true,
	"CodeGraph": true, // codegraph.Index 自带 mu,后台预热与前台查询本来就并发
	"Search":    true, // 纯网络查询
	"Fetch":     true, // 纯网络抓取
}

// isParallelSafe 判断单个调用能否进并行段。
func isParallelSafe(tc ToolCall, mode AgentMode) bool {
	if !parallelSafeToolNames[tc.Function.Name] {
		return false
	}
	// 纵深防御:allowlist 里本来就没有 reviewable 工具,也不可能是 Workflow(run)。
	// 但"需要人工确认的调用必须串行"是条硬规则,值得在这里再钉一次 —— 将来往
	// allowlist 加工具的人不一定记得 review 模式的存在(同 #108 的教训:别只靠自觉)。
	if mode == AgentMode_Review && isReviewable(tc.Function.Name) {
		return false
	}
	return !isWorkflowRun(tc)
}

// planToolGroups 把一轮 toolCalls 切成按原顺序排列的执行段:**连续**的并行安全调用并成
// 一段(并发跑),其余每个调用各自成段(串行跑)。返回的是 toolCalls 的下标分组,拼接起来
// 严格等于 0..len-1 且顺序不变 —— 调用方据此保证结果写回顺序与串行执行完全一致。
func planToolGroups(toolCalls []ToolCall, mode AgentMode) [][]int {
	groups := make([][]int, 0, len(toolCalls))
	openParallel := false // 末尾那段是不是"还能继续追加"的并行段
	for i := range toolCalls {
		switch {
		case !isParallelSafe(toolCalls[i], mode):
			groups = append(groups, []int{i})
			openParallel = false
		case openParallel:
			groups[len(groups)-1] = append(groups[len(groups)-1], i)
		default:
			groups = append(groups, []int{i})
			openParallel = true
		}
	}
	return groups
}

// maxToolConcurrency 是一段并行工具的最大同时在跑数。取 8,与 workflow 的默认并发一致:
// 够覆盖模型实际发的批量(通常 2~6 个),又不至于在模型一口气发二三十个 Read 时把文件
// 描述符 / 网络连接打满。超出的在信号量上排队,仍然全部执行,只是不同时。
const maxToolConcurrency = 8

// runToolsConcurrent 并发执行一段工具调用,按入参顺序返回结果(results[i] 对应 tcs[i])。
//
// 并发安全靠"共享状态一概不碰":
//   - 结果各写各的下标,无需加锁(同 workflow.runBatch 的保序写法);
//   - lastFile 传 nil —— 它的语义是"调用顺序上最后一个文件",并发下没有确定答案,
//     由调用方在 join 之后按原顺序补记(见 noteLastFile);
//   - turnToolBytes / roundProgress / convo 全部由调用方在 join 之后串行更新。
//
// ch 为 nil 时不发 UI 事件(子 agent / Explore 走这条)。非 nil 时 ToolCallStartMsg 在派发前
// 按顺序一次发完:UI 先看到完整的一批"开始",再陆续收到各自结果 —— 这也是 UI 必须靠
// ToolCallID 而非"最近一个同名 running"来配对结果的原因(见 web/hub.go)。
//
// 不做 ctx 取消检查:串行路径在工具之间同样没有取消点(见 llm.go 的工具循环),
// 这里保持一致。长跑工具各自有超时兜底(runExecutorGuarded / Bash / 网络超时)。
func runToolsConcurrent(tcs []ToolCall, mode AgentMode, ch chan<- tea.Msg) []tools.ToolResult {
	results := make([]tools.ToolResult, len(tcs))
	if ch != nil {
		for _, tc := range tcs {
			ch <- ToolCallStartMsg{ID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments}
		}
	}
	sem := make(chan struct{}, maxToolConcurrency)
	var wg sync.WaitGroup
	for i, tc := range tcs {
		wg.Add(1)
		go func(i int, tc ToolCall) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = executeTool(tc, mode, nil)
		}(i, tc)
	}
	wg.Wait()
	return results
}
