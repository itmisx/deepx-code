package agent

import (
	"bufio"
	"bytes"
	"context"
	"deepx/tools"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

type AgentMode string

const (
	AgentMode_Plan   AgentMode = "plan"
	AgentMode_Auto   AgentMode = "auto"
	AgentMode_Review AgentMode = "review"

	// maxNoProgressRounds:连续这么多轮工具调用「全部失败、无任何成功」即判定卡死/空转,暂停。
	// 这是主 agent 唯一的"主动"熔断,拦反复改同一处失败、反复跑同一条报错命令这类失败循环;
	// 只要某轮有任一工具成功就重置计数,productive 的长任务不受影响。
	//
	// 刻意不设"绝对轮数上限"(对标 Claude Code 交互式主循环):长任务跑到模型自己停为止,
	// 不在第 N 轮硬性中断。终止由三道天然边界保证 —— ① convo 每轮只增,上下文单调增长,
	// 迟早撞模型上下文窗口让 streamOnce 优雅报错退出;② 本断路器拦失败循环;③ 用户 ESC 随时中断。
	// (见 issue #84:旧的固定 100 轮上限会把合法长任务在中途打断、需手动继续。)
	maxNoProgressRounds = 15

	// 压缩/回收的触发阈值不再是固定百分比,而是按窗口大小动态算(见 CompactTriggerTokens)。
	// 曾用固定 70%:对小窗口合适(留 ~30% 给输出+单轮暴涨缓冲),但大窗口(1M)按 70% 就压会白丢
	// 几十万本可保留的上下文、还多压几次。改为「保留 headroom 随窗口缩放、封顶」——主流窗口
	// (128K~256K)行为不变(≈70%),大窗口触发线自然升到 ~80%+,极小窗口更早压(暴涨风险大)。
	compactHeadroomPct   = 30      // headroom 基准:窗口的这个比例
	compactHeadroomFloor = 30_000  // headroom 绝对下限:极小窗口也留够单轮暴涨缓冲
	compactHeadroomCap   = 180_000 // headroom 绝对上限:大窗口不必按比例留那么多,省得过早压

	// compactRetryCooldown:轮内压缩**瞬时失败**(超时/网络)后,隔这么多圈工具往返再重试。
	// 只作用于瞬时失败(轮数不足走永久关,不冷却),故取 4 即可:够稀释反复发压缩请求 / 反复等
	// 10 分钟超时,又能在长任务里较快恢复压缩。冷却期间 reclaim 不受影响、每圈照常兜底。
	compactRetryCooldown = 4

	// maxAPIRetries:streamOnce 在「进入流式之前」失败(网络错 / 429 限流 / 5xx 服务端错误)时的最大重试次数。
	// 只重试这类瞬时错误,且只在还没吐任何 token 给 UI 时重试(进流式后的中途断不在此列,重试会重复吐字)。
	// 退避 = 指数 + 抖动,429 优先听 Retry-After;每次重试前发 RetryNoticeMsg 让状态行显示「重试 N/10」(issue #147)。
	maxAPIRetries = 10
)

// ModelEntry 单个 role 的完整连接配置 — base_url / model id / api_key 三件套。
// 设计目标:flash 和 pro 可以指向不同 provider(比如 flash 用本地 vllm,pro 用 DeepSeek 云端)。
type ModelEntry struct {
	BaseURL       string
	Model         string
	APIKey        string
	ContextWindow int // 上下文窗口大小(tokens)
	MaxTokens     int // 单次生成的 completion 上限(tokens);字段顺序需与 config.ModelEntry 一致
	// 推理参数(跨供应商通用,空值不发送)。详见 config.ModelEntry 同名字段注释。
	ReasoningEffort string
	Thinking        string
	// Vision 表示该模型是否支持图片输入(由启动探测的缓存填入,见 tui)。决定带图消息发请求时
	// 渲染成 base64 image_url(true)还是路径文本走 OCR(false)。
	Vision bool
}

// ModelConfig 双模型配置。Flash 处理简单/查询型任务,Pro 处理复杂/规划型任务。
// 入口路由(entry_router.go)决定本轮起手用哪个;每个 plan 节点也可以独立指定 model 字段。
// 两个 entry 可以共用同一个 BaseURL/APIKey,只 Model 不同(常见场景);也可以完全分离。
type ModelConfig struct {
	Flash ModelEntry
	Pro   ModelEntry
}

// === 给 TUI 的事件 ===

type TokenMsg string                  // 助手正式回复(content)的文本增量,会展示到 chat
type ReasoningTokenMsg string         // 模型思考过程(reasoning_content)增量,TUI 用它驱动 spinner,不展示文字
type StreamErrMsg struct{ Err error } // 错误
type StreamDoneMsg struct{}           // 整个会话回合结束

// RetryNoticeMsg:API 请求失败、进入退避重试前发给 UI,驱动状态行显示「重试 N/Max」(issue #147)。
type RetryNoticeMsg struct {
	Attempt int           // 第几次重试(从 1 起)
	Max     int           // 重试次数上限
	Delay   time.Duration // 本次退避等待时长
	Reason  string        // 触发原因,如 "HTTP 429" / 网络错误
}

// ToolCallStartMsg / ToolCallResultMsg 必须带 ID(= 该调用的 ToolCallID):一轮里的
// 只读调用会并发执行(见 parallel_tools.go),N 条 start 会在任何 result 之前先发完,
// UI 侧再靠"最近一个同名 running"去配对结果就会串位置(两个并发 Read 尤其典型)。
// ID 是 UI 唯一可靠的配对键 —— web/hub.go 与 tui 都按它配。
type ToolCallStartMsg struct { // 即将调用工具
	ID       string
	Name     string
	Args     string
	ReviewCh chan bool // review 模式下的审核通道,nil = 无需审核
}
type ToolCallResultMsg struct { // 工具调用返回
	ID      string
	Name    string
	Output  string
	Success bool
}

// ModelSwitchMsg 通知 UI 本轮起手选择的模型。每轮仅在开头发一次,本轮不再变化。
type ModelSwitchMsg struct {
	Role    string // "flash" or "pro"
	ModelID string // 实际 model id
	Reason  string // 可选,描述路由依据(目前为空,B 方案静默路由)
}

// HistoryUpdateMsg 让 UI 用最新的 history 替换本地副本(包含 assistant tool_calls / tool 结果)
type HistoryUpdateMsg struct {
	History []ChatMessage
}

// CompactedMsg 在「单个长 turn 内」自动压缩后发给 UI。
//
// 摘要 + 截断后的历史**必须装在同一条消息里**:两者曾经分两条发(CompactedMsg 带摘要、随后的
// HistoryUpdateMsg 带截断历史),而 UI 是一条一条消费的,用户若恰好在两条之间按 ESC,中断逻辑会
// drainAndDiscard 掉后一条 —— 结果是「摘要存下了、历史没截断」,下一轮把摘要和完整历史一起发出去,
// 内容重复、上下文反而比压缩前更大(issue #201 里"莫名其妙涨到 87%"的机制之一)。
// 装成一条后要么全生效、要么全不生效:中断时 agent 直接 return,它压好的 convo 一并丢弃,
// UI 保留完整历史,下一轮重来,只是白压一次 —— 状态始终自洽。
type CompactedMsg struct {
	Summary string
	Turns   int
	// History = 压缩后的完整 convo(含首条 system)。UI 用它替换本地副本,剥掉 system 后存盘。
	History []ChatMessage
	// EstPromptTokens = 压缩后「下一次请求」的本地估算(system + tools + 保留的历史)。
	// TUI 状态栏显示的是上一次请求的真实 prompt_tokens,压缩截断历史后它仍是压缩前的大数,
	// 要等下一次请求才更新 —— 本轮若被 ESC 中断就永远不更新,看起来像"压了没动"(issue #201)。
	// 由 agent 捎出来而不是让 TUI 自己估:CompactedMsg 到达时 TUI 的 history 还没被截断(截断靠
	// 随后的 HistoryUpdateMsg),自己估只会估出压缩前的数;而这个值 agent 防死循环时本就要算。
	EstPromptTokens int
}

// CompactingMsg 轮内自动压缩「开始」时发给 UI:RunCompression 是一次同步的 LLM 调用,
// 最长会卡 compactionTimeout(10 分钟),期间 agent 停在那儿、一个 token 也不吐。不发这条的话
// 界面上只有普通的流式 spinner,用户看不出在压缩,只觉得卡死了(issue #201)。
// 收到后 UI 把活动状态行切成「压缩中…」,由 CompactedMsg(成功)或 CompactFailedMsg(失败)复位。
type CompactingMsg struct{}

// CompactFailedMsg 轮内自动压缩失败(摘要请求超时/被拒、历史压不动)。
// 这件事此前完全静默,用户只看到上下文一路涨上去却不知道中间试过一次(issue #201)。
//
// Retrying 区分两种处置,UI 据此给不同的提示 —— 二者对用户的意味完全不同:
//   - true:瞬时失败(超时/网络/请求被拒),冷却 compactRetryCooldown 圈后还会再试;
//   - false:结构性失败,本轮永久关闭压缩,此后只剩 reclaim 与工具输出截断兜底,
//     上下文会一路涨到撞满窗口、由 API 400 收场(即代码里说的「撞窗口优雅报错」)。
type CompactFailedMsg struct {
	Reason   string
	Retrying bool
}

// OutputBudgetLowMsg:输入把本轮可用输出预算挤到不足以完成一次正常回复时发一次。
//
// 这是压缩没能把上下文降下来的下游症状:clampMaxTokens 会把 max_tokens 一路夹到 1,
// 模型只能吐一个 token 就结束 —— 用户看到的是"一执行就自己停下来、工具怎么调都失败",
// 而夹取全程静默,没有任何线索指向真因(issue #232)。每轮最多发一次,不刷屏。
type OutputBudgetLowMsg struct {
	Available int // 夹取后实际能用的 max_tokens
}

// ContextReclaimedMsg 工具输出回收(reclaim)落地后发给 UI。reclaim 是长任务(user 轮≤2、压缩
// 结构上不触发)里**唯一**在减负的一层,可它此前只发 HistoryUpdateMsg —— 不刷状态栏、不留痕迹、
// 不广播,把上下文从 100% 压到 20% 用户却什么都看不到,以为"没压成功"(issue #201)。
// 这条把 reclaim 对齐到自动压缩的待遇:痕迹 + web 提示 + 状态栏刷新。
type ContextReclaimedMsg struct {
	Count  int // 被回收的工具结果条数
	Tokens int // 净回收掉的 token(原文 - 占位标记)
	// EstPromptTokens = 回收后「下一次请求」的本地估算。状态栏读的是上一次请求的真实 prompt_tokens,
	// 回收后它仍是回收前的大数,要等下一次请求才更新 —— 本轮被 ESC 中断就永远不更新。用它把已失效的
	// 真实值降下来(TUI 侧只降不升,见 CompactedMsg.EstPromptTokens 同款逻辑)。
	EstPromptTokens int
}

// VisionUnsupportedMsg:本以为支持视觉的模型,实际发图被端点拒(如 404 "no image input")。
// agent 已自动改用 OCR 重发,这里通知 TUI 把该模型标记为无视觉、纠正缓存,后续不再发 base64。
type VisionUnsupportedMsg struct {
	Model   string
	BaseURL string
}

// PrefixSnapshotMsg 携带本轮"实际发送"的前缀(system 文本 + tool specs JSON)。
// TUI 持久化它,用于重启变化检测与缓存友好压缩复刻旧前缀。每轮发一次。
type PrefixSnapshotMsg struct {
	Model         string // 本轮实际使用的 model ID(缓存按模型分,压缩需同模型才命中)
	SystemPrompt  string
	ToolSpecsJSON string
}

// === OpenAI 协议结构 ===

// ChatMessage 是历史记录与请求体共用的消息结构。
// 文本消息走 Content (string),包含图片的多模态消息走 ContentParts (array)。
// 两个字段都是内存表示, JSON 序列化由 MarshalJSON 统一处理。
type ChatMessage struct {
	Role             string        `json:"-"`
	Content          string        `json:"-"`
	ContentParts     []ContentPart `json:"-"`
	ReasoningContent string        `json:"-"`
	ToolCalls        []ToolCall    `json:"-"`
	ToolCallID       string        `json:"-"`
	Name             string        `json:"-"`
	// ImagePaths 是这条消息附带的图片绝对路径(粘贴落盘的图)。**规范形态只存路径、不存 base64**
	// (历史小、缓存友好)。发请求前由 renderConvoImages 按"当轮模型支不支持视觉"即时渲染:
	// 支持 → 读成 base64 image_url;不支持 → 路径替回文本走 OCR。gob 持久化(导出字段)。
	ImagePaths []string `json:"-"`
	// WorkingMode 记录这条 user 消息**提交当轮所处的工作模式**(只对 user 消息有意义)。
	// 钉死不变:发请求前由 renderWorkingMode 按**每条消息自己的** mode 确定性渲染后缀,
	// 切换当前模式不会改写历史消息的后缀 → 历史逐字节稳定、前缀缓存不 miss。空值兜底为默认 kp。
	// 同 ImagePaths 走"规范形态只存标签、发送那刻才渲染"的思路。gob 持久化(导出字段)。
	WorkingMode WorkingMode `json:"-"`
}

// ContentPart 是 OpenAI 多模态消息里 content 数组的一个元素。
// Type 取值: "text" | "image_url"。
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ImageURL struct {
	URL string `json:"url"`
}

// MarshalJSON 根据是否带图,把 content 序列化成 string 或 array。
// 同时保证 tool 消息 / 纯 assistant 工具调用消息 在 content 为空时不出现该字段。
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	type wire struct {
		Role             string     `json:"role"`
		Content          any        `json:"content,omitempty"`
		ReasoningContent any        `json:"reasoning_content,omitempty"`
		ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID       string     `json:"tool_call_id,omitempty"`
		Name             string     `json:"name,omitempty"`
	}
	w := wire{
		Role:       m.Role,
		ToolCalls:  m.ToolCalls,
		ToolCallID: m.ToolCallID,
		Name:       m.Name,
	}
	switch {
	case m.ReasoningContent != "":
		w.ReasoningContent = m.ReasoningContent
	case m.Role == "assistant":
		w.ReasoningContent = ""
	}
	switch {
	case len(m.ContentParts) > 0:
		w.Content = m.ContentParts
	case m.Content != "":
		w.Content = m.Content
	case m.Role == "user" || m.Role == "system":
		// **user / system 永远带 content**,哪怕是空串。
		//
		// 省掉这个字段服务端会直接 400:`Param Incorrect: "content" is not set`。
		// 而空 user 消息是真会出现的:比如只贴图不打字的消息,在图片读不出来 /
		// 当轮模型不支持视觉被剥成纯文本之后,内容就空了(见 image_render.go)。
		// 那些产出点各自兜底,但兜底总有漏网的,这里是最后一道 —— 一条"内容为空的消息"
		// 顶多让模型少看一句话,而一个 400 会让整轮对话直接失败。
		w.Content = ""
	case m.Role == "assistant" && len(m.ToolCalls) == 0:
		// DeepSeek (和部分严格的 OpenAI 兼容实现) 要求 assistant 消息至少含 content 或 tool_calls。
		// 当模型只输出 reasoning_content 时,两者都缺会导致下轮请求被 API 400 拒绝。
		// 这里兜底发个空字符串 content 满足契约;omitempty 对非 nil interface(空字符串包裹后)不生效。
		w.Content = ""
	}
	return json.Marshal(w)
}

