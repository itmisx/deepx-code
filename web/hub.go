package web

import (
	"strconv"
	"sync"

	"deepx/agent"
)

// Message 是聊天窗口里的一条消息(只在左栏渲染)。role: "user" | "assistant" | "tool"。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// 以下仅 role=="tool" 有意义:把工具调用内联到对话流里渲染(对齐 TUI)。
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Args   string `json:"args,omitempty"`
	Status string `json:"status,omitempty"` // running | done | failed
	Output string `json:"output,omitempty"`
}

// ToolCallView 是右栏实时工具调用列表的一项。
type ToolCallView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Args   string `json:"args"`
	Status string `json:"status"` // running | done | failed
	Output string `json:"output,omitempty"`
}

// ModelsInfo 右栏顶部展示的模型信息。
type ModelsInfo struct {
	Flash      string `json:"flash"`
	Pro        string `json:"pro"`
	ActiveRole string `json:"activeRole"` // "flash" | "pro"
}

// ReviewInfo 待人工确认的工具调用(review 模式)。nil = 当前没有待确认。
type ReviewInfo struct {
	Name string `json:"name"`
	Args string `json:"args"`
}

// SessionInfo 是会话列表里的一项(对齐 TUI 的 /sessions),供前端点击切换。
type SessionInfo struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Active bool   `json:"active"`
}

// Snapshot 是 web dashboard 的完整状态快照,新连接的浏览器先收到它,再收实时增量。
type Snapshot struct {
	Messages      []Message           `json:"messages"`
	Plan          []PlanNode          `json:"plan"` // 计划(Todo)
	Step          []PlanNode          `json:"step"` // 步骤(CreatePlan DAG)
	ToolCalls     []ToolCallView      `json:"toolCalls"`
	Usage         *Usage              `json:"usage"`
	Streaming     bool                `json:"streaming"`
	Models        ModelsInfo          `json:"models"`
	Workspace     string              `json:"workspace"`
	Lang          string              `json:"lang"` // "zh" | "en",跟 TUI 同步
	ReviewPending *ReviewInfo         `json:"reviewPending"`
	AskQuestions  []agent.AskQuestion `json:"askQuestions"` // 非空 = 有待答选择题
	Queued        []string            `json:"queued"`       // 流式/压缩中排队待发送的消息原文,展示在输入框上方

	// Goal 是 /goal 当前目标与核对进度;nil = 没设定目标。
	// 不随开轮清空(与 Plan/ToolCalls 不同):目标是**跨轮**的,它的存在正是为了
	// 在多轮之间保持不变 —— 开轮清掉就等于每轮都忘了目标。
	Goal *GoalView `json:"goal,omitempty"`

	// ShowThinking 是 /thinking 偏好,与 TUI 的 meta.ShowThinking 同步。打开时模型思考
	// (reasoning_content)会作为 role=="thinking" 的消息内联进 Messages(排在其后的回复之前)。
	ShowThinking bool `json:"showThinking,omitempty"`

	// 控制态,与 TUI 对齐:路由 / 权限模式 / 沙箱 / 工作模式 / 代码图谱状态 + 会话列表。
	Vendor      string        `json:"vendor"`      // 模型厂商(api host)
	Routing     string        `json:"routing"`     // auto | flash | pro(模型路由 pin)
	Mode        string        `json:"mode"`        // plan | auto | review
	Sandbox     string        `json:"sandbox"`     // off | native | docker
	WorkingMode string        `json:"workingMode"` // karpathy | openspec | superpowers
	CodeGraph   string        `json:"codegraph"`   // 代码图谱状态 token
	Balance     string        `json:"balance"`     // 账户剩余余额展示串(如 "¥110.00");"" 未探到,"-" 不支持
	Sessions    []SessionInfo `json:"sessions"`
}

