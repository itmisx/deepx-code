package tui

import (
	"testing"

	"deepx/tools"
)

// TestPrefixSignature_TracksTTSAvailability 钉死一条容易漏的不变量:前缀签名必须跟着
// **实际发给模型的工具表**走。TTS 只在 DeepSeek 端点下进工具表,所以换供应商导致它上下线时,
// 签名必须变 —— 否则重启检测会以为前缀没变、缓存还有效,而实际工具表已经少/多了一个工具。
//
// 这条测试真正锁的是"prefixSignature 和 agent.buildToolSpecs 走同一个 tools.VisibleTools":
// 谁哪天图省事改回直接遍历 tools.Tools,这里立刻红。
func TestPrefixSignature_TracksTTSAvailability(t *testing.T) {
	m := &model{workspace: t.TempDir()}

	tools.SetTTS("", "")
	t.Cleanup(func() { tools.SetTTS("", "") })
	without := m.prefixSignature()

	tools.SetTTS("https://api.deepseek.com/v1/tools/tts", "sk-test")
	with := m.prefixSignature()

	if without == with {
		t.Fatal("TTS 上下线会改变实际工具表,前缀签名必须跟着变")
	}

	// 幂等:同一状态下重算必须一致,否则每次启动都会误判成"前缀变了"。
	tools.SetTTS("", "")
	if again := m.prefixSignature(); again != without {
		t.Fatalf("同一状态下签名应稳定: %s != %s", again, without)
	}
}
