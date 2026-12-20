package tools

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withTTS 把 TTS 指向一个测试端点,并在用例结束后恢复"不可用"。
// 全局状态,所以不能 t.Parallel。
func withTTS(t *testing.T, endpoint string) {
	t.Helper()
	SetTTS(endpoint, "sk-test")
	t.Cleanup(func() { SetTTS("", "") })
}

// fakeWav 是一段能当"合成结果"用的假音频(内容不重要,只校验字节原样落盘)。
var fakeWav = []byte("RIFF....WAVEfmt fake-audio-bytes")

// TestVisibleTools_TTSGatedByProvider 钉死本次改动的核心:没配 DeepSeek 时 TTS 根本不出现在
// 发给模型的工具表里;配了才出现。工具表是前缀缓存的一部分,这条断言同时锁住"签名要跟着变"。
func TestVisibleTools_TTSGatedByProvider(t *testing.T) {
	has := func() bool {
		for _, tl := range VisibleTools() {
			if tl.Name == "TTS" {
				return true
			}
		}
		return false
	}

	SetTTS("", "")
	if has() {
		t.Fatal("没有 DeepSeek 端点时 TTS 不该出现在工具表里")
	}
	withTTS(t, "https://api.deepseek.com/v1/tools/tts")
	if !has() {
		t.Fatal("配了 DeepSeek 端点后 TTS 应出现在工具表里")
	}

	// 其余工具不受影响:Available 为 nil 的一律照常可见。
	if len(VisibleTools()) != len(Tools) {
		t.Fatalf("TTS 可用时可见工具数应等于全部工具数,得到 %d / %d", len(VisibleTools()), len(Tools))
	}
}

// TestFind_IgnoresAvailability:Find 刻意不过滤 Available —— 模型照着旧历史重发一个
// 已下线的工具时,要能走到它的 Executor 拿一条解释原因的失败,而不是"工具不存在"。
func TestFind_IgnoresAvailability(t *testing.T) {
	SetTTS("", "")
	tl := Find("TTS")
	if tl == nil {
		t.Fatal("Find 应能找到 TTS,哪怕它当前不可见")
	}
	res := tl.Executor(map[string]any{"text": "你好"})
	if res.Success {
		t.Fatal("TTS 不可用时执行必须失败")
	}
	if !strings.Contains(res.Output, "DeepSeek") {
		t.Fatalf("失败原因应指明是 DeepSeek 私有接口,得到: %s", res.Output)
	}
}

// TestTextToSpeech_WritesWav:正常路径 —— 请求体正确、响应字节原样落盘、返回路径给模型。
func TestTextToSpeech_WritesWav(t *testing.T) {
	var gotBody map[string]any
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.WriteHeader(200)
		w.Write(fakeWav)
	}))
	defer srv.Close()
	withTTS(t, srv.URL)

	out := filepath.Join(t.TempDir(), "hello.wav")
	res := TextToSpeech(map[string]any{"text": "你好世界", "voice_id": "tide", "path": out, "play": false})
	if !res.Success {
		t.Fatalf("应成功,得到: %s", res.Output)
	}

	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization 头 = %q", gotAuth)
	}
	if gotBody["text"] != "你好世界" || gotBody["voice_id"] != "tide" {
		t.Errorf("请求体 = %v", gotBody)
	}
	// filter_markdown 必须显式发:模型要念的常是它自己写的 Markdown 正文,
	// 星号井号被逐字念出来是最常见的翻车方式。
	if gotBody["filter_markdown"] != true {
		t.Errorf("filter_markdown 应为 true,请求体 = %v", gotBody)
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("音频未落盘: %v", err)
	}
	if string(got) != string(fakeWav) {
		t.Errorf("落盘内容与响应不一致")
	}
	if !strings.Contains(res.Output, out) {
		t.Errorf("返回里应含文件路径,得到: %s", res.Output)
	}
	// play=false 时不该提播放,否则模型会跟用户说"已经念了"。
	if strings.Contains(res.Output, "播放") {
		t.Errorf("play=false 时不该提播放,得到: %s", res.Output)
	}
}

