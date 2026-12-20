package agent

import "testing"

// TestTTSFor_OnlyDeepSeek 钉死工具暴露的判据:有 DeepSeek 端点 + key 才给出凭据,
// 别家供应商一律空串(= TTS 工具不进工具表)。
func TestTTSFor_OnlyDeepSeek(t *testing.T) {
	ds := ModelEntry{BaseURL: "https://api.deepseek.com", Model: "deepseek-flash", APIKey: "sk-x"}
	kimi := ModelEntry{BaseURL: "https://api.moonshot.cn/v1", Model: "kimi-k3", APIKey: "sk-y"}

	cases := []struct {
		name     string
		models   ModelConfig
		wantEP   string
		wantKey  string
		wantNone bool
	}{
		{name: "flash 是 deepseek", models: ModelConfig{Flash: ds, Pro: ds},
			wantEP: "https://api.deepseek.com/v1/tools/tts", wantKey: "sk-x"},
		{name: "只有 pro 是 deepseek", models: ModelConfig{Flash: kimi, Pro: ds},
			wantEP: "https://api.deepseek.com/v1/tools/tts", wantKey: "sk-x"},
		{name: "都不是 deepseek", models: ModelConfig{Flash: kimi, Pro: kimi}, wantNone: true},
		{name: "是 deepseek 但没 key", models: ModelConfig{
			Flash: ModelEntry{BaseURL: "https://api.deepseek.com", Model: "deepseek-flash"},
		}, wantNone: true},
		{name: "空配置", models: ModelConfig{}, wantNone: true},
		// 第三方中转:host 里不含 deepseek 就当没有 —— 模型名叫 deepseek 不代表那个池子
		// 转发了 /v1/tools/tts,猜错的代价是模型拿到一个必然 404 的工具。
		{name: "中转池子跑 deepseek 模型", models: ModelConfig{
			Flash: ModelEntry{BaseURL: "https://api.relay.example.com/v1", Model: "deepseek-v3", APIKey: "sk-z"},
		}, wantNone: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ep, key := TTSFor(c.models)
			if c.wantNone {
				if ep != "" || key != "" {
					t.Fatalf("期望不可用,得到 ep=%q key=%q", ep, key)
				}
				return
			}
			if ep != c.wantEP || key != c.wantKey {
				t.Fatalf("得到 (%q, %q),期望 (%q, %q)", ep, key, c.wantEP, c.wantKey)
			}
		})
	}
}

// TestTTSEndpoint_NormalizesV1:TTS 只有 /v1/tools/tts 一条路径,base_url 带不带 /v1
// 都必须落到同一个 URL —— 拼成 /v1/v1/tools/tts 就是 404,而用户手写 yaml 时很容易带上 /v1。
func TestTTSEndpoint_NormalizesV1(t *testing.T) {
	const want = "https://api.deepseek.com/v1/tools/tts"
	for _, in := range []string{
		"https://api.deepseek.com",
		"https://api.deepseek.com/",
		"https://api.deepseek.com/v1",
		"https://api.deepseek.com/v1/",
		"  https://api.deepseek.com/v1  ",
	} {
		if got := ttsEndpoint(in); got != want {
			t.Errorf("ttsEndpoint(%q) = %q,期望 %q", in, got, want)
		}
	}
}