// GoalView 是发往前端的 /goal 状态。
//
// Criteria 只带判据原文,不带每条的达成状态:核对是整批出结果的(见 agent.judgeGoal),
// 前端要的是"几/几 + 哪几条没过",逐条状态由 Unmet 给,省得维护两份会漂移的状态。
type GoalView struct {
	Text        string   `json:"text"`
	Criteria    []string `json:"criteria"`
	Constraints []string `json:"constraints,omitempty"`
	TurnLimit   int      `json:"turnLimit"`
	// Checking=true 表示判据核对正在进行(裁判要跑验证命令,可能几十秒 —— 没有这个
	// 标志前端会显示成"卡住了")。
	Checking bool `json:"checking"`
	// Drafting=true 表示判据还在起草(只给了目标、没给判据时要派子 agent 翻仓库,
	// 几秒到几十秒)。此时 Criteria 为空 —— 没有这个标志,浏览器端从提交表单到目标出现
	// 之间什么都不显示,体感就是"按了没反应"(终端侧同一个问题已由 goalDraftText 修掉)。
	Drafting bool `json:"drafting,omitempty"`
	// Met/Total 是上次核对的结果;Total=0 表示还没核对过。
	Met   int `json:"met"`
	Total int `json:"total"`
	// Unmet 是上次核对里未达成的判据序号(1-based)。
	Unmet []int `json:"unmet,omitempty"`
}

const clientBufferSize = 512

// Hub 是 SSE 广播中心:维护一份服务端会话快照(供新连接初始化),
// 并把实时增量事件 fan-out 给所有已连接的浏览器。
//
// 所有有状态逻辑(开/合 assistant 气泡、工具调用配对、plan 更新)集中在 apply 里,
// 浏览器端用同样的 reducer 处理增量,保证两边一致。
type Hub struct {
	mu      sync.Mutex
	clients map[chan Event]struct{}
	snap    Snapshot

	openAssistant int // 当前正在流式的 assistant 消息下标;-1 表示没有
	openThinking  int // 当前正在流式的 thinking 消息下标;-1 表示没有
	toolSeq       int // 工具调用 ID 自增(前端视图 id)
	// callToView 把 agent 的 tool_call id 映射到上面那个视图 id,用于给 tool_result 配对。
	// 一轮里的只读调用并发执行(issue #243)→ N 条 tool_call 先发完、结果后到且顺序不定,
	// 不能再按"最近一个同名 running"配。不需要按轮清理:同名 call id 只在供应商不给 id 时
	// 按轮合成(call_0/call_1),而第 N 轮的结果必定早于第 N+1 轮的 tool_call,
	// 于是"开始时覆盖写"天然就是正确的 —— 永远指向最新那一轮。
	callToView map[string]string
}

// NewHub 创建 Hub。flashModel/proModel/workspace/lang 是初始展示信息(lang 后续可由 lang 事件更新)。
func NewHub(flashModel, proModel, workspace, lang string) *Hub {
	return &Hub{
		clients: make(map[chan Event]struct{}),
		snap: Snapshot{
			Messages:  []Message{},
			Plan:      []PlanNode{},
			Step:      []PlanNode{},
			ToolCalls: []ToolCallView{},
			Models:    ModelsInfo{Flash: flashModel, Pro: proModel, ActiveRole: "flash"},
			Workspace: workspace,
			Lang:      lang,
			Sessions:  []SessionInfo{},
			// 占位默认值;TUI 启动时会广播权威控制态覆盖它们。
			Routing:     "auto",
			Mode:        "review",
			Sandbox:     "native",
			WorkingMode: "karpathy",
		},
		openAssistant: -1,
		openThinking:  -1,
	}
}

// Broadcast 把一个事件应用到快照并 fan-out 给所有客户端。
// apply 可能会丰富事件(如给工具调用分配 ID),fan-out 的是丰富后的版本,确保前后端一致。
func (h *Hub) Broadcast(ev Event) {
	if h == nil {
		return
	}
	h.mu.Lock()
	enriched := h.apply(ev)
	for ch := range h.clients {
		select {
		case ch <- enriched:
		default:
			// 客户端缓冲满(慢消费者)→ 关闭它,浏览器 EventSource 会自动重连并重新拉快照。
			close(ch)
			delete(h.clients, ch)
		}
	}
	h.mu.Unlock()
}

// SetModels 全量更新 Hub 快照里的模型展示信息,并广播给所有已连接的浏览器。
// /provider 切换供应商后调用,保证 Web 右栏的模型名与 CLI 一致。
func (h *Hub) SetModels(flash, pro, activeRole string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.snap.Models = ModelsInfo{Flash: flash, Pro: pro, ActiveRole: activeRole}
	ev := Event{Kind: "models", Flash: flash, Pro: pro}
	if activeRole != "" {
		ev.Role = activeRole
	}
	for ch := range h.clients {
		select {
		case ch <- ev:
		default:
			close(ch)
			delete(h.clients, ch)
		}
	}
	h.mu.Unlock()
}