// TestTextToSpeech_NoPartialFileOnFailure:合成是流式的,失败路径绝不能留下半截 wav ——
// 半截 wav 能打开能播,只是突然截断,比"文件不存在"难排查得多。
func TestTextToSpeech_NoPartialFileOnFailure(t *testing.T) {
	t.Run("端点 200 但空响应", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200) // 一个字节都不给
		}))
		defer srv.Close()
		withTTS(t, srv.URL)

		out := filepath.Join(t.TempDir(), "empty.wav")
		res := TextToSpeech(map[string]any{"text": "你好", "path": out, "play": false})
		if res.Success {
			t.Fatal("空音频必须算失败")
		}
		assertNoFiles(t, filepath.Dir(out))
	})

	t.Run("非 200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"no readable text"}`))
		}))
		defer srv.Close()
		withTTS(t, srv.URL)

		out := filepath.Join(t.TempDir(), "bad.wav")
		res := TextToSpeech(map[string]any{"text": "***", "path": out, "play": false})
		if res.Success {
			t.Fatal("http 400 必须算失败")
		}
		// 400 和 429 要给出不同的下一步,否则模型对两者都原样重试。
		if !strings.Contains(res.Output, "别原样重试") {
			t.Errorf("400 的提示应劝阻原样重试,得到: %s", res.Output)
		}
		assertNoFiles(t, filepath.Dir(out))
	})
}

// TestTextToSpeech_RejectsBadArgs:本地预检 —— 这些都不该白跑一次收费请求。
func TestTextToSpeech_RejectsBadArgs(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.Write(fakeWav)
	}))
	defer srv.Close()
	withTTS(t, srv.URL)

	dir := t.TempDir()
	existing := filepath.Join(dir, "taken.wav")
	if err := os.WriteFile(existing, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"空文本", map[string]any{"text": "   ", "play": false}, "text 参数为空"},
		{"超长文本", map[string]any{"text": strings.Repeat("字", 5001), "play": false}, "文本过长"},
		{"未知音色", map[string]any{"text": "你好", "voice_id": "bob", "play": false}, "未知音色"},
		{"非 wav 路径", map[string]any{"text": "你好", "path": filepath.Join(dir, "a.mp3"), "play": false}, "必须以 .wav 结尾"},
		{"覆盖已有文件", map[string]any{"text": "你好", "path": existing, "play": false}, "文件已存在"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := TextToSpeech(c.args)
			if res.Success {
				t.Fatalf("应失败,得到: %s", res.Output)
			}
			if !strings.Contains(res.Output, c.want) {
				t.Fatalf("错误文案应含 %q,得到: %s", c.want, res.Output)
			}
		})
	}
	if hit {
		t.Error("参数预检不该发出任何收费请求")
	}
	// 覆盖检查要真的没动那个文件。
	if b, _ := os.ReadFile(existing); string(b) != "old" {
		t.Error("已有文件被改写了")
	}
}

// TestTTSBillableChars 按 DeepSeek 计费口径:中文每字 2,ASCII 每字符 1。
// 本地上限预检靠它,算错就会在接近上限时白吃一个 400。
func TestTTSBillableChars(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"abc", 3},
		{"a b", 3},
		{"你好", 4},
		{"你好 ok", 7}, // 2+2 + 1 + 2
		{"café", 5},  // é 非 ASCII,算 2
	}
	for _, c := range cases {
		if got := ttsBillableChars(c.in); got != c.want {
			t.Errorf("ttsBillableChars(%q) = %d,期望 %d", c.in, got, c.want)
		}
	}
	// 上限刚好 10000 必须放行(边界不能错一格)。
	if n := ttsBillableChars(strings.Repeat("字", 5000)); n != ttsMaxBillableChars {
		t.Fatalf("5000 个汉字应是 %d 计费字符,得到 %d", ttsMaxBillableChars, n)
	}
}

// TestTTSOutputPath_AutoNamesAreUnique:模型拆段朗读会在同一秒里连调几次,
// 自动命名撞名就会让后一段盖掉前一段。
func TestTTSOutputPath_AutoNamesAreUnique(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // windows

	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		p, err := ttsOutputPath("")
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("自动命名重复: %s", p)
		}
		seen[p] = true
		// 模拟上一次调用已经落了盘,下一次必须避开它。
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, fakeWav, 0o644); err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(p) != ".wav" {
			t.Fatalf("自动命名必须是 .wav,得到 %s", p)
		}
	}
}

// TestBoolOr_TolerantOfStringFalse:模型常把布尔写成字符串。play 默认 true,
// 把 "false" 当成"没给"会直接违背用户「只要文件、别出声」的意图 —— 这是会被当场听见的错。
func TestBoolOr_TolerantOfStringFalse(t *testing.T) {
	cases := []struct {
		in   any
		def  bool
		want bool
	}{
		{nil, true, true},
		{false, true, false},
		{true, false, true},
		{"false", true, false},
		{"FALSE", true, false},
		{"0", true, false},
		{"no", true, false},
		{"true", false, true},
		{"yes", false, true},
		{"随便", true, true}, // 认不出 → 取默认
		{42, true, true},
	}
	for _, c := range cases {
		if got := boolOr(c.in, c.def); got != c.want {
			t.Errorf("boolOr(%#v, %v) = %v,期望 %v", c.in, c.def, got, c.want)
		}
	}
}

func assertNoFiles(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("失败路径不该留下任何文件,实际有: %v", names)
	}
}
