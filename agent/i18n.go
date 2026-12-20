package agent

import "sync/atomic"

// === agent 侧的用户可见文案 ===
//
// 只覆盖**给人看**的字符串:熔断理由、校验报错、判定证据。
// 给模型看的(system prompt、completionGate / goal 的 nudge、子 agent 任务描述)**不在此列** ——
// 那些是提示词工程的一部分,翻译会改变模型行为,是另一回事,不该混在界面语言开关里。
//
// 为什么不复用 tui 的 T():tui 导入 agent,反过来会成环。这里只需要一个极小的实现。
//
// 用 gT(zh, en) 而不是 key 查表:agent 侧这类字符串只有十几条,写在用处旁边一眼能看出
// "这条翻了没",也没有"key 拼错 → 把 key 原文打到用户屏幕上"那个失败模式。

var agentLangEN atomic.Bool

// SetLang 同步界面语言。由 tui.SetLang 调用 —— 两边必须一致,否则会出现
// 「界面是英文、熔断理由是中文」这种半截翻译。
func SetLang(lang string) { agentLangEN.Store(lang == "en") }

// gT 按当前语言二选一。
func gT(zh, en string) string {
	if agentLangEN.Load() {
		return en
	}
	return zh
}