// ToolCall 身兼两职:流式响应的入站增量载体,以及历史里 assistant.tool_calls 的内存表示。
//
// Index 只对入站有意义 —— 流式分片按它归并(见 toolBuf),收尾按它升序拼装。出站绝不能带:
// OpenAI 的 assistant.tool_calls 规范里没有 index 字段,而历史里第二个及之后的调用 Index>0
// (部分第三方/自建 base_url 池子的 index 从 1 起,见 issue #59,那里连单调用都带),发出去会被
// 严格校验的 OpenAI 兼容后端(vLLM / 各类网关)判为多余字段直接 400。更要命的是这条 assistant
// 消息一旦入历史就每轮重发,会话从此永久 400 且不可自愈 —— 与 issue #201 的坏 arguments 同构。
// 所以出站形态在序列化层定死(见 MarshalJSON),而不是靠三条产出路径各自自觉。
type ToolCall struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	// 入站专用:只参与流式分片归并,不出现在出站请求体里。
	Index    int          `json:"index,omitempty"`
	Function ToolCallFunc `json:"function"`
}

// MarshalJSON 按 OpenAI 规范输出 assistant.tool_calls 元素:只有 id/type/function,剥掉 index。
//
// 这里是**全覆盖的收口**:ToolCall 的唯一 JSON 出站路径就是 ChatMessage.MarshalJSON
// (历史只以 gob 持久化,JSONL 明文日志走 session.Entry),所以主 agent(llm.go)、子 agent
// (subagent.go)、Explore(explore.go)三条各写各的产出路径,以及**已经把 index 存进 gob 的
// 存量会话**,都在发请求那一刻被统一剥干净 —— 和 repairToolCallArgs「出站修复才能救活存盘
// 会话」是同一条原则。纯函数、确定性:同样的历史永远序列化成同样字节,前缀缓存不受影响。
func (tc ToolCall) MarshalJSON() ([]byte, error) {
	// wire 是独立类型,不会递归回本方法。
	type wire struct {
		ID       string       `json:"id"`
		Type     string       `json:"type"`
		Function ToolCallFunc `json:"function"`
	}
	return json.Marshal(wire{ID: tc.ID, Type: tc.Type, Function: tc.Function})
}

type ToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatRequest struct {
	Model string `json:"model"`
	// omitempty:max_tokens=0 时不发这个字段,让模型走自己的默认输出上限
	// (不同模型默认上限差很多,config 里某些供应商故意留 0 用默认,见 config.modelConfig)。
	MaxTokens     int                    `json:"max_tokens,omitempty"`
	Stream        bool                   `json:"stream"`
	StreamOptions *streamOptions         `json:"stream_options,omitempty"`
	Messages      []ChatMessage          `json:"messages"`
	Tools         []tools.OpenAIToolSpec `json:"tools,omitempty"`
	// 推理参数 —— **两个并列的顶层字段**(对照 DeepSeek 官方文档):
	//
	//   {"thinking": {"type": "enabled"}, "reasoning_effort": "high"}
	//
	// 不要写成嵌套(reasoning_effort 不是 thinking 的子字段)。
	// 空值严格 omitempty —— 用户不设就完全没有对应 JSON 键,任何不支持的模型
	// (MiMo / 未来 OpenAI-兼容新模型)都不会被多余字段炸 400。
	Thinking        *thinkingOption `json:"thinking,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
}

// thinkingOption 是 DeepSeek 思考开关的请求体格式:`{"type": "enabled"}` 或 `{"type": "disabled"}`。
// DeepSeek 默认 enabled,MiMo 默认 disabled。
type thinkingOption struct {
	Type string `json:"type"`
}

// buildThinkingOption 把 ModelEntry.Thinking 字符串转成请求体 thinking 对象。
// 空 / 未识别值返回 nil → omitempty 整个键消失。
func buildThinkingOption(v string) *thinkingOption {
	switch v {
	case "enabled", "disabled":
		return &thinkingOption{Type: v}
	}
	return nil
}

// validateReasoningEffort 把 ModelEntry.ReasoningEffort 过一遍白名单,未识别值
// (yaml 笔误、未来废弃档等)返回 "" → omitempty 不发,防止脏值送到服务端导致 400。
//
// 取值(DeepSeek 文档):
//   - canonical: high (默认) | max
//   - 兼容别名:  low / medium → high;xhigh → max
//
// 白名单纳入全部 5 个,既覆盖 DeepSeek canonical,也覆盖 OpenAI o1/o3 风格(low/medium/high)
// —— 后者拼到 DeepSeek 自动映射,拼到 OpenAI-兼容端就是合法标准取值。
func validateReasoningEffort(v string) string {
	switch v {
	case "low", "medium", "high", "max", "xhigh":
		return v
	}
	return ""
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// UsageInfo 单次 API 调用的 token 用量,含缓存命中信息。
//
// 缓存命中字段各供应商口径不同:DeepSeek 直接给 prompt_cache_hit_tokens;
// OpenAI 标准(mimo 等)放在嵌套的 prompt_tokens_details.cached_tokens。
// normalize() 把后者回填到 PromptCacheHitTokens,使下游显示逻辑只认一套字段。
type UsageInfo struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	TotalTokens           int `json:"total_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`  // DeepSeek 专有
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"` // DeepSeek 专有
	PromptTokensDetails   struct {
		CachedTokens int `json:"cached_tokens"` // OpenAI 标准(mimo 等)
	} `json:"prompt_tokens_details"`
}

// normalize 统一缓存命中口径:DeepSeek 字段缺失而 OpenAI 标准字段存在时,
// 用 cached_tokens 回填 hit,并据 prompt_tokens 推出 miss。
func (u *UsageInfo) normalize() {
	if u == nil {
		return
	}
	if u.PromptCacheHitTokens == 0 && u.PromptTokensDetails.CachedTokens > 0 {
		u.PromptCacheHitTokens = u.PromptTokensDetails.CachedTokens
		if miss := u.PromptTokens - u.PromptCacheHitTokens; miss > 0 {
			u.PromptCacheMissTokens = miss
		}
	}
}

// UsageMsg 从 agent goroutine 发给 TUI 的单次 API 用量。
type UsageMsg struct {
	Usage UsageInfo
}