// Subscribe 注册一个新客户端,返回其事件 channel、当前快照、以及注销函数。
// 调用方应先把 snapshot 发给浏览器,再从 channel 持续读增量。
func (h *Hub) Subscribe() (<-chan Event, Snapshot, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan Event, clientBufferSize)
	h.clients[ch] = struct{}{}
	snap := h.copySnapshotLocked()
	unsub := func() {
		h.mu.Lock()
		if _, ok := h.clients[ch]; ok {
			delete(h.clients, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
	return ch, snap, unsub
}

// SnapshotCopy 返回当前快照的拷贝(给 GET /api/state)。
func (h *Hub) SnapshotCopy() Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.copySnapshotLocked()
}

func (h *Hub) copySnapshotLocked() Snapshot {
	s := h.snap
	s.Messages = append([]Message(nil), h.snap.Messages...)
	s.Plan = append([]PlanNode(nil), h.snap.Plan...)
	s.Step = append([]PlanNode(nil), h.snap.Step...)
	s.ToolCalls = append([]ToolCallView(nil), h.snap.ToolCalls...)
	s.Sessions = append([]SessionInfo(nil), h.snap.Sessions...)
	if h.snap.Goal != nil {
		// 深拷:apply 会就地改 Goal 上的进度字段(Checking/Met/Unmet),共享指针会让
		// 已拿到快照的客户端在序列化时读到正在被改的值 —— 同上面几个切片深拷的理由。
		g := *h.snap.Goal
		g.Criteria = append([]string(nil), h.snap.Goal.Criteria...)
		g.Constraints = append([]string(nil), h.snap.Goal.Constraints...)
		g.Unmet = append([]int(nil), h.snap.Goal.Unmet...)
		s.Goal = &g
	}
	if h.snap.Usage != nil {
		u := *h.snap.Usage
		s.Usage = &u
	}
	s.AskQuestions = append([]agent.AskQuestion(nil), h.snap.AskQuestions...)
	s.Queued = append([]string(nil), h.snap.Queued...)
	if h.snap.ReviewPending != nil {
		r := *h.snap.ReviewPending
		s.ReviewPending = &r
	}
	return s
}

// apply 把事件更新到快照,返回(可能被丰富过的)事件用于 fan-out。必须在持锁状态下调用。
func (h *Hub) apply(ev Event) Event {
	switch ev.Kind {
	case "user_message":
		// 新回合开始:落一条 user 消息,清空上一轮的 plan / 工具列表,重置 assistant 气泡。
		h.snap.Messages = append(h.snap.Messages, Message{Role: "user", Content: ev.Text})
		h.snap.Plan = []PlanNode{}
		h.snap.Step = []PlanNode{}
		h.snap.ToolCalls = []ToolCallView{}
		// 上下文用量(usage)不在开轮清空:本轮的 promptTokens 要等 API 应答回来才知道,
		// 这中间保持上一轮的数值,由随后的 usage 事件整份覆盖 —— 否则流式期间面板会先空成 "—"
		// 再跳出新值(用户可见的"缺失→出现"闪变)。plan/step/tool 是逐轮重来的,照常清空。
		h.snap.ReviewPending = nil
		h.snap.AskQuestions = nil
		h.snap.Streaming = true
		h.openAssistant = -1
		h.openThinking = -1

	case "token":
		h.openThinking = -1 // 正式回复开始,思考段结束
		if h.openAssistant < 0 {
			h.snap.Messages = append(h.snap.Messages, Message{Role: "assistant"})
			h.openAssistant = len(h.snap.Messages) - 1
		}
		h.snap.Messages[h.openAssistant].Content += ev.Text

	case "reasoning_token":
		// 仅在 showThinking 打开时把思考内联成 role=="thinking" 消息(与 TUI 对称)。
		// 内联进 Messages 而非单独字段:天然排在随后助手回复之前,且随快照重连不丢。
		if h.snap.ShowThinking {
			if h.openThinking < 0 {
				h.snap.Messages = append(h.snap.Messages, Message{Role: "thinking"})
				h.openThinking = len(h.snap.Messages) - 1
				h.openAssistant = -1
			}
			h.snap.Messages[h.openThinking].Content += ev.Text
		}

	case "tool_call":
		h.toolSeq++
		id := strconv.Itoa(h.toolSeq)
		ev.ID = id
		if ev.CallID != "" {
			if h.callToView == nil {
				h.callToView = map[string]string{}
			}
			h.callToView[ev.CallID] = id
		}
		h.snap.ToolCalls = append(h.snap.ToolCalls, ToolCallView{
			ID: id, Name: ev.Name, Args: ev.Args, Status: "running",
		})
		// 同时内联到对话流;工具后另起 assistant 气泡(下一条 token 新开)。
		h.snap.Messages = append(h.snap.Messages, Message{
			Role: "tool", ID: id, Name: ev.Name, Args: ev.Args, Status: "running",
		})
		h.openAssistant = -1
		h.openThinking = -1

	case "tool_result":
		// 优先按 agent 的 tool_call id 配对 —— 并发执行下这是唯一可靠的配对键。
		// 拿不到(空 CallID,或该 id 没登记过)才退回"最近一个同名 running",
		// 保住不带 id 的旧事件源(以及重放历史快照)仍能正确渲染。
		viewID := h.callToView[ev.CallID]
		matched := false
		if viewID != "" {
			for i := range h.snap.ToolCalls {
				if h.snap.ToolCalls[i].ID == viewID {
					setToolStatus(&h.snap.ToolCalls[i].Status, &h.snap.ToolCalls[i].Output, ev)
					ev.ID = viewID
					matched = true
					break
				}
			}
		}
		if !matched {
			for i := len(h.snap.ToolCalls) - 1; i >= 0; i-- {
				tc := &h.snap.ToolCalls[i]
				if tc.Name == ev.Name && tc.Status == "running" {
					setToolStatus(&tc.Status, &tc.Output, ev)
					ev.ID = tc.ID
					viewID = tc.ID
					break
				}
			}
		}
		// 同步对话流里的工具条(同一个视图 id)。
		if viewID != "" {
			for i := range h.snap.Messages {
				m := &h.snap.Messages[i]
				if m.Role == "tool" && m.ID == viewID {
					setToolStatus(&m.Status, &m.Output, ev)
					break
				}
			}
		} else {
			for i := len(h.snap.Messages) - 1; i >= 0; i-- {
				m := &h.snap.Messages[i]
				if m.Role == "tool" && m.Status == "running" && m.Name == ev.Name {
					setToolStatus(&m.Status, &m.Output, ev)
					break
				}
			}
		}

	case "notice":
		// 服务端系统提示(命令用法 / 参数错误 / 目标已达成等)内联进对话流。
		// 单开一个 kind 而不是复用 "error":error 会把 streaming 置 false、状态切 error,
		// 那是"本轮失败"的语义,而提示只是提示。
		h.snap.Messages = append(h.snap.Messages, Message{Role: "notice", Content: ev.Text})
		h.openAssistant = -1
		h.openThinking = -1

	case "goal":
		// ev.Goal 为 nil = 目标被清除(设定成功 / 达成 / 熔断都会推一条)。
		h.snap.Goal = ev.Goal

	case "goal_check":
		// 核对状态只更新 Goal 上的进度字段,不动目标本体 —— 目标是静态的,进度是动态的,
		// 混在一起会让"目标变了"和"进度变了"分不开(与 agent 侧 system prompt / nudge 的切分一致)。
		if h.snap.Goal != nil {
			h.snap.Goal.Checking = ev.GoalChecking
			if !ev.GoalChecking {
				h.snap.Goal.Met, h.snap.Goal.Total, h.snap.Goal.Unmet = ev.GoalMet, ev.GoalTotal, ev.GoalUnmet
			}
		}

	case "model_switch":
		if ev.Role != "" {
			h.snap.Models.ActiveRole = ev.Role
		}

	case "models":
		if ev.Flash != "" {
			h.snap.Models.Flash = ev.Flash
		}
		if ev.Pro != "" {
			h.snap.Models.Pro = ev.Pro
		}
		if ev.Role != "" {
			h.snap.Models.ActiveRole = ev.Role
		}

	case "plan":
		// createplan → 步骤;todo / 其它 → 计划。对齐 TUI 的 计划/步骤 两套。
		if ev.PlanKind == "createplan" {
			h.snap.Step = append([]PlanNode(nil), ev.Plan...)
		} else {
			h.snap.Plan = append([]PlanNode(nil), ev.Plan...)
		}

	case "plan_status":
		// 节点 id 可能在 计划 或 步骤 任一份里,两边都找。
		for _, list := range [][]PlanNode{h.snap.Plan, h.snap.Step} {
			for i := range list {
				if list[i].ID == ev.ID {
					if ev.Status != "" {
						list[i].Status = ev.Status
					}
					if ev.Summary != "" {
						list[i].Summary = ev.Summary
					}
				}
			}
		}

	case "usage":
		h.snap.Usage = ev.Usage

	case "done":
		h.snap.Streaming = false
		h.openAssistant = -1
		h.openThinking = -1

	case "error":
		h.snap.Streaming = false
		h.openAssistant = -1
		h.openThinking = -1

	case "queued":
		// 排队待发送列表整份覆盖(TUI 侧每次增删都重推);空 = 队列已清空。
		h.snap.Queued = append([]string(nil), ev.Queued...)

	case "ask_request":
		h.snap.AskQuestions = ev.Questions
	case "ask_resolved":
		h.snap.AskQuestions = nil
	case "interrupted":
		// 用户中断:停掉 streaming,清掉任何待答的 review/ask 弹层与排队。
		h.snap.Streaming = false
		h.snap.ReviewPending = nil
		h.snap.AskQuestions = nil
		h.snap.Queued = nil
		h.openAssistant = -1
		h.openThinking = -1
	case "review_request":
		h.snap.ReviewPending = &ReviewInfo{Name: ev.Name, Args: ev.Args}

	case "review_resolved":
		h.snap.ReviewPending = nil

	case "lang":
		if ev.Text != "" {
			h.snap.Lang = ev.Text
		}

	case "vendor":
		if ev.Text != "" {
			h.snap.Vendor = ev.Text
		}

	case "routing":
		if ev.Text != "" {
			h.snap.Routing = ev.Text
		}

	case "mode":
		if ev.Text != "" {
			h.snap.Mode = ev.Text
		}

	case "sandbox":
		if ev.Text != "" {
			h.snap.Sandbox = ev.Text
		}

	case "working_mode":
		if ev.Text != "" {
			h.snap.WorkingMode = ev.Text
		}

	case "codegraph":
		if ev.Text != "" {
			h.snap.CodeGraph = ev.Text
		}

	case "show_thinking":
		// 只影响之后的思考显示;已内联的 thinking 消息保留(对齐 TUI 的切换语义)。
		h.snap.ShowThinking = ev.Text == "on"
		if !h.snap.ShowThinking {
			h.openThinking = -1
		}

	case "balance":
		// 余额可能从有值变 "-"(切到不支持的供应商),不能用非空守卫,直接覆盖。
		h.snap.Balance = ev.Text

	case "sessions":
		h.snap.Sessions = append([]SessionInfo(nil), ev.Sessions...)

	case "session_loaded":
		// 切换 / 新建会话:重置聊天与本轮派生状态,载入新会话的消息。
		h.snap.Messages = append([]Message(nil), ev.Messages...)
		h.snap.Plan = []PlanNode{}
		h.snap.Step = []PlanNode{}
		h.snap.ToolCalls = []ToolCallView{}
		h.snap.Usage = nil
		h.snap.ReviewPending = nil
		h.snap.Streaming = false
		h.snap.Queued = nil
		h.openAssistant = -1
	}
	return ev
}

// setToolStatus 按 tool_result 事件写回一条工具条的状态与输出。
// 抽出来是因为 ToolCallView 和对话流里的 Message 各存一份同样的状态,配对成功后
// 两边要写一样的东西(并发配对改成按 id 之后,这段重复了四处)。
func setToolStatus(status, output *string, ev Event) {
	if ev.Success != nil && *ev.Success {
		*status = "done"
	} else {
		*status = "failed"
	}
	*output = ev.Output
}
