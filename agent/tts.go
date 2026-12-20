package agent

import "strings"

// === TTS 凭据推导 ===
//
// 语音合成走 DeepSeek 私有的 /v1/tools/tts,别家 OpenAI 兼容端点没有这个路径。这里负责
// 从整套模型配置里判断"当前能不能用",并把算好的端点 + key 交给 tools 层(见 tools.SetTTS)。
// 判定与注入分家的理由同 WriteContentLimitFor:tools 包不认识 config,只被动接收结论。

// TTSFor 从模型配置里挑出一个可用于 TTS 的 DeepSeek 连接,返回 (端点, key)。
// 没有 DeepSeek 端点时返回两个空串 —— 调用方据此让 TTS 工具从工具表里消失。
//
// 为什么扫 flash 和 pro 两个 role 而不是"当前活跃的那个":工具表是**每轮开头建一次**的,
// 而 SwitchModel 会在轮中途把角色从 flash 升到 pro。按活跃角色取,工具表就会在轮中途
// 需要重建 —— 那正是 llm.go 一直拒绝做的事(工具表分叉 = 前缀缓存失效)。
// 实际影响也极小:预设流程里 flash / pro 共用同一个供应商和 key,混搭是手改 yaml 的高级玩法。
func TTSFor(models ModelConfig) (endpoint, apiKey string) {
	for _, e := range []ModelEntry{models.Flash, models.Pro} {
		if strings.TrimSpace(e.APIKey) == "" || !strings.Contains(apiHostOf(e.BaseURL), "deepseek") {
			continue
		}
		return ttsEndpoint(e.BaseURL), strings.TrimSpace(e.APIKey)
	}
	return "", ""
}

// ttsEndpoint 把 base_url 规整成 TTS 端点。
//
// DeepSeek 预设的 base_url 不带 /v1(chat 端点是 base + "/chat/completions",DeepSeek 两种
// 路径都收),但用户手写 model.yaml 时很可能顺手写成 https://api.deepseek.com/v1 —— TTS 只有
// /v1/tools/tts 一条路径,拼错就是 404。两种写法都先剥掉尾部 /v1,再补全。
func ttsEndpoint(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u = strings.TrimSuffix(u, "/v1")
	return u + "/v1/tools/tts"
}