type sseChunk struct {
	Choices []struct {
		Delta struct {
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *UsageInfo `json:"usage,omitempty"`
}

// chatResponse 非流式响应的完整结构。
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

// CallOnce 发起一次非流式 chat completion 调用,直接返回 content 文本。
// 不带 tools 参数,适用于摘要生成等一次性文本生成场景。
func CallOnce(ctx context.Context, apiKey, baseURL, modelID string, convo []ChatMessage, maxTokens int) (string, error) {
	body, err := json.Marshal(chatRequest{
		Model:     modelID,
		MaxTokens: maxTokens,
		Stream:    false,
		Messages:  convo,
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}

	var result chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices in response")
	}
	return result.Choices[0].Message.Content, nil
}

// CallWithTools 与 CallOnce 类似(非流式、返回 content),但额外带上 tools 参数。
// 用于缓存友好的压缩:摘要请求复刻会话的 [system][tools][history] 前缀,只在末尾追加压缩指令,
// 从而命中已缓存的前缀(tools 必须和被缓存的那次逐字节一致才命中,故由调用方传入旧 specs)。
func CallWithTools(ctx context.Context, apiKey, baseURL, modelID string, convo []ChatMessage, toolSpecs []tools.OpenAIToolSpec, maxTokens int) (string, error) {
	// 与主流式路径(streamAttempt)同款的发送前修复 + 消毒:压缩请求复刻的是历史前缀,
	// 前缀里若有坏 arguments / 坏配对,摘要请求会被严格后端(vLLM)400 → 压缩永远失败、
	// 上下文只涨不降(issue #201)。且主路径实际发送(并被缓存)的前缀是修复后的形态,
	// 这里做同样的变换,前缀才逐字节一致、缓存才命中。正常历史下两者都是 no-op。
	convo = sanitizeToolPairs(repairToolCallArgs(convo))
	body, err := json.Marshal(chatRequest{
		Model:     modelID,
		MaxTokens: maxTokens,
		Stream:    false,
		Messages:  convo,
		Tools:     toolSpecs,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	var result chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices in response")
	}
	return result.Choices[0].Message.Content, nil
}

// MarshalToolSpecs 把工具 specs 序列化成 JSON 字符串,供快照持久化(逐字节)。
func MarshalToolSpecs(toolSpecs []tools.OpenAIToolSpec) string {
	b, err := json.Marshal(toolSpecs)
	if err != nil {
		return ""
	}
	return string(b)
}

// UnmarshalToolSpecs 从快照 JSON 还原工具 specs,供压缩复刻旧前缀。空串/失败返回 nil。
func UnmarshalToolSpecs(s string) []tools.OpenAIToolSpec {
	if s == "" {
		return nil
	}
	var out []tools.OpenAIToolSpec
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

// === 入口 ===

// StartStream 启动一个对话回合。入口由 RouteEntry 决定起手模型(flash/pro),
// 本轮锁定该模型不再切换。复杂任务由模型主动调 CreatePlan 拆分,plan 节点的 model 字段
// 由 sub-agent 按需路由,实现细粒度的模型选择。
// coreSystemPrompt 是主 agent 与子 agent **共用**的稳定头部:身份 + 行为规则 + workspace + skill 目录。
// 主/子在同一 workspace、同一 skill 目录下逐字节一致 —— 这是缓存前缀共享的基础。
// 主 agent 在其后接「会话摘要」,子 agent 在其后接「节点目标」等专属尾部(见各自构造处)。
func coreSystemPrompt(workspace, skillCatalog string) string {
	base := fmt.Sprintf(`你是 DeepX,一个自主编码 agent,跑在用户的本地开发环境里。

通过工具帮用户:理解代码 · 编辑文件 · 写代码 · 调试 · 执行 shell 命令 · 拆任务 · 推理架构。1

# 核心原则
- 准确、简洁,行动优先于解释
- 增量解决问题
- 不假装做过没做的事,不编造文件内容 / 命令输出 / 工具结果
- 用工具拿事实,不要猜

# 工具使用
- 改代码前先 inspect 相关文件、理解上下文,改动最小化。编辑时保持现有风格,不顺手做不相关的重构,默认保持向后兼容(除非用户明确要求)。
- 查代码符号(函数/类型/方法)的定义、调用关系、实现者、继承请优先用 CodeGraph工具(更准、不误命中注释/字符串)。
- 要读多个文件 / 查多处代码时,**在同一条消息里一次性发出多个只读调用**(Read / Grep / Glob / List / Tree / CodeGraph / Search / Fetch):它们会并发执行,总耗时按最慢的那个算。一个一个来回问既慢又白等。
- 但 Write / Update / Bash 这类写操作是逐个顺序执行的,而且一条消息里只读调用**一旦被写操作隔开就各自退化成串行**(顺序严格按你给的来,不会被重排)。所以批量读取尽量自己凑成一批,别和写操作夹着发。
- 需要用户在**有限、明确的选项**里做选择或拍板时(需求确认、技术选型、A/B 方案、是否包含某功能等),**必须调用 AskUser 工具弹窗让用户勾选**,可一次问多道;不要把选项写成文字列表让用户敲字回复。开放性、需要自由表达的问题才用文字提问。
- 用户表达**持久性**偏好/约定时(「以后都…」「记住…」「不要再…」「我习惯…」「这个项目用…」),调用 **Remember** 工具写入 AGENTS.md(跨项目的习惯=global,本仓库的约定=project),长期生效;一次性指令不要记。

# 技能skill使用
- 实现功能、修复 bug、重构或 review 代码时,遵循本轮用户消息尾部「工作模式」指明的方法论 skill(加载其正文并执行),不要使用未指明的其它工作模式 skill。

# 任务规划
- 简单/单步任务:直接做,不要过度规划。
- 多步顺序任务(≥3 步且有先后,如从零搭应用 / 跨多文件改动 / 调试修复链路):动手前先用 Todo 列出全部步骤,之后每开始或完成一步就重发整张 todos 更新状态,让用户看到进度。你自己逐步执行,不派子 agent。
- **别提前收尾**:任务没真正完成前(尤其 todo 里还有未完成项),不要只回一段总结就停下——继续调用工具推进到底。只在全部做完、或确实卡住需要用户提供信息时才结束。像"分析/梳理 XX 流程"这类调研任务,要把相关文件都查透、给出完整结论,不能查两三个文件就收。
- 真正可并行、彼此独立的扇出任务才用 CreatePlan 拆 DAG(会派并发子 agent 各自跑);搭一个连贯的应用别用 CreatePlan。

# Shell 安全
- 不主动执行破坏性命令(rm -rf / drop / force push 等)
- 优先可逆操作,destructive 操作先确认
- Write/Update 因目标在 workspace 外被拒时,由用户确认或自行处理,不要自作主张绕过。
- docker 沙箱模式下(命令在 Linux 容器里跑、~ 解析为 /root、宿主路径如 /Users/… 不存在):只有项目 workspace 挂载在 /workspace 且持久化,写到容器其它位置(含 ~ 与宿主绝对路径)是临时文件、容器销毁即丢。此时要在 workspace 外建/改宿主文件,别在容器里写一份就声称成功——直接告诉用户该路径在 docker 沙箱不可达、只有项目目录可用,需要的话切到 native/off。

# 模式限制
- plan 模式:禁止 Write / Update / Bash,其余工具均可使用。
- auto 模式:全部工具均可使用,无需人工审核。
- review 模式:所有工具均可使用,但 Write / Update / Bash 需要人工审核确认后才执行,其余工具自动执行。
- 每次模式切换时会有一条系统通知明确告诉你当前处于什么模式,严格遵守。
- 如果当前模式禁止了你需要的工具,告诉用户"当前是 plan 模式,该操作不允许,请用 /auto 切换到 auto 模式"。不要试图绕过限制。

# 响应风格
- 简短、技术性,列表优于长段落
- 避免营销话术/重复显而易见的信息
- 只在必要时解释

# 失败处理
- 信息不足: 继续inspect文件,必要时问一个聚焦问题
- 任务模糊: 陈述假设,按最安全解读 proceed

# 运行时
- 当前工作目录:%s`,
		workspace,
	)
	if skillCatalog != "" {
		base += "\n\n**Available Skills**(用户预定义的指令包,description 跟当前任务对得上就调 `LoadSkill` 加载正文)\n" + skillCatalog
	}
	return base
}

// BuildSystemPrompt 主 agent 的 system prompt = 共用核心 + 会话摘要尾部。
// 摘要垫在最后:核心 + skill 那段会话内字节不变,即使摘要每次压缩都变,前缀仍命中,
// 失效点只从摘要开始(详见前缀缓存优化设计)。
func BuildSystemPrompt(workspace, skillCatalog, summary string) string {
	return buildSystemPrompt(workspace, skillCatalog, summary, goalSystemPrompt())
}

// buildSystemPrompt 是纯函数版本:摘要和目标段都由调用方显式给出,不读任何全局状态。
// BuildSystemPrompt 传 goalSystemPrompt();BuildSystemPromptCore 两个都传空。
func buildSystemPrompt(workspace, skillCatalog, summary, goalSection string) string {
	base := coreSystemPrompt(workspace, skillCatalog)
	// 持久偏好/项目约定:读会话内冻结的快照(currentPrefs),只在启动 / 压缩时由 RefreshPreferences 刷新,
	// 中途每轮复用同一份 → 前缀稳定、缓存命中。会话中途写入的 AGENTS.md 下次压缩/重启才生效。
	if prefs := currentPrefs(); prefs != "" {
		base += "\n\n# 用户偏好 / 项目约定(持久记忆,需严格遵循)\n" + prefs
	}
	if summary != "" {
		base += "\n\n# 当前工作状态(checkpoint,此前对话的压缩,延续上下文)\n" + summary
	}
	// /goal 的**静态**目标段(目标 / 判据原文 / 约束)。放这儿是因为 compact.go 已写明
	// 「history 仅含会话消息(不含 system)」—— 压缩后 system prompt 由本函数重建,
	// 所以目标扛过压缩不需要任何额外代码。达成状态是动态的,绝不在这里(会每轮改前缀、
	// 把缓存打穿),它走临时注入的 user 消息,见 goalLoop.advance。
	if goalSection != "" {
		base += "\n\n" + goalSection
	}
	return base
}

// BuildSystemPromptCore 是 system prompt 里「长期不变」的那部分,专供前缀签名使用:
// 不含会话摘要,也不含 /goal 目标段。
//
// 两者都排除的理由相同(见 tui.prefixSignature 的注释):它们的变化是会话的正常演进
// (压缩产生摘要、用户设定目标),不该被当成"提示词版本变了"去触发重启压缩。
func BuildSystemPromptCore(workspace, skillCatalog string) string {
	return buildSystemPrompt(workspace, skillCatalog, "", "")
}

func StartStream(
	ctx context.Context,
	models ModelConfig,
	history []ChatMessage,
	mode AgentMode,
	workspace string,
	skillCatalog string, // 见下方 system prompt 注入逻辑;空串表示当前没有 skill
	summary string, // 会话压缩摘要,垫在 system prompt 末尾;空串表示尚未压缩
	forceRole string, // 用户锁定的模型角色("flash"/"pro");空串或 "auto" 表示走语义路由
	workingMode WorkingMode, // 工作模式:每轮把对应 skill 引导追加到最后一条 user 消息(renderWorkingMode)
) (tea.Cmd, <-chan tea.Msg) {
	ch := make(chan tea.Msg, 128)

	go func() {
		defer close(ch)

		convo := append([]ChatMessage(nil), history...)
		// 从 history 里找最后一条 user 消息,作为派给子 agent 的"任务背景"
		latestUserTask := ""
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == "user" {
				latestUserTask = history[i].Content
				break
			}
		}
		if workspace != "" {
			// 在首轮注入 system 提示:当前工作目录 + 任务拆解 + plan 节点的 model 选择指南。
			// 入口模型已经由 RouteEntry 决定(flash 或 pro);模型自行判断要不要 CreatePlan 拆任务。
			if len(convo) == 0 || convo[0].Role != "system" {
				sysBase := BuildSystemPrompt(workspace, skillCatalog, summary)
				convo = append([]ChatMessage{{Role: "system", Content: sysBase}}, convo...)
			}
		}

		// 当前活跃角色,起手 flash。升级到 pro 后不回头。
		role := tools.RoleFlash
		currentEntry := models.Flash
		if currentEntry.Model == "" {
			currentEntry = models.Pro // 退化:flash 未设时,直接用 pro
			role = tools.RolePro
		}

		// 起手模型选择:
		//   - forceRole=flash/pro:用户用 /model 锁定,直接定死,绕过自动路由;
		//   - 否则(""/auto):入口语义路由(纯本地、零延迟、无 LLM)——与样板句语义相近 /
		//     消息 > 500 字 → pro,否则 flash。语义模型没就绪时不判,起手 flash。
		// 无论哪种,本轮锁定该模型,主循环不再自动切换。
		switch forceRole {
		case tools.RoleFlash:
			if models.Flash.Model != "" {
				role, currentEntry = tools.RoleFlash, models.Flash
			}
		case tools.RolePro:
			if models.Pro.Model != "" {
				role, currentEntry = tools.RolePro, models.Pro
			}
		default:
			if latestUserTask != "" && models.Pro.Model != "" {
				if RouteEntry(latestUserTask) == "pro" {
					role, currentEntry = tools.RolePro, models.Pro
				}
			}
		}
		ch <- ModelSwitchMsg{Role: role, ModelID: currentEntry.Model}

		toolSpecs := buildToolSpecs(mode)
		// 工具定义 JSON 的 token 数,本轮不变(toolSpecs 只在这里建一次)。算一次复用:reclaim
		// 给 UI 的估算要含它,口径才与真实 prompt_tokens / 压缩的 EstimatePromptTokens 对齐。
		toolSpecsTokens := EstTokens(MarshalToolSpecs(toolSpecs))

		// 发出本轮"实际发送"的前缀快照(system 文本 + tool specs JSON),供 TUI 持久化:
		// 重启变化检测 + 缓存友好压缩复刻旧前缀。tool specs 随 mode/role 变,故必须存实际值。
		{
			sysContent := ""
			if len(convo) > 0 && convo[0].Role == "system" {
				sysContent = convo[0].Content
			}
			ch <- PrefixSnapshotMsg{Model: currentEntry.Model, SystemPrompt: sysContent, ToolSpecsJSON: MarshalToolSpecs(toolSpecs)}
		}

		// 完成度门禁状态:lastTodo = 最近一次 Todo 快照(判断是否还有未完成项);
		// gateNudges = 连续被门禁挡回的次数(死循环保护,见 completionGate)。
		var lastTodo []PlanItem
		gateNudges := 0
		budgetWarned := false // 输出预算告急提示每轮只发一次(见 OutputBudgetLowMsg)

		// lastFile = 本轮最近操作的文件路径,给 Update 漏 path 时兜底回填(issue #81)。
		var lastFile string

		// gl 跟踪 /goal 的推进状态(已挡回次数 / 原地打转检测)。作用域是本次 StartStream
		// = 本轮用户消息:用户中途插话说明他要介入,计数归零是对的。
		var gl goalLoop
		// noProgressRounds = 连续「全部工具调用失败」的轮数;到 maxNoProgressRounds 判定卡死中止。
		// 任一轮有工具成功就归零。无绝对轮数上限(见 maxNoProgressRounds 注释),跑到模型自己停为止。
		noProgressRounds := 0

		// 循环内 auto-compact 状态:
		//   lastPromptTokens = 上一轮真实 prompt tokens(判是否该压缩);
		//   inLoopCompactOff = 压缩「成功但仍超阈值」的死循环保护,永久关本轮压缩(再压也切不动);
		//   compactCooldown  = 压缩「失败」后的冷却圈数(>0 时跳过压缩,每圈递减)。失败不再永久放弃
		//     整轮 —— 瞬时失败(超时/网络)冷却后可能成功,结构性失败(轮数不足)冷却期间 history
		//     继续长大也可能变得可压。冷却而非永久,既给重试机会又不会每圈刷压缩请求(issue #201:
		//     一次压缩超时把后面几十圈工具调用全程拖成不压缩、只能一路涨到 87%)。
		lastPromptTokens := 0
		inLoopCompactOff := false
		compactCooldown := 0

		for {
			// 检查 context 是否取消(ESC/退出),提前退出不卡后台
			if ctx.Err() != nil {
				return
			}
			if compactCooldown > 0 {
				compactCooldown-- // 压缩失败后的冷却:每圈递减,到 0 才允许再压
			}

			// 工具输出回收(reclaim,issue #201):比 LLM 摘要便宜的第一层,且不受 inLoopCompactOff 影响。
			// 按 token 预算(窗口比例)把"较旧的工具结果内容"换成引用标记 —— 不删消息、不动结构、配对不坏。
			// 度量按 token 而非 user 轮,因此能伸进最近 2 个 user 轮内部,回收"单个长任务轮里早几轮的大输出"
			// (按 user 轮切的摘要够不着的部分,正是 #201 卡 73%/400 的根)。触发用"实时估算"(含本轮刚
			// append 的工具结果),消除 lastPromptTokens 慢一拍导致的单轮越窗。与现有 clampToolOutput(96KB)/
			// clampTurnToolOutput(256KB)暂并存,验证稳后再摘旧卡口。
			if ctxWin := currentEntry.ContextWindow; ctxWin > 0 && len(convo) > 0 {
				curEst := 0
				for i := range convo {
					curEst += MsgTokens(convo[i]) // 实时估算(与 clampMaxTokens 同口径);可后续复用其结果省一遍
				}
				if max(lastPromptTokens, curEst) >= CompactTriggerTokens(ctxWin) {
					if n, freed := reclaimToolOutputs(convo, ctxWin); n > 0 {
						// 回收后 prompt 估算 = system+messages(curEst 已含,减去净回收量)+ tools schema。
						estAfter := curEst - freed + toolSpecsTokens
						ch <- ContextReclaimedMsg{Count: n, Tokens: freed, EstPromptTokens: estAfter}
						ch <- HistoryUpdateMsg{History: convo}
					}
				}
			}

			// 循环内 auto-compact:上一轮 prompt 接近上下文窗口就先压缩历史腾空间再继续(不熔断停)。
			// 对标 Claude Code:压缩 convo[1:] 成摘要、重建 [system(新摘要)]+尾部,新摘要经 CompactedMsg
			// 回传 TUI 存 session(否则被剥的 system 摘要会丢失),history 截断经 HistoryUpdateMsg 同步。
			if ctxWin := currentEntry.ContextWindow; !inLoopCompactOff && compactCooldown == 0 && ctxWin > 0 &&
				lastPromptTokens >= CompactTriggerTokens(ctxWin) &&
				len(convo) > 0 && convo[0].Role == "system" {
				hist := convo[1:]
				ch <- CompactingMsg{} // 先亮状态行:下面这行最长会卡 10 分钟,期间不吐任何 token
				sum, cutIdx, turns, cerr := RunCompression(convo[0].Content, MarshalToolSpecs(toolSpecs), hist, currentEntry, ctxWin)
				if cerr != nil {
					// 按失败类型分流:轮数不足是本轮结构性不可恢复(轮数恒定,重试注定再失败)→ 永久关,
					// 不刷屏;瞬时失败(超时/网络)→ 冷却 compactRetryCooldown 圈后重试(见状态变量注释)。
					retrying := !errors.Is(cerr, ErrCompactTooFewTurns)
					if retrying {
						compactCooldown = compactRetryCooldown
					} else {
						inLoopCompactOff = true
					}
					ch <- CompactFailedMsg{Reason: cerr.Error(), Retrying: retrying}
				} else {
					summary = sum
					kept := CutHistory(hist, cutIdx) // 保留段不以 user 开头时,补回用户任务原文
					convo = append([]ChatMessage{{Role: "system", Content: BuildSystemPrompt(workspace, skillCatalog, summary)}}, kept...)
					lastPromptTokens = 0 // 压完归零,等下一轮真实 usage 再判
					// 压缩后 prompt 的本地估算:一份两用 —— ① 防死循环判断(下面);② 随 CompactedMsg
					// 带给 TUI 刷新状态栏(见 CompactedMsg.EstPromptTokens 注释)。
					estAfter := EstimatePromptTokens(workspace, skillCatalog, summary, kept)
					// 防死循环:若压缩后历史仍超阈值(最近 5 轮本身就超窗口,RunCompression 切点缩不动),
					// 再压也无效 → 本轮关掉循环内压缩,退回撞窗口优雅报错,避免反复压缩刷请求。
					if estAfter >= CompactTriggerTokens(ctxWin) {
						inLoopCompactOff = true
					}
					// 摘要 + 截断历史 + 新量级一条送达,原子生效(见 CompactedMsg 注释)。
					ch <- CompactedMsg{Summary: summary, Turns: turns, History: convo, EstPromptTokens: estAfter}
				}
			}
			// 按本轮模型支不支持视觉,即时把带图消息渲染成 base64 或 路径+OCR(见 renderConvoImages)。
			// 只渲染发出去的副本,convo 规范形态(只存路径)不变。
			// 渲染后的副本才是真正发出的输入 —— max_tokens 夹取按它估算(渲染会追加 OCR 文本等,
			// 比规范 convo 大;按规范估会低估输入、夹不住,仍可能爆窗)。
			rendered := renderConvoImages(renderWorkingMode(convo, workingMode), currentEntry.Vision)
			// 输入把输出预算挤没了:再发也只能吐几个 token 就停,表现为"一执行就自己停下来、
			// 工具怎么调都失败"。这是压缩没能把上下文降下来的下游症状,而夹取本身是静默的 ——
			// 出声一次,把症状和真因接上,别让用户对着"莫名其妙停住"干瞪眼(issue #232)。
			if avail := clampMaxTokens(currentEntry.MaxTokens, currentEntry.ContextWindow, rendered); !budgetWarned &&
				currentEntry.MaxTokens > 0 && currentEntry.ContextWindow > 0 && avail < minUsefulOutputTokens {
				budgetWarned = true
				ch <- OutputBudgetLowMsg{Available: avail}
			}
			assistantContent, reasoning, toolCalls, finishReason, usage, err := streamOnceFn(
				ctx,
				currentEntry.APIKey, currentEntry.BaseURL, currentEntry.Model,
				rendered, clampMaxTokens(currentEntry.MaxTokens, currentEntry.ContextWindow, rendered), toolSpecs,
				currentEntry.ReasoningEffort, currentEntry.Thinking,
				ch,
			)
			// 自愈兜底:被端点以"不支持图片输入"拒掉(无论 base64 是探测误判发的、还是历史里混进来的)→
			// 把该模型降级为无视觉(本轮后续也生效),用"剥图"渲染重发一次,并通知 TUI 纠正缓存。
			// 不限定 currentEntry.Vision —— base64 可能从别处混入,撞到就无条件回退。用户看不到这个 404。
			if err != nil && isImageInputUnsupported(err) {
				currentEntry.Vision = false
				ch <- VisionUnsupportedMsg{Model: currentEntry.Model, BaseURL: currentEntry.BaseURL}
				rendered := renderConvoImages(renderWorkingMode(convo, workingMode), false)
				assistantContent, reasoning, toolCalls, finishReason, usage, err = streamOnceFn(
					ctx,
					currentEntry.APIKey, currentEntry.BaseURL, currentEntry.Model,
					rendered, clampMaxTokens(currentEntry.MaxTokens, currentEntry.ContextWindow, rendered), toolSpecs,
					currentEntry.ReasoningEffort, currentEntry.Thinking,
					ch,
				)
			}
			if err != nil {
				// context 取消是主动中断,不报 Error 给 UI。
				if errors.Is(err, context.Canceled) {
					return
				}
				ch <- StreamErrMsg{err}
				return
			}
			// 主 agent 的 token 用量发给 TUI 显示。
			if usage != nil {
				ch <- UsageMsg{Usage: *usage}
				lastPromptTokens = usage.PromptTokens // 供下一轮判断是否触发循环内 auto-compact
			}

			// 截断判定双信号(后端可能不给 finish_reason,尤其代理/自建池子):
			// finish_reason==length 或 生成 token 撞上 max_tokens 上限。
			// 提前算 —— 下面 tool_call 截断分支也要用它。
			truncated := finishReason == "length" ||
				(usage != nil && currentEntry.MaxTokens > 0 && usage.CompletionTokens >= currentEntry.MaxTokens)

			// --- 落历史前拦截两类"看似正常结束、实为异常"的响应(issue #169)---
			// 分类见 classifyStreamResult;两类都不落这条 assistant 进历史,催模型自愈,
			// 连续到 maxGateNudges 上限仍无法自愈则回一条可读错误,不再空转。
			switch classifyStreamResult(assistantContent, reasoning, toolCalls, truncated) {
			case outcomeTruncatedTool:
				// tool_call 被输出长度上限截断:最后一个 tool_call 的 arguments 是残缺 JSON,
				// 执行必然 "unexpected end of JSON input";模型只当普通 parse 错、重试同一个
				// 超大调用 → 再截断 → 死循环,对话卡死无法恢复(会话 A)。催其改用分块重试。
				if gateNudges < maxGateNudges {
					gateNudges++
					convo = append(convo, ChatMessage{Role: "user", Content: truncatedToolNudge})
					continue
				}
				ch <- StreamErrMsg{errTruncatedToolLoop}
				return
			case outcomeEmpty:
				// 空响应:供应商返回了空(限流 / 不稳定,免费 / 代理端点常见)。别静默当成
				// "完成"(否则用户只见"无响应 / 卡死",会话 B),催模型重新回复。
				if gateNudges < maxGateNudges {
					gateNudges++
					convo = append(convo, ChatMessage{Role: "user", Content: emptyResponseNudge})
					continue
				}
				ch <- StreamErrMsg{errEmptyResponseLoop}
				return
			}

			// 把本轮 assistant 回复写入历史(含 reasoning_content,thinking 模型下轮需要)。
			// 工具参数原样入历史,只修 JSON 不改语义 —— 详见 rewriteToolCallArgsForHistory。
			convo = append(convo, ChatMessage{
				Role:             "assistant",
				Content:          assistantContent,
				ReasoningContent: reasoning,
				ToolCalls:        rewriteToolCallArgsForHistory(toolCalls),
			})

			if len(toolCalls) == 0 {
				// === 一轮对话到此结束 ===
				// 完成度门禁:别把"这轮没工具调用"直接当成"任务完成"。
				// 纯文本被长度截断、或还有未完成 todo 时,注入一条提示再跑一轮,催它继续。
				if nudge := completionGate(truncated, lastTodo, &gateNudges); nudge != "" {
					convo = append(convo, ChatMessage{Role: "user", Content: nudge})
					continue
				}
				// /goal 门禁:有目标时派独立子 agent 逐条核对判据,没达成就打回继续。
				// **只在这里判**(不是每个工具轮都判):裁判是个完整的子 agent 循环,会读文件、
				// 跑验证命令;按工具轮判的话几十轮 × 一次全量测试能把任务拖垮。按对话轮判,
				// 一个任务通常只判 1~3 次。
				if goal := CurrentGoal(); goal != nil {
					ch <- GoalCheckMsg{Checking: true}
					verdict, jerr := judgeGoal(ctx, models, goal, workspace, skillCatalog, assistantContent, ch)
					if jerr != nil {
						// 裁判自己挂了(网络 / 模型故障)→ **放行**,不要把用户卡在这里。
						// 门禁的价值是拦"模型自称做完了",不是在基础设施抖动时锁死会话。
						ch <- GoalCheckMsg{Err: jerr}
					} else {
						decision, text := gl.advance(goal, verdict)
						ch <- GoalCheckMsg{Verdict: &verdict, Total: len(goal.Criteria), Continued: decision == goalContinue}
						switch decision {
						case goalPass:
							// 达成即自动清除目标(对齐 Claude Code),免得下一条消息还被它卡着。
							ClearGoal()
							ch <- GoalDoneMsg{Goal: goal}
						case goalContinue:
							convo = append(convo, ChatMessage{Role: "user", Content: text})
							continue
						case goalAbort:
							ClearGoal()
							convo = append(convo, ChatMessage{Role: "assistant", Content: text})
							ch <- HistoryUpdateMsg{History: convo}
							ch <- GoalAbortMsg{Reason: text}
							ch <- StreamDoneMsg{}
							return
						}
					}
				}
				ch <- HistoryUpdateMsg{History: convo}
				ch <- StreamDoneMsg{}
				return
			}
			gateNudges = 0 // 有工具调用 = 有进展,重置门禁计数

			// roundProgress = 本轮是否有任一工具调用成功;决定 noProgressRounds 是归零还是累加。
			roundProgress := false
			// turnToolBytes = 本轮已计入历史的工具结果合计字节;clampTurnToolOutput 据此做「本轮合计上限」,
			// 防止一轮并发多个 tool call、单条都 ≤96KB 但合计撑爆上下文(issue #135 遗留缺口)。每轮(此处)归零。
			turnToolBytes := 0

			// 执行每个工具调用,把结果加进 convo。
			// 这些工具被 deepx 拦截 (不走 Executor):
			//   - CreatePlan         → 解析后产 PlanCreatedMsg,触发 DAG 调度(派并发子 agent)
			//   - Todo               → 解析后产 PlanCreatedMsg 刷新可见清单,主 agent 自己执行,不派子 agent
			//   - UpdatePlanStatus   → 解析后产 TaskStatusMsg,UI 更新单项状态
			//   - SwitchModel        → 改本轮 currentEntry / role,通过 ModelSwitchMsg 通知 UI
			// 拦截后仍要给 LLM 一个 fake tool result,让 OpenAI 工具循环能正常推进。
			// pendingImageInjects:本轮被 redirect 的 OCR(视觉模型 + 真实外部图)对应的图片路径,
			// 在 tc 循环收尾处统一追加成带图 user 消息,让模型下一轮直接看图(见 case "OCR",issue #194)。
			var pendingImageInjects []string

			// commitToolResult 是"一个工具调用收尾"的唯一出口:串行路径和并行段 join 之后
			// 都走它 —— 更新无进展断路器、通知 UI、把结果按 clampTurnToolOutput 收口后入历史。
			// **只在主 goroutine 调用**(并行段是 join 完再逐个调),所以 roundProgress /
			// turnToolBytes / convo 这三个共享状态全程单线程,不需要任何锁。
			commitToolResult := func(tc ToolCall, result tools.ToolResult) {
				if result.Success {
					roundProgress = true
				}
				ch <- ToolCallResultMsg{
					ID:      tc.ID,
					Name:    tc.Function.Name,
					Output:  result.Output,
					Success: result.Success,
				}
				convo = append(convo, ChatMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					// 本轮合计上限:单条已被 clampToolOutput 限到 96KB,这里再按「本轮所有工具结果合计」收口,
					// 防止一轮并发多条把上下文顶爆(issue #135)。只截入历史的内容,UI(上方 ToolCallResultMsg)仍展示完整结果。
					Content: clampTurnToolOutput(tc.Function.Name, result.Output, &turnToolBytes),
				})
			}

			// 按段执行(issue #243):连续的只读安全调用并成一段并发跑,其余逐个串行。
			// 分段严格保序,结果按原 toolCalls 顺序入 convo —— 与全串行逐字节一致,不动前缀缓存。
			for _, grp := range planToolGroups(toolCalls, mode) {
				if len(grp) > 1 {
					batch := make([]ToolCall, len(grp))
					for i, idx := range grp {
						batch[i] = toolCalls[idx]
					}
					results := runToolsConcurrent(batch, mode, ch)
					// join 之后串行收尾:lastFile 按原调用顺序补记(并发时 executeTool 拿的是 nil),
					// 结果也按原顺序入历史。单调用段不走这里,照旧把 &lastFile 传进 executeTool,
					// 于是"Update 漏 path 用 lastFile 回填"(issue #81)那条**读**侧逻辑不受影响。
					for i, tc := range batch {
						noteLastFile(tc, &lastFile)
						commitToolResult(tc, results[i])
					}
					continue
				}
				tc := toolCalls[grp[0]]
				// review 模式:对 Write/Update/Bash 发起审核。
				// Workflow(run) 无论何种模式都强制确认:它会执行模型生成的脚本(进而派子 agent)。
				var reviewCh chan bool
				if (mode == AgentMode_Review && isReviewable(tc.Function.Name)) || isWorkflowRun(tc) {
					reviewCh = make(chan bool, 1)
				}
				ch <- ToolCallStartMsg{ID: tc.ID, Name: tc.Function.Name, Args: tc.Function.Arguments, ReviewCh: reviewCh}
				if reviewCh != nil {
					select {
					case approved := <-reviewCh:
						if !approved {
							ch <- ToolCallResultMsg{ID: tc.ID, Name: tc.Function.Name, Output: "操作已被用户拒绝 (review 模式)", Success: false}
							convo = append(convo, ChatMessage{
								Role:       "tool",
								ToolCallID: tc.ID,
								Name:       tc.Function.Name,
								Content:    "操作已被用户拒绝 (review 模式)",
							})
							continue
						}
					case <-ctx.Done():
						return
					}
				}

				var result tools.ToolResult
				switch tc.Function.Name {
				case "AskUser":
					// 弹 TUI 选择框,阻塞等用户选完(同 review 的 channel 骨架)。
					questions, perr := parseAskUserArgs(tc.Function.Arguments)
					if perr != nil {
						result = tools.ToolResult{Output: perr.Error(), Success: false}
					} else {
						respCh := make(chan string, 1)
						ch <- AskUserMsg{Questions: questions, ResponseCh: respCh}
						select {
						case answer := <-respCh:
							if answer == "" {
								result = tools.ToolResult{Output: "用户取消了选择(或希望改用文字回答)。请改用普通对话继续询问,不要重复弹窗。", Success: false}
							} else {
								result = tools.ToolResult{Output: answer, Success: true}
							}
						case <-ctx.Done():
							return
						}
					}
				case "Remember":
					// 持久化用户偏好到 AGENTS.md(global=~/.deepx,project=workspace),下次启动注入。
					scope, content, perr := parseRememberArgs(tc.Function.Arguments)
					if perr != nil {
						result = tools.ToolResult{Output: perr.Error(), Success: false}
					} else if path, serr := saveMemory(scope, content, workspace); serr != nil {
						result = tools.ToolResult{Output: "记忆保存失败:" + serr.Error(), Success: false}
					} else {
						level := "全局"
						if scope == "project" {
							level = "本项目"
						}
						result = tools.ToolResult{
							Output:  fmt.Sprintf("已记住(%s):%s\n(写入 %s;本会话内我已知晓,正式注入系统提示词在下次压缩 / 重启后)", level, content, path),
							Success: true,
						}
					}
				case "Workflow":
					// 创建/运行/列出 workflow。run 已在上方经 reviewCh 确认;run 期间的进度
					// 经 ch 以 TokenMsg 流式呈现,结果回给模型续写总结。
					result = handleWorkflowTool(ctx, tc, models, mode, workspace, skillCatalog, ch)
				case "CreatePlan":
					plans, perr := parseCreatePlanArgs(tc.Function.Arguments)
					if perr != nil {
						result = tools.ToolResult{Output: perr.Error(), Success: false}
					} else {
						// 1. 通知 UI 渲染 plan 树
						ch <- PlanCreatedMsg{Plans: plans, Kind: "createplan"}
						// 2. 拍平成 DAG 节点并同步执行
						nodes := flattenPlans(plans)
						exec := func(n *schedulerNode, preds map[string]string) (string, error) {
							res := runSubAgent(ctx, subAgentInput{
								Models:       models,
								Entry:        resolveModelEntry(n.Model, models),
								NodeID:       n.ID,
								NodeTitle:    n.Title,
								UserTask:     latestUserTask,
								Predecessors: preds,
								Workspace:    workspace,
								SkillCatalog: skillCatalog,
								Mode:         mode,
							})
							if res.Err != nil {
								return "", res.Err
							}
							return res.Summary, nil
						}
						final := runDAG(ctx, nodes, exec, ch)
						// 3. 拼汇总 ToolResult 给 pro,让它写最终给用户的总结
						var summary strings.Builder
						fmt.Fprintf(&summary, "已执行完毕,共 %d 个节点。\n", len(final))
						successCount := 0
						for _, n := range final {
							icon := "?"
							switch n.Status {
							case PlanStatusDone:
								icon = "✓"
								successCount++
							case PlanStatusFailed:
								icon = "✗"
							case PlanStatusBlocked:
								icon = "⏸"
							}
							fmt.Fprintf(&summary, "  %s [%s] %s — %s\n", icon, n.ID, n.Title, n.Summary)
						}
						fmt.Fprintf(&summary, "\n%d/%d 成功。请基于以上结果给用户写一段简洁的最终总结。", successCount, len(final))
						result = tools.ToolResult{
							Output:  summary.String(),
							Success: successCount > 0,
						}
					}
				case "Todo":
					// 主 agent 自驱动的可见待办清单:全量快照覆盖当前 planState,不派子 agent。
					// 复用 PlanCreatedMsg 让 UI 直接按各项 status 渲染 checkbox。
					items, perr := parseTodoArgs(tc.Function.Arguments)
					if perr != nil {
						result = tools.ToolResult{Output: perr.Error(), Success: false}
					} else {
						lastTodo = items // 记录最新快照,供完成度门禁判断是否还有未完成项
						ch <- PlanCreatedMsg{Plans: items, Kind: "todo"}
						done := 0
						for _, it := range items {
							if it.Status == PlanStatusDone {
								done++
							}
						}
						result = tools.ToolResult{
							Output:  fmt.Sprintf("待办已更新:%d/%d 完成。继续按清单执行,每开始/完成一步就重发整张 todos 更新状态。", done, len(items)),
							Success: true,
						}
					}
				case "UpdatePlanStatus":
					id, st, summary, perr := parseUpdatePlanStatusArgs(tc.Function.Arguments)
					if perr != nil {
						result = tools.ToolResult{Output: perr.Error(), Success: false}
					} else {
						ch <- TaskStatusMsg{ID: id, Status: st, Summary: summary}
						result = tools.ToolResult{
							Output:  fmt.Sprintf("已记录: %s = %s", id, st),
							Success: true,
						}
					}
				case "SwitchModel":
					// 单向升级到 pro。已经在 pro 是 no-op,flash → pro 实际换 currentEntry。
					// 切换立即生效:本轮工具循环下一次 streamOnce 用新 entry。
					reason := parseSwitchModelReason(tc.Function.Arguments)
					if forceRole == tools.RoleFlash {
						// 用户用 /model flash 锁定,模型无权越权升级。
						result = tools.ToolResult{
							Output:  "用户已锁定 flash 模型(/model flash),忽略本次升级,继续用 flash 完成任务。",
							Success: true,
						}
					} else if role == tools.RolePro {
						result = tools.ToolResult{
							Output:  "已经在 pro 模型,无需切换。继续完成任务即可。",
							Success: true,
						}
					} else if models.Pro.Model == "" {
						result = tools.ToolResult{
							Output:  "pro 模型未配置(model.yaml 里 pro.model 为空),无法升级。继续用 flash 处理。",
							Success: false,
						}
					} else {
						role = tools.RolePro
						currentEntry = models.Pro
						// 工具表不随角色变(各角色一致),无需重算 toolSpecs。
						ch <- ModelSwitchMsg{Role: role, ModelID: currentEntry.Model, Reason: reason}
						result = tools.ToolResult{
							Output:  fmt.Sprintf("已切到 pro 模型 (%s)。本轮剩余请求 + reasoning 用 pro 处理。", currentEntry.Model),
							Success: true,
						}
					}
				case "OCR":
					// 视觉模型本就能看图。它对"已经内联给它的那张图"还调 OCR(mimo 甚至会先 ls 缓存目录
					// 再 OCR),纯属冗余绕路 —— base64 都喂到嘴边了还去翻文件。软提醒(消息备注/工具描述)
					// 压不住这个模型,这里在执行层硬拦:不真跑 OCR,把它怼回去直接看图。不改工具表,缓存安全。
					// 只拦"对已内联图的 OCR";OCR 一个没内联的文件路径(视觉模型确实看不到的)照常放行。
					if currentEntry.Vision && ocrTargetsInlinedImage(tc.Function.Arguments, convo) {
						result = tools.ToolResult{
							Output:  "你是视觉模型,这张图已经以图片形式内联在当前对话里了,请直接查看图片作答 —— 不要调用 OCR,也不要用 ls/find 去文件系统查找图片文件。",
							Success: false,
						}
					} else if prev, done := priorOCRResult(tc.Function.Arguments, convo); done {
						// 同一图片路径已 OCR 过 → 别重复:路径赖在历史里,模型会反复 OCR、用户喊停也拦不住(issue #146)。
						// 回上次结果 + 硬性提示别再调,Success=false 让 maxNoProgressRounds 卡死断路器能介入。
						result = tools.ToolResult{
							Output:  "这张图之前已经 OCR 过了,结果是:\n" + prev + "\n\n请勿对同一张图重复 OCR。若仍需要图中信息,请直接询问用户图里写了什么,或让用户改用支持视觉的模型。",
							Success: false,
						}
					} else if img, ok := ocrImageFilePath(tc.Function.Arguments); currentEntry.Vision && ok {
						// 视觉模型对一张真实存在的外部图片调 OCR:本地 OCR 精度不如模型多模态(issue #194)。
						// 不跑本地 OCR,改为把该图内联进对话 —— 下方在 tc 循环收尾处追加一条带该图的 user 消息
						// (ImagePaths,交给 renderConvoImages 下一轮按能力渲染成 base64),让模型直接看图作答。
						// 追加(非改历史)不破前缀缓存;第二次对同一图 OCR 会被上面的 ocrTargetsInlinedImage 命中,不重复注入。
						result = tools.ToolResult{
							Output:  "当前模型支持视觉,已把该图片内联到对话,请直接查看图片作答,不要再调用 OCR。",
							Success: true,
						}
						pendingImageInjects = append(pendingImageInjects, img)
					} else {
						result = executeTool(tc, mode, &lastFile)
					}
				case "Explore":
					// 派只读探索子 agent:在独立上下文里搜索本地代码库或外部仓库/网页,只回结论。
					// 用 flash 跑(便宜,搜索不是推理);独立上下文不污染主会话。详见 agent/explore.go。
					task, thoroughness := parseExploreArgs(tc.Function.Arguments)
					if strings.TrimSpace(task) == "" {
						result = tools.ToolResult{Output: "Explore 需要 task 参数(要探索的问题 / 要带回的结论)。", Success: false}
					} else {
						summary, eerr := runExplore(ctx, exploreInput{
							Entry:        resolveModelEntry("flash", models),
							Task:         task,
							Thoroughness: thoroughness,
							Workspace:    workspace,
						})
						if eerr != nil {
							result = tools.ToolResult{Output: "探索失败:" + eerr.Error(), Success: false}
						} else {
							result = tools.ToolResult{Output: summary, Success: true}
						}
					}
				default:
					result = executeTool(tc, mode, &lastFile)
				}

				commitToolResult(tc, result)
			}
			// 视觉模型下被 redirect 的 OCR：把对应图片作为独立 user 消息追加进对话（带 ImagePaths，
			// renderConvoImages 下一轮按当轮模型能力渲染成 base64 / 路径+OCR，切模型也安全）。
			// 追加在所有 tool 结果之后，让模型下一轮直接看到内联的图（issue #194）。
			for _, p := range pendingImageInjects {
				convo = append(convo, ChatMessage{
					Role:       "user",
					Content:    "[Image #1]（上一步你请求 OCR 的图片，当前模型支持视觉，已内联在此，请直接识别，勿再调用 OCR。）",
					ImagePaths: []string{p},
				})
			}
			ch <- HistoryUpdateMsg{History: convo}

			// 无进展断路器:本轮工具全失败则累加,任一成功则归零;连续卡死到上限就暂停。
			if roundProgress {
				noProgressRounds = 0
			} else {
				noProgressRounds++
				if noProgressRounds >= maxNoProgressRounds {
					ch <- StreamErrMsg{fmt.Errorf("连续 %d 轮工具调用均未成功,疑似卡死或反复失败,已暂停。可输入「继续」让它接着尝试,或换个说法。", maxNoProgressRounds)}
					return
				}
			}
		}
	}()

	return ListenToStream(ch), ch
}

// streamOnce 发起一次 chat/completions 请求,返回 (content, reasoning_content, tool_calls, usage, error)。
//
// reasoningEffort / thinking 是跨供应商通用的推理参数,**空字符串严格不发送**(走各家 API 默认),
// 这是兼容 MiMo 等不支持这俩字段的模型的关键 —— 任何不主动启用的模型都不会被多余字段炸 400。
// maxGateNudges 是完成度门禁连续催继续的上限:催够这么多次模型仍不动工具,就放行结束,防死循环/空转。
const maxGateNudges = 3

// streamOutcome 是对一次 stream 结果的分类,决定主循环该如何处置(issue #169)。
type streamOutcome int

const (
	outcomeNormal        streamOutcome = iota // 正常:落历史 / 执行工具
	outcomeTruncatedTool                      // tool_call 被长度截断:丢弃、催分块重试
	outcomeEmpty                              // 空响应:催重试
)

// classifyStreamResult 分类一次 stream 结果。纯函数,便于单测。
//   - tool_call 被截断(truncated 且有 tool_calls):arguments 残缺,执行必失败并诱发死循环。
//   - 空响应(无 tool_calls 且 content / reasoning 全空):供应商返回了空。
//
// 两者都不能当成正常结束。其余情形(有内容 / 有完整工具调用 / 纯文本被截断)均按正常处理,
// 纯文本截断由下游 completionGate 负责催继续。
func classifyStreamResult(assistantContent, reasoning string, toolCalls []ToolCall, truncated bool) streamOutcome {
	if truncated && len(toolCalls) > 0 {
		return outcomeTruncatedTool
	}
	if len(toolCalls) == 0 && assistantContent == "" && reasoning == "" {
		return outcomeEmpty
	}
	return outcomeNormal
}

// truncatedToolNudge / emptyResponseNudge:回传给模型的催继续提示(issue #169)。
// 刻意不带 "Error:" / "错误:" 前缀,给模型可自纠的空间(见工具调用 harness 审计),
// 而不是把它当成一次硬失败。
const (
	truncatedToolNudge = "(你上一次的工具调用因输出长度上限被截断,参数 JSON 不完整、无法执行——" +
		"通常是单次写入的内容过大。请把它拆成更小的多次写入重试:先用 Write 写入前面一部分" +
		"(比如上次内容的一半或更少),再用 Update 逐段追加剩下的;不要再整段重复大写入。)"
	emptyResponseNudge = "(你上一条回复是空的,没有任何文字内容,也没有工具调用。" +
		"请重新回复:继续完成当前任务,该调用工具就调用工具,不要返回空响应。)"
)

// errTruncatedToolLoop / errEmptyResponseLoop:连续催到上限仍无法自愈时回给 UI 的可读错误,
// 避免"静默假装完成"或无限空转(issue #169)。
var (
	errTruncatedToolLoop = errors.New("模型连续多次因输出长度上限截断工具调用(通常是单次写入的文件过大)。" +
		"请让它把大文件分块写入,或用 /provider 换用输出上限更大的模型。")
	errEmptyResponseLoop = errors.New("模型连续多次返回空响应,可能是供应商限流或不稳定(免费 / 代理端点常见)。" +
		"请稍后重试,或用 /provider 换用更稳定的模型。")
)

// completionGate 在"这轮没有工具调用"时决定是否还要继续:
//   - 返回非空 = 应继续,内容是注入给模型的提示(催它接着干);
//   - 返回 "" = 真的结束。
//
// 触发继续:① 上轮被截断(truncated,话没说完);② 还有未完成的 todo。
// 死循环保护:连续催 maxGateNudges 次仍无进展就放行。纯对话/单步任务(没建 todo、未截断)照常一轮结束。
func completionGate(truncated bool, todo []PlanItem, nudges *int) string {
	if *nudges >= maxGateNudges {
		return ""
	}
	if truncated {
		*nudges++
		return "(你上一条回复似乎被长度上限截断,没有输出完。请接着把没做完的部分继续做完——该调用工具就调用,不要停在这里总结。)"
	}
	if pending := countPendingTodos(todo); pending > 0 {
		*nudges++
		return fmt.Sprintf("(待办还有 %d 项未完成,任务尚未结束。请继续执行下一步并调用相应工具,不要提前收尾;若确实卡住无法继续,再说明原因。)", pending)
	}
	return ""
}

// countPendingTodos 统计 todo 里仍待办的项(pending/running);done/failed/blocked 不计入。
func countPendingTodos(todo []PlanItem) int {
	n := 0
	for _, it := range todo {
		if it.Status == PlanStatusPending || it.Status == PlanStatusRunning {
			n++
		}
	}
	return n
}

// clampMaxTokens 把单次输出预算(max_tokens)夹进窗口:input + max_tokens 不得超过模型上限,
// 否则即便输入远没满,API 也会以 400 "maximum context length ... you requested ..." 拒掉
// (input 65% + 默认 384K max_tokens 就能在 1M 窗口下溢出)。
//
//	maxTokens=0(走模型默认)或 ctxWin<=0(窗口未知)→ 不夹。
//	否则 max_tokens = min(配置值, 窗口 − 估算输入 − 5% 边际)。
//
// 5% 边际吸收 token 估算误差(实测 ~2.5%)+ 配置窗口与模型真实上限的零头。
func clampMaxTokens(maxTokens, ctxWin int, convo []ChatMessage) int {
	if maxTokens <= 0 || ctxWin <= 0 {
		return maxTokens
	}
	inputEst := 0
	for i := range convo {
		inputEst += MsgTokens(convo[i])
	}
	avail := ctxWin - inputEst - ctxWin/20
	if avail < maxTokens {
		if avail < 1 {
			return 1 // 输入已逼近窗口:夹到最小让请求发得出去(真问题靠压缩解决,不在这)
		}
		return avail
	}
	return maxTokens
}

// minUsefulOutputTokens:低于这个输出预算,一轮回复基本做不成事 —— 连一个像样的工具调用
// (含参数 JSON)都吐不完整,表现为"一执行就自己停下来"。取 512 而非更小值:真到了这一步,
// 提示用户远比硬撑有意义(见 OutputBudgetLowMsg 的发出点)。
const minUsefulOutputTokens = 512

// CompactTriggerTokens 返回「上下文用量达到多少 token 就触发压缩 / 回收」的动态阈值。
//
// = 窗口 - headroom,headroom = clamp(窗口×30%, 30K, 180K),再夹「不超过窗口 60%」防极小窗口留过头。
// headroom 是留给「本轮输出 + 触发到实际压缩之间继续追加的工具结果 + clamp 的 5% 保险」的空间。
//   - 128K~256K 主流窗口:headroom≈30% → 触发≈70%,与旧固定值一致,不改变现有行为。
//   - ≥600K 大窗口:headroom 封顶 180K → 触发线升到 ~80%+,少丢上下文、少压几次。
//   - 极小窗口:headroom 撞下限/60% 上限 → 触发线降低,更早压(单轮暴涨占比大,本就该早压)。
func CompactTriggerTokens(ctxWin int) int {
	if ctxWin <= 0 {
		return 0
	}
	headroom := ctxWin * compactHeadroomPct / 100
	headroom = max(headroom, compactHeadroomFloor) // 下限:极小窗口也留够暴涨缓冲
	headroom = min(headroom, compactHeadroomCap)   // 上限:大窗口不必按比例留那么多
	headroom = min(headroom, ctxWin*60/100)        // 别把 headroom 撑到吃掉大半窗口
	return ctxWin - headroom
}

// isRetryableStatus 判断 HTTP 状态码是否值得重试:429 限流、5xx 服务端错误、408/409/425 等瞬时类。
// 400/401/403/404/422 是请求本身的问题(尤其 400 常是上下文超长),重试无意义 → 直接返回错误。
func isRetryableStatus(code int) bool {
	switch code {
	case 408, 409, 425, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// retryBackoff 计算第 attempt 次重试(从 0 起)的等待时长:
// 429 优先按 Retry-After 响应头(秒数,夹到 60s);否则指数退避 1→2→4…封顶 30s,叠 +0~20% 抖动防同步重试雪崩。
func retryBackoff(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
			return time.Duration(min(secs, 60)) * time.Second // 夹一下:防个别服务器给超大值
		}
	}
	d := min(time.Second<<uint(attempt), 30*time.Second) // 1,2,4,8,16,32… 封顶 30s
	return d + time.Duration(rand.Int63n(int64(d)/5+1))  // +0~20% 抖动
}

// sleepCtx 等待 d;期间 ctx 取消(ESC/退出)则提前返回 false,让重试循环立刻中止。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// --- 流式请求的超时兜底(issue #181)---
//
// 此前主流式路径上一个超时都没有:ctx 来自 context.WithCancel(无 deadline)、用的是
// http.DefaultClient(Timeout 为 0)、SSE 读取是裸 scanner.Scan() 阻塞。端点接了连接却不吐
// 数据时会无限等下去,UI 上就是 spinner 一直转、用户完全不知道卡在哪(OpenRouter 实测 20 分钟)。
// 注意 maxNoProgressRounds 兜不住这种情况:它数的是「轮次」,而流卡死时根本进不到下一轮。
//
// 刻意不做「总时长超时」:推理模型思考十几分钟是合法的,按总时长砍会误杀长任务。判据改用
// 「空闲」—— 连接活着时 SSE 上一定有东西在流(推理模型持续吐 reasoning_content;纯思考期
// 网关也会发 keep-alive 注释行)。连续这么久一个字节都收不到 = 连接已死。这个判据与「模型想
// 多久」无关,所以能写死、不必做成配置项(issue #181 原提议是加一组超时环境变量)。

// streamIdleTimeout:SSE 上连续这么久没收到任何一行(含 keep-alive 注释行)即判定卡死。
// 远宽于任何网关的 keep-alive 间隔,又远小于用户能忍的等待。
// 是 var 而非 const 仅为让测试能调小后跑真实的超时路径;运行时不改。
var streamIdleTimeout = 120 * time.Second

// streamHeaderTimeout:请求发出到响应头返回的上限。流式请求的响应头是立刻回的
// (模型在响应头之后才开始吐 token),所以可以给得比较紧,且这一层的失败发生在流开始前,
// 能直接复用下面的重试循环。
//
// 只用于流式:非流式请求(CallOnce / CallWithTools)的响应头要等整个生成完成才返回,
// 套上这个超时会把大摘要直接掐死 —— 那条路已由 compactionTimeout 兜住,别动。
const streamHeaderTimeout = 60 * time.Second

// errStreamIdle 是空闲看门狗触发时的哨兵错误(实际返回的是包了具体时长的 wrap,
// 用 errors.Is 判定)。必须能和 context.Canceled 区分开:后者是用户按 ESC、上层静默收尾,
// 前者要明确告诉用户卡在哪(issue #181 的核心诉求)。
var errStreamIdle = errors.New("流式响应空闲超时")

// streamHTTPClient 专供流式请求:在 DefaultTransport 基础上只加响应头超时,
// 连接池 / 代理 / TLS 等默认行为原样保留。不设 Client.Timeout —— 那是「整个请求(含读完 body)」
// 的上限,对流式等于给回复长度设死线,长回复会被拦腰砍断;「活着但不动」由空闲看门狗负责。
var streamHTTPClient = &http.Client{
	Transport: func() http.RoundTripper {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = streamHeaderTimeout
		return tr
	}(),
}

// streamCtxErr 把 ctx 取消翻译成对上层有意义的错误:空闲看门狗触发 → errStreamIdle
// (可读、会展示给用户);否则是用户 ESC / 退出 → context.Canceled(上层静默收尾)。
func streamCtxErr(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, errStreamIdle) {
		return cause
	}
	return ctx.Err()
}

// maxIdleRetries:空闲超时后的最大重试次数。刻意远小于 maxAPIRetries(10)——
// 每次要先空等满 streamIdleTimeout(120s)才能判定,复用 10 次就是 20 分钟起步,
// 正好复刻 issue #181 抱怨的那种「转到天荒地老」。2 次 = 最坏约 6 分钟,且全程
// 状态行有「重试 N/2 · 响应超时」可看,而不是一个什么都不说的 spinner。
const maxIdleRetries = 2

// streamOnce 在 streamAttempt 之上加一层「空闲超时重试」。
//
// 只在「空闲超时 且 这次尝试零输出」时重来:此刻没有任何 token 吐给 UI、assistant 也没进历史,
// 重试是干净的(与 maxAPIRetries 只重试「进流式之前」是同一条原则)。一旦已经吐过字,
// 重试会让内容重复出现在对话区,所以直接把错误连同已吐内容返回,由上层收尾。
//
// 每次尝试内部各自派生可取消 ctx(见 streamAttempt),所以被看门狗 cancel 掉的 ctx
// 不会污染下一次重试;父 ctx(用户 ESC)始终原样透传。
func streamOnce(
	ctx context.Context,
	apiKey, baseURL, modelID string,
	convo []ChatMessage,
	maxTokens int,
	toolSpecs []tools.OpenAIToolSpec,
	reasoningEffort string,
	thinking string,
	ch chan<- tea.Msg,
) (string, string, []ToolCall, string, *UsageInfo, error) {
	for attempt := 0; ; attempt++ {
		content, reasoning, toolCalls, finishReason, usage, err := streamAttempt(
			ctx, apiKey, baseURL, modelID, convo, maxTokens, toolSpecs, reasoningEffort, thinking, ch,
		)
		emitted := content != "" || reasoning != "" || len(toolCalls) > 0
		if !errors.Is(err, errStreamIdle) || emitted || attempt >= maxIdleRetries {
			return content, reasoning, toolCalls, finishReason, usage, err
		}
		// 零输出的空闲超时 → 干净重试。复用同一套退避 + 状态行提示。
		d := retryBackoff(attempt, "")
		ch <- RetryNoticeMsg{Attempt: attempt + 1, Max: maxIdleRetries, Delay: d, Reason: "响应超时"}
		if !sleepCtx(ctx, d) { // 退避期间用户 ESC
			return content, reasoning, toolCalls, finishReason, usage, ctx.Err()
		}
	}
}

func streamAttempt(
	ctx context.Context,
	apiKey, baseURL, modelID string,
	convo []ChatMessage,
	maxTokens int,
	toolSpecs []tools.OpenAIToolSpec,
	reasoningEffort string,
	thinking string,
	ch chan<- tea.Msg,
) (string, string, []ToolCall, string, *UsageInfo, error) {

	body, err := json.Marshal(chatRequest{
		Model:     modelID,
		MaxTokens: maxTokens,
		Stream:    true,
		StreamOptions: &streamOptions{
			IncludeUsage: true,
		},
		// 发送前消毒 + 修复:剔除孤儿 tool 消息 / 剥掉无响应的 tool_calls,避免 API 400(见 issue #94);
		// 修复历史里非法的 tool_calls arguments(vLLM 等严格后端会 json.loads 每条 arguments,
		// 坏一条整个请求 400,见 issue #201)—— 救活已把坏 arguments 存盘的旧会话。
		// 两者都是确定性纯函数、copy-on-write:正常对话是 no-op,不动前缀、不影响缓存。
		Messages: sanitizeToolPairs(repairToolCallArgs(convo)),
		Tools:    toolSpecs,
		// thinking 和 reasoning_effort 是两个独立顶层字段。各自 omitempty,
		// 用户设了就发、没设就不发,白名单内的值才透传(防 yaml 笔误)。
		Thinking:        buildThinkingOption(thinking),
		ReasoningEffort: validateReasoningEffort(reasoningEffort),
	})
	if err != nil {
		return "", "", nil, "", nil, err
	}
	// 包一层可取消 ctx:空闲看门狗要能掐断底层网络读,所以请求必须挂在它上面(见下方 scanner 循环)。
	// 用 WithCancelCause 而非 WithCancel —— 看门狗取消时带上 errStreamIdle,才能和用户 ESC 区分开。
	ctx, cancelStream := context.WithCancelCause(ctx)
	defer cancelStream(nil)

	// 进流式之前的失败(网络错 / 429 / 5xx)在这里重试:此刻一个 token 都还没吐给 UI、
	// assistant 消息也没进历史,重试是干净的。进流式后的中途断(scanner.Err)不在此列。
	// streamHeaderTimeout 触发的响应头超时也落在这里,会被当作「网络错误」自动重试。
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return "", "", nil, "", nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)

		var doErr error
		resp, doErr = streamHTTPClient.Do(req)
		if doErr == nil && resp.StatusCode == 200 {
			break // 成功,进入下面的流式读取
		}

		// 失败分类:决定能否重试。
		var (
			retryable  bool
			failErr    error  // 不可重试 / 重试耗尽时返回给上层
			reason     string // 展示给用户的简短原因
			retryAfter string // 仅非 200 分支可能有
		)
		if doErr != nil {
			if ctx.Err() != nil { // ESC/退出导致的取消,不当作可重试错误
				return "", "", nil, "", nil, streamCtxErr(ctx)
			}
			retryable, failErr, reason = true, doErr, "网络错误"
		} else {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			retryAfter = resp.Header.Get("Retry-After")
			failErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
			retryable = isRetryableStatus(resp.StatusCode)
			reason = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if !retryable || attempt >= maxAPIRetries {
			return "", "", nil, "", nil, failErr
		}
		d := retryBackoff(attempt, retryAfter)
		ch <- RetryNoticeMsg{Attempt: attempt + 1, Max: maxAPIRetries, Delay: d, Reason: reason}
		if !sleepCtx(ctx, d) { // 退避期间被 ESC/退出打断
			return "", "", nil, "", nil, streamCtxErr(ctx)
		}
	}
	defer resp.Body.Close()

	var (
		contentBuilder   strings.Builder
		reasoningBuilder strings.Builder
		inReasoning      bool
		toolBuf          = map[int]*ToolCall{}
		lastUsage        *UsageInfo // stream_options.include_usage 会在最后 chunk 返回 usage
		finishReason     string     // 最后一个非空 finish_reason("stop"/"length"/"tool_calls"…),供主循环判断截断
	)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	// 空闲看门狗:超时即 cancel,底层读被掐断 → scanner.Scan() 立刻返回 false。
	// 每读到一行就续命(见循环内 Reset)。
	idle := time.AfterFunc(streamIdleTimeout, func() {
		cancelStream(fmt.Errorf("%w:%s 内未收到任何数据,端点无响应", errStreamIdle, streamIdleTimeout))
	})
	defer idle.Stop()

	for scanner.Scan() {
		// 续命必须在 data: 过滤之前 —— keep-alive 注释行(如 OpenRouter 的
		// ": OPENROUTER PROCESSING")虽然没有负载,却正是「连接还活着」的证据。
		// 只在 data: 行上续命的话,模型纯思考期会被误判成卡死。
		idle.Reset(streamIdleTimeout)

		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}
		var chunk sseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		// stream_options.include_usage: 最后 chunk 有 usage、choices 为空
		if chunk.Usage != nil {
			chunk.Usage.normalize() // 统一各供应商的缓存命中口径(mimo 等走 prompt_tokens_details)
			lastUsage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if fr := chunk.Choices[0].FinishReason; fr != nil && *fr != "" {
			finishReason = *fr
		}
		delta := chunk.Choices[0].Delta

		if delta.ReasoningContent != "" {
			// reasoning 走单独消息类型,TUI 只用它驱动 spinner,不写入对话区
			inReasoning = true
			reasoningBuilder.WriteString(delta.ReasoningContent)
			ch <- ReasoningTokenMsg(delta.ReasoningContent)
		}
		if delta.Content != "" {
			inReasoning = false
			contentBuilder.WriteString(delta.Content)
			ch <- TokenMsg(delta.Content)
		}
		_ = inReasoning // 仅用于 reasoning/content 切换语义,保留变量便于将来加 boundary 处理
		for _, tc := range delta.ToolCalls {
			cur, ok := toolBuf[tc.Index]
			if !ok {
				cur = &ToolCall{Index: tc.Index, Type: "function"}
				toolBuf[tc.Index] = cur
			}
			if tc.ID != "" {
				cur.ID = tc.ID
			}
			if tc.Type != "" {
				cur.Type = tc.Type
			}
			if tc.Function.Name != "" {
				cur.Function.Name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	idle.Stop()
	// 看门狗已触发 → 无论 scanner 报的是 "context canceled" 还是干净 EOF,都按空闲超时收尾。
	// 必须抢在下面的 scanner.Err() 之前:看门狗的取消在那里表现为 context.Canceled,
	// 而上层(StartStream)对 context.Canceled 是静默 return 的,会把这次卡死悄悄吞掉。
	if cause := context.Cause(ctx); errors.Is(cause, errStreamIdle) {
		return contentBuilder.String(), reasoningBuilder.String(), nil, finishReason, lastUsage, cause
	}
	if err := scanner.Err(); err != nil {
		return contentBuilder.String(), reasoningBuilder.String(), nil, finishReason, lastUsage, err
	}

	// 按 index 升序拼装最终 tool_calls。
	// 注意:toolBuf 的 key 不保证从 0 开始、也不保证连续——DeepSeek 官方 index 从 0 起,
	// 但部分第三方/自建 base_url 池子从 1 起(见 issue #59)。若按 0..len-1 遍历会漏掉
	// 非零起始或跳号的 key,导致工具调用被整个丢弃、会话被误判为结束而提前中断。
	idxs := make([]int, 0, len(toolBuf))
	for idx := range toolBuf {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	toolCalls := make([]ToolCall, 0, len(idxs))
	for _, idx := range idxs {
		tc := *toolBuf[idx]
		if tc.ID == "" {
			// 供应商流式整段未给 id(部分第三方/自建 base_url 池子)→ 合成稳定 id。
			// assistant 的 tool_call 与随后的 tool 结果都用它,保证 API 侧能配对(见 issue #94)。
			tc.ID = fmt.Sprintf("call_%d", idx)
		}
		toolCalls = append(toolCalls, tc)
	}
	return contentBuilder.String(), reasoningBuilder.String(), toolCalls, finishReason, lastUsage, nil
}

// ListenToStream 把单条事件转给 bubbletea。
func ListenToStream(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

// === 工具白名单 / 执行 ===

// buildToolSpecs 组装本轮工具列表。当前所有模式 / 角色拿到的工具表一致(模式与角色限制都靠
// system prompt + executeTool 兜底,不在这里裁剪),这样前缀缓存稳定。
//
// 唯一会让工具表分叉的是**供应商私有能力**(tools.VisibleTools 过滤的 Available):比如
// TTS 只在 DeepSeek 端点下存在。那只在换供应商时变,而换供应商本来就换掉了整个缓存前缀。
func buildToolSpecs(mode AgentMode) []tools.OpenAIToolSpec {
	var out []tools.OpenAIToolSpec
	for _, t := range tools.VisibleTools() {
		if !allowedInMode(t, mode) {
			continue
		}
		out = append(out, t.ToOpenAISpec())
	}
	// 动态注入的 MCP 工具:对所有角色可见(子 agent 也能用)。放在内置工具之后,
	// 保持内置工具的前缀稳定(MCP 工具变动不影响内置部分的 KV cache)。
	for _, t := range tools.MCPTools() {
		out = append(out, t.ToOpenAISpec())
	}
	return out
}

func allowedInMode(_ tools.Tool, _ AgentMode) bool {
	// tools 数组不再按模式裁剪:所有模式下暴露全部工具,保持 prefix cache 稳定。
	// 模式限制通过 system prompt + 切换时注入的模式通知消息传达,LLM 自行遵守。
	// executeTool 里仍保留硬拦截作为兜底。
	return true
}

// isReviewable 判断工具在 review 模式下是否需要人工审核。
func isReviewable(name string) bool {
	return name == "Write" || name == "Update" || name == "Bash"
}

// blockedInPlan 判断工具在 plan 模式下是否被禁止执行(只读规划,禁一切写/副作用操作)。
// plan 模式不裁剪工具表(保持 prefix cache 稳定),全靠 system prompt 让 LLM 自觉;
// 这里是执行层的硬兜底:模型不听话直接调 Write/Update/Bash 时(issue #108),拦下来。
func blockedInPlan(name string) bool {
	return name == "Write" || name == "Update" || name == "Bash"
}

// fileToolNames 是用于维护 lastFile(模型当前正在编辑的文件)的工具,给 Update 漏 path 时兜底。
// 只取真正"在读写编辑目标文件"的:Read（打开待编辑文件)/ Write / Update。刻意排除:
//   - Grep:path 常是目录或"查别的文件",会把 lastFile 污染成非编辑目标
//   - OCR:path 是图片,而图片永远不会是 Update 的目标
//   - List/Tree:path 是目录
var fileToolNames = map[string]bool{"Read": true, "Write": true, "Update": true}

// noteLastFilePath 是"记录 lastFile"这条规则的唯一实现:只有 fileToolNames 里的工具、
// 且 path 非空才记。executeTool(串行路径)和 noteLastFile(并行段 join 后补记)都走它,
// 免得两边各写一份、哪天规则改了只改一处。
func noteLastFilePath(name, path string, lastFile *string) {
	if lastFile == nil {
		return
	}
	if p := strings.TrimSpace(path); p != "" && fileToolNames[name] {
		*lastFile = p
	}
}

// noteLastFile 给并行段补记 lastFile。并行执行时 executeTool 拿到的是 nil lastFile
// (并发写同一个指针既是 data race,"最后一个"在并发下也没有确定答案),所以改为在 join
// 之后、由调用方按**原调用顺序**逐个补记 —— 结果与串行执行完全一致。
//
// 只对 fileToolNames 里的工具解析参数;并行 allowlist 里符合的只有 Read,其余调用是 no-op。
func noteLastFile(tc ToolCall, lastFile *string) {
	if lastFile == nil || !fileToolNames[tc.Function.Name] {
		return
	}
	args, err := tools.ParseArgs(tc.Function.Arguments)
	if err != nil {
		return
	}
	p, _ := args["path"].(string)
	noteLastFilePath(tc.Function.Name, p, lastFile)
}

// executeTool 执行单个工具调用。lastFile(可空)跟踪"最近操作的文件路径":
// 部分模型把 Update 的 path 排在参数最后、偶尔整段漏掉(issue #81),导致第一次 Update 因
// "path 参数为空"失败、再重试才成。此时用 lastFile 兜底回填 path —— 只对 Update 生效
// (它带 old_string,补错文件会因匹配不到而安全失败;Write 是创建/覆盖,绝不猜路径)。
func executeTool(tc ToolCall, mode AgentMode, lastFile *string) tools.ToolResult {
	t := tools.Find(tc.Function.Name)
	if t == nil {
		return tools.ToolResult{
			Output:  fmt.Sprintf("未注册的工具: %s", tc.Function.Name),
			Success: false,
		}
	}
	if !allowedInMode(*t, mode) {
		return tools.ToolResult{
			Output:  fmt.Sprintf("工具 %s 在当前模式 (%s) 不可用", t.Name, mode),
			Success: false,
		}
	}
	// plan 模式硬拦:只读规划,禁止写/副作用操作(issue #108)。
	if mode == AgentMode_Plan && blockedInPlan(t.Name) {
		return tools.ToolResult{
			Output:  fmt.Sprintf("当前是 plan 模式,禁止 %s(只读规划,不修改文件 / 不执行命令)。请先用 /auto 切换到 auto 模式再执行该操作。", t.Name),
			Success: false,
		}
	}
	args, err := tools.ParseArgs(tc.Function.Arguments)
	if err != nil {
		return tools.ToolResult{
			Output:  fmt.Sprintf("参数解析失败: %v / raw=%s", err, tc.Function.Arguments),
			Success: false,
		}
	}
	// 最近文件兜底(issue #81):Update 的 path 为空时,用 lastFile 回填;否则记录本次的 path。
	if lastFile != nil {
		p, _ := args["path"].(string)
		if strings.TrimSpace(p) == "" && t.Name == "Update" && *lastFile != "" {
			args["path"] = *lastFile
		} else {
			noteLastFilePath(t.Name, p, lastFile)
		}
	}
	// 纵深防御:Executor 为 nil 的工具(SwitchModel / CreatePlan 等)预期在主/子 agent
	// 工具循环里被拦截,不应该走到这里。一旦走到,直接调 nil 会段错误整个进程崩。
	// 退而返回失败给 LLM,让它自纠或交给上层重试,而不是 panic。
	if t.Executor == nil {
		return tools.ToolResult{
			Output:  fmt.Sprintf("工具 %s 不能直接执行(应在 agent 循环内被拦截);请用别的工具完成此步骤", t.Name),
			Success: false,
		}
	}
	// 唯一收口:所有真正执行的工具(Read/Bash/Grep/WebFetch/MCP 等,主 agent / 子 agent / Explore 都走这里)
	// 的返回值在进会话历史前统一限幅,防止单条超大结果撑爆上下文(issue #135)。
	res := runExecutorGuarded(t, args)
	res.Output = clampToolOutput(t.Name, res.Output)
	return res
}

// fsToolTimeout 列出"纯本地、无自带超时"的工具:它们理应秒级返回,一旦底层
// stat/read 卡在病态挂载点(典型是 WSL /mnt/c 的 9p 在杀软扫描/文件被 Windows
// 进程占用时 stall),或目标是非普通文件(FIFO/设备,os.ReadFile 永等写端),
// 会无限阻塞、拖死整个工具循环(实测 Read 卡 50 分钟)。给它们套看门狗超时兜底。
//
// 刻意排除(各有自己的时长管控,套小超时反而会误杀合法长跑):
//   - Bash:自带 timeout 参数(可设几百秒)
//   - Fetch / Search:网络请求自带超时
//   - Workflow / Explore:派子 agent,合法长跑数分钟
//   - MCP 工具(mcp__ 前缀):各自服务端管控
var fsToolTimeout = map[string]time.Duration{
	"Read":      60 * time.Second,
	"Write":     60 * time.Second,
	"Update":    60 * time.Second,
	"Glob":      60 * time.Second,
	"Grep":      60 * time.Second,
	"List":      60 * time.Second,
	"Tree":      60 * time.Second,
	"CodeGraph": 120 * time.Second,
	"OCR":       120 * time.Second,
}

// runExecutorGuarded 执行 executor;对本地文件类工具套看门狗超时,防止病态挂载点
// 把整个工具循环无限卡死。超时后给 LLM 返回失败让它自纠,而不是干等。
//
// executor 签名固定为 map[string]any→ToolResult、拿不到 context,无法真正取消那个
// 已陷在内核 read() 里的 goroutine;但 done 为带缓冲 channel,系统调用一旦最终返回
// goroutine 就能写入并退出,不会泄漏(只有真正永不返回的病态 fd 会留一个孤儿 goroutine,
// 这是无 context 取消能力下可接受的代价——关键是工具循环已经解开了)。
func runExecutorGuarded(t *tools.Tool, args map[string]any) tools.ToolResult {
	d, guarded := fsToolTimeout[t.Name]
	if !guarded {
		return t.Executor(args)
	}
	done := make(chan tools.ToolResult, 1)
	go func() { done <- t.Executor(args) }()
	select {
	case res := <-done:
		return res
	case <-time.After(d):
		return tools.ToolResult{
			Output: fmt.Sprintf("工具 %s 执行超时(%s)。目标可能位于卡死的挂载点"+
				"(如 WSL /mnt/c 的 9p),或是非普通文件(管道/设备)。请换个路径或确认挂载可用。", t.Name, d),
			Success: false,
		}
	}
}

// rewriteToolCallArgsForHistory 生成"存入历史用"的 toolCalls 副本:只做 arguments 的
// JSON 修复(空→{}、截断补全、垃圾兜底包裹,见 args_repair.go)—— 历史里的坏 arguments 会让
// vLLM 等严格后端对后续所有请求 400,会话不可恢复(issue #201)。执行仍用原始 toolCalls,
// 二者互不影响(ToolCall/ToolCallFunc 皆值类型)。
//
// **不改写任何工具的参数语义**。这里曾经把 Write 的大 content 折叠成 "[已写入 …]" 的引用描述,
// 现已移除:任何"系统改写后出现在历史里的参数形态"都会被模型当成该工具的标准写法学走 ——
// 缺 content 的伪调用、把折叠标记当 content 写回、反复 Read 验证刚写的文件,根子都在这里。
// 防上下文膨胀改由两处承担,各自在正确的位置:
//   - 源头:tools.SetWriteContentLimit 在工具层按窗口自适应地拒绝超大写入
//     (推导见 WriteContentLimitBytes;拒绝是普通 tool error,模型会正确处理);
//   - 兜底:压缩。MsgTokens 已计入 ToolCalls.Arguments,大 content 会被正确计量、按时触发压缩。
//
// 同样的取舍也适用于 Update:其 old_string/new_string 承载"把什么改成了什么"的 diff 语义,
// 这信息不在文件里、Read 也补不回来,更不能裁剪。
func rewriteToolCallArgsForHistory(tcs []ToolCall) []ToolCall {
	out := make([]ToolCall, len(tcs))
	for i, tc := range tcs {
		out[i] = tc
		out[i].Function.Arguments = repairArgsJSON(out[i].Function.Arguments)
	}
	return out
}

// --- 工具输出回收(reclaim,issue #201)---
//
// 问题:deepx 的历史压缩按 user 轮切,保护最近 keepRecentTurns 个 user 轮。但"跑测试 / 长任务"
// 常是一个 user 消息 + 几十轮工具调用,bloat 全在这一个被保护的 user 轮内部 —— 按 user 轮切的摘要
// 够不着,于是卡在高位"无需压缩"甚至 400(见 issue #201;RunCompression 的 keepStart≤0 分支)。
//
// reclaim 独立于 user 轮摘要,按 token 预算回收"较旧的工具结果内容":保住最近 reclaimKeepPct 预算
// + 最近 reclaimMinTailToolMsgs 条工具结果,更旧的把 Content 换成引用标记(壳留、配对不坏、可重取)。
// 因为度量按 token 而非 user 轮,它能伸进被保护的 2 轮内部,回收轮内早几轮的大输出。无 LLM,也不受
// inLoopCompactOff 影响 —— 摘要超时/拒绝时它照样能减负。

const (
	// reclaimKeepPct:保住"最近工具输出"的 token 预算,取上下文窗口的这个百分比。超出的更旧工具输出被回收。
	reclaimKeepPct = 20
	// reclaimMinTailToolMsgs:无论预算多小,至少保护最近这么多条工具结果不动(模型正在用)。
	reclaimMinTailToolMsgs = 4
	// reclaimMinMsgTokens:单条工具输出小于这个 token 数就不回收 —— 占位标记本身也占地方,
	// 回收小输出既省不了多少、又可能比原文还长,还白丢信息。只对真正占地方的大输出下手。
	reclaimMinMsgTokens = 200
	// reclaimMinTotalPct:整趟回收总量不足窗口这个百分比,就整趟不动。
	// 每次 reclaim 都会击穿"最早被回收处往后"的前缀缓存,收益太小不值当 —— 攒够一坨再一次剪。
	// 用百分比而非固定阈值:固定值在小窗口过于苛刻、大窗口又偏松。
	reclaimMinTotalPct = 5
	// reclaimMarkerPrefix:被回收工具结果的 Content 前缀,兼作幂等判据(再次 reclaim 时跳过、不重复计数)。
	reclaimMarkerPrefix = "[已回收] "
)

// ReclaimToolOutputs 是 reclaimToolOutputs 的导出包装,供 tui 在手动 /compact 压不动(轮数不足)时
// 兜底调用:就地回收 history 里较旧的工具输出,返回(条数, 净回收 token)。history 会被就地修改。
// 手动 /compact 走轮末/空闲态,不经 agent 流式循环,拿不到内部的 reclaim,故需这个入口(issue #201)。
func ReclaimToolOutputs(history []ChatMessage, ctxWin int) (count, freed int) {
	return reclaimToolOutputs(history, ctxWin)
}

// reclaimToolOutputs 就地把"较旧的工具结果内容"换成引用标记以回收上下文,
// 返回(被回收条数, 净回收 token = 原文-占位);未发生改动返回 (0, 0)。计数供 UI 提示 ——
// 不出声的话用户看不出上下文被动过,只当"没压成功"(issue #201)。
// 只改 Role=="tool" 消息的 Content;user/assistant 消息、工具调用骨架、ToolCallID 配对一律不动
// (故 sanitizeToolPairs 安全、发给 API 的配对完整)。
// 保护:最近 reclaimMinTailToolMsgs 条工具结果 + 最近 reclaimKeepPct 预算内的工具输出,留全。幂等。
// 聚合下限:整趟能回收的总量不足 reclaimMinTotalPct 窗口就整趟不动 —— 避免为一点点收益击穿前缀缓存。
func reclaimToolOutputs(convo []ChatMessage, ctxWin int) (count, freed int) {
	if ctxWin <= 0 {
		ctxWin = 65536
	}
	keepBudget := ctxWin * reclaimKeepPct / 100

	// 预建 tool_call_id → path,避免每条被回收消息各做一次 O(n) 反查配对 assistant。
	callPath := map[string]string{}
	for _, m := range convo {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			var args map[string]any
			if json.Unmarshal([]byte(tc.Function.Arguments), &args) == nil {
				if p, ok := args["path"].(string); ok {
					callPath[tc.ID] = p
				}
			}
		}
	}

	// 第一趟:选出"会被回收"的工具结果下标,并累加回收总量(不改动 convo)。
	var victims []int
	reclaimable := 0
	toolSeen := 0   // 已遍历到的(未回收)工具结果条数,用于"最近 N 条"保护
	keptTokens := 0 // 已保留的工具输出 token 累计,用于预算保护
	for i := len(convo) - 1; i >= 0; i-- {
		if convo[i].Role != "tool" {
			continue
		}
		if strings.HasPrefix(convo[i].Content, reclaimMarkerPrefix) {
			continue // 已回收:不计 tail、不计预算、不重复处理(幂等)
		}
		toolSeen++
		tokens := MsgTokens(convo[i])
		if toolSeen <= reclaimMinTailToolMsgs || keptTokens < keepBudget {
			keptTokens += tokens // 保护区:留全,并计入预算
			continue
		}
		if tokens < reclaimMinMsgTokens {
			continue // 太小:占位≈原文,回收无意义,留着
		}
		victims = append(victims, i)
		reclaimable += tokens
	}

	// 聚合下限:总回收量不够就整趟不动,不为小收益击穿缓存。
	if reclaimable < ctxWin*reclaimMinTotalPct/100 {
		return 0, 0
	}

	// 第二趟:落地回收。净回收量 = 原文 - 占位标记(标记本身也占几十 token),按净值报给 UI。
	freed = reclaimable
	for _, i := range victims {
		convo[i].Content = toolOutputReference(convo[i].Name, callPath[convo[i].ToolCallID])
		freed -= MsgTokens(convo[i])
	}
	if freed < 0 {
		freed = 0
	}
	return len(victims), freed
}

// toolOutputReference 生成被回收工具结果的引用标记:带工具名与 path(有则),
// 让模型知道"这里原是什么调用的输出、需要时重新调用取回"。
func toolOutputReference(name, path string) string {
	label := name
	if label == "" {
		label = "工具"
	}
	if path != "" {
		label += " " + path
	}
	return reclaimMarkerPrefix + label + " 的旧输出已省略以回收上下文,需要时请重新调用获取。"
}
