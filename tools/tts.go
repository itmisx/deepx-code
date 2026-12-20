package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// === TTS:文字转语音(DeepSeek 专属)===
//
// DeepSeek 的 /v1/tools/tts 是**供应商私有接口**,不属于 OpenAI 兼容协议 —— mimo / kimi /
// qwen / 任意 custom 端点都没有它。所以这个工具不是无条件注册的:只有当前配置里确实存在一个
// DeepSeek 端点(host 含 deepseek + 有 api_key)时,它才出现在工具表里(见 Tool.Available
// 与 VisibleTools)。换成别家供应商时工具直接从模型的上下文里消失 —— 比"留着然后每次调用
// 都返回『不支持』"好:后者白烧 token、还会让模型反复重试。
//
// 凭据由上层注入(tui 启动 / 换模型 / 换供应商时调 SetTTS),理由同 SetWriteContentLimit:
// tools 包不认识 config / agent(反向依赖会成环),只被动接收算好的值。

// ttsConfig 是一份可用的 DeepSeek TTS 连接参数。nil 表示当前不可用。
type ttsConfig struct {
	Endpoint string // 完整端点 URL,如 https://api.deepseek.com/v1/tools/tts
	APIKey   string
}

var ttsConf atomic.Pointer[ttsConfig]

// SetTTS 注入 TTS 端点与 key。任一为空 → 置为不可用(工具从工具表消失)。
// 由 tui 在启动 / 换模型 / 换供应商时调用,与 SetWriteContentLimit 同一批。
func SetTTS(endpoint, apiKey string) {
	endpoint, apiKey = strings.TrimSpace(endpoint), strings.TrimSpace(apiKey)
	if endpoint == "" || apiKey == "" {
		ttsConf.Store(nil)
		return
	}
	ttsConf.Store(&ttsConfig{Endpoint: endpoint, APIKey: apiKey})
}

// TTSAvailable 报告 TTS 工具当前是否该暴露给模型。
func TTSAvailable() bool { return ttsConf.Load() != nil }

const (
	// ttsMaxBillableChars 是 DeepSeek 单次请求的计费字符上限(超了接口直接 400)。
	// 本地先拦一道:400 的报错文案对模型没有指导性,不如明确告诉它"拆段再调"。
	ttsMaxBillableChars = 10000

	// ttsTimeout 覆盖整次合成。长文本是流式边合成边返回的,10000 字符的语音可能要一两分钟,
	// 给够;真卡住了由 ctx 超时兜底。
	ttsTimeout = 3 * time.Minute

	// ttsMaxBytes 是落盘音频的硬上限。24kHz/16bit 单声道 ≈ 48KB/s,64MB ≈ 22 分钟,
	// 远超 10000 字符能念出的长度 —— 纯粹是"端点行为异常时别把磁盘写满"的保险。
	ttsMaxBytes = 64 << 20
)

// ttsVoiceIDs 是支持的音色,也是工具 schema 里 enum 的**唯一**来源(见 Tools 中的 TTS 条目)。
//
// 用切片而不是 map 的 key:这个列表直接序列化进工具 schema,而工具 schema 是缓存前缀的一部分 ——
// map 遍历每次启动都可能换个顺序,前缀就会逐字节不同,每次启动白丢一次缓存。
var ttsVoiceIDs = []string{"stella", "tide"}

// ttsVoiceDesc 只用于拼给人看的文案(工具输出 / 报错),不进 schema。
var ttsVoiceDesc = map[string]string{
	"stella": "女声",
	"tide":   "男声",
}

// TextToSpeech 把文本合成为 wav 并落盘,可选立即播放。
//
// 返回给模型的是**文件路径**而不是音频本身 —— 模型消费不了二进制,而路径让它能在后续轮次里
// 引用(移动/改名/告诉用户在哪)。
func TextToSpeech(args map[string]any) ToolResult {
	conf := ttsConf.Load()
	if conf == nil {
		// 理论上到不了这里(工具表里就没有它),但模型可能在换供应商前的历史里见过这个工具名
		// 并照着重发一次 —— 纵深防护,说清原因,别让它以为是瞬时故障而重试。
		return ToolResult{
			Output:  "TTS 不可用:语音合成是 DeepSeek 端点的私有接口,当前配置的供应商没有。请勿重试。",
			Success: false,
		}
	}

	text, _ := args["text"].(string)
	text = strings.TrimSpace(text)
	if text == "" {
		return ToolResult{Output: "错误: text 参数为空", Success: false}
	}
	if n := ttsBillableChars(text); n > ttsMaxBillableChars {
		return ToolResult{
			Output: fmt.Sprintf("文本过长: 计费字符 %d,上限 %d(中文每字算 2,ASCII 每字符算 1)。"+
				"请按自然段拆成多次调用。", n, ttsMaxBillableChars),
			Success: false,
		}
	}

	voice := strings.ToLower(strOr(args["voice_id"], ttsVoiceIDs[0]))
	if _, ok := ttsVoiceDesc[voice]; !ok {
		return ToolResult{
			Output:  fmt.Sprintf("未知音色 %q,可选: stella(女声)/ tide(男声)", voice),
			Success: false,
		}
	}

	out, err := ttsOutputPath(strOr(args["path"], ""))
	if err != nil {
		return ToolResult{Output: err.Error(), Success: false}
	}

	written, err := ttsSynthesize(conf, text, voice, out)
	if err != nil {
		return ToolResult{Output: err.Error(), Success: false}
	}

	msg := fmt.Sprintf("已合成语音: %s\n音色 %s(%s) · 计费字符 %d · 文件 %s",
		out, voice, ttsVoiceDesc[voice], ttsBillableChars(text), humanBytes(written))
	// 播放失败不算工具失败:音频已经落盘了,这是本次调用的主产出。只是如实告诉模型
	// 没播出来 —— 否则它会跟用户说"已经念给你听了",而用户什么都没听到。
	if boolOr(args["play"], true) {
		if err := ttsPlay(out); err != nil {
			msg += "\n播放失败(文件已保存,可让用户自行打开): " + err.Error()
		} else {
			msg += "\n已开始播放"
		}
	}
	return ToolResult{Output: msg, Success: true}
}

// ttsSynthesize 发请求并把音频落盘,返回写入字节数。
//
// 先写 .part 再 rename:合成是流式的,中途断网会留下半截 wav —— 那种文件能打开、
// 能播放,只是突然截断,排查起来比"文件压根不存在"难得多。
func ttsSynthesize(conf *ttsConfig, text, voice, out string) (int64, error) {
	body, err := json.Marshal(map[string]any{
		"text":     text,
		"voice_id": voice,
		"format":   "wav",
		// filter_markdown 本就是接口默认值,这里显式写上:模型要念的往往是它自己刚写的
		// 带格式正文,星号和井号被逐字念出来是最常见的翻车方式。
		"filter_markdown": true,
	})
	if err != nil {
		return 0, fmt.Errorf("构造请求失败: %w", err)
	}

	req, err := http.NewRequest("POST", conf.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+conf.APIKey)

	resp, err := (&http.Client{Timeout: ttsTimeout}).Do(req)
	if err != nil {
		return 0, fmt.Errorf("语音合成请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return 0, fmt.Errorf("语音合成失败: http %d %s", resp.StatusCode, ttsHTTPHint(resp.StatusCode, detail))
	}

	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return 0, fmt.Errorf("创建输出目录失败: %w", err)
	}
	tmp := out + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, fmt.Errorf("创建输出文件失败: %w", err)
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, ttsMaxBytes))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		os.Remove(tmp)
		if copyErr != nil {
			return 0, fmt.Errorf("写入音频失败: %w", copyErr)
		}
		return 0, fmt.Errorf("写入音频失败: %w", closeErr)
	}
	if n == 0 {
		os.Remove(tmp)
		return 0, fmt.Errorf("语音合成失败: 端点返回了 200 但音频为空")
	}
	if err := os.Rename(tmp, out); err != nil {
		os.Remove(tmp)
		return 0, fmt.Errorf("保存音频失败: %w", err)
	}
	return n, nil
}

// ttsHTTPHint 把 DeepSeek 的 TTS 错误码翻成"模型下一步该干什么"。
// 光给状态码的话,模型对 429 和 400 会做出同一种反应(原样重试),而这两者一个该退避、一个该改文本。
func ttsHTTPHint(code int, detail []byte) string {
	hint := ""
	switch code {
	case http.StatusBadRequest:
		hint = "(文本里没有可朗读的内容,或触发了内容过滤 —— 改文本,别原样重试)"
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = "(API key 无效或无此接口权限 —— 请用户检查 /config)"
	case http.StatusTooManyRequests:
		hint = "(请求过于频繁 —— 稍后再试,别连续重试)"
	case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		hint = "(服务繁忙或合成超时 —— 可稍后重试,或把文本拆短)"
	}
	if d := strings.TrimSpace(string(detail)); d != "" {
		hint += " " + d
	}
	return hint
}

// ttsOutputPath 决定音频落在哪。给了 path 就用它(必须是 .wav、且不覆盖已有文件),
// 没给就落到 ~/.deepx/tts/ 下按时间命名 —— 与 OCR 的粘贴缓存同属"工具自己的产物目录",
// 不往用户 workspace 里撒文件。
func ttsOutputPath(path string) (string, error) {
	if p := strings.TrimSpace(path); p != "" {
		if !strings.EqualFold(filepath.Ext(p), ".wav") {
			return "", fmt.Errorf("path 必须以 .wav 结尾(合成输出固定为 wav),当前: %s", p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("路径错误: %v", err)
		}
		// 不覆盖:这个工具的 path 不像 Write 那样会经过 review 模式的人工确认,
		// 默默盖掉用户已有的文件是不可接受的。
		if _, err := os.Stat(abs); err == nil {
			return "", fmt.Errorf("文件已存在,不覆盖: %s(换个文件名,或省略 path 让其自动命名)", abs)
		}
		return abs, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法获取用户目录: %v", err)
	}
	dir := filepath.Join(home, ".deepx", "tts")
	base := time.Now().Format("20060102-150405")
	// 同一秒内连调两次(模型拆段朗读)会撞名,加序号兜底。
	for i := 0; ; i++ {
		name := base + ".wav"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.wav", base, i)
		}
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return p, nil
		}
		if i > 100 {
			return p, nil // 不该发生;与其死循环不如让它覆盖自己刚才的产物
		}
	}
}

// === 播放 ===

// ttsPlayer 持有当前正在播放的进程。新的播放先掐掉旧的:模型拆段朗读时会连着调几次,
// 让几段语音同时响是纯粹的噪音。
var ttsPlayer struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

// ttsPlay 后台播放 wav。刻意**不等播完**:一段 10 分钟的语音会把整个 agent 循环堵住,
// 而模型需要的只是"播放已经开始"这个事实。
func ttsPlay(path string) error {
	name, args := ttsPlayerCmd(path)
	if name == "" {
		return fmt.Errorf("当前平台没有可用的播放器")
	}
	bin, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("找不到播放器 %s(装一个,或用 play=false 只存文件)", name)
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return err
	}

	ttsPlayer.mu.Lock()
	prev := ttsPlayer.cmd
	ttsPlayer.cmd = cmd
	ttsPlayer.mu.Unlock()
	if prev != nil && prev.Process != nil {
		_ = prev.Process.Kill()
	}

	// 必须回收:不 Wait 的话进程留成僵尸,一次会话里念几十段就攒一堆。
	go func() {
		_ = cmd.Wait()
		ttsPlayer.mu.Lock()
		if ttsPlayer.cmd == cmd {
			ttsPlayer.cmd = nil
		}
		ttsPlayer.mu.Unlock()
	}()
	return nil
}

// ttsPlayerCmd 返回本平台播放 wav 的命令。只挑**系统自带**的:
// macOS 的 afplay、Windows 的 powershell 都是预装的;Linux 没有统一答案,
// 按 PulseAudio → ALSA → ffmpeg 的顺序找第一个装了的。
func ttsPlayerCmd(path string) (string, []string) {
	switch runtime.GOOS {
	case "darwin":
		return "afplay", []string{path}
	case "windows":
		return "powershell", []string{"-NoProfile", "-Command",
			fmt.Sprintf("(New-Object Media.SoundPlayer '%s').PlaySync()", strings.ReplaceAll(path, "'", "''"))}
	default:
		for _, c := range []struct {
			name string
			args []string
		}{
			{"paplay", []string{path}},
			{"aplay", []string{"-q", path}},
			{"ffplay", []string{"-nodisp", "-autoexit", "-loglevel", "quiet", path}},
		} {
			if _, err := exec.LookPath(c.name); err == nil {
				return c.name, c.args
			}
		}
		return "paplay", []string{path} // 都没有 → 返回首选,让 LookPath 去报那条可操作的错
	}
}

// === 小工具 ===

// ttsBillableChars 按 DeepSeek 的计费口径数字符:中文等非 ASCII 字符算 2,
// ASCII(字母/数字/空格/标点)算 1。用于本地预检上限,也用于给用户看花了多少。
func ttsBillableChars(s string) int {
	n := 0
	for _, r := range s {
		if r > unicode.MaxASCII {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func strOr(v any, def string) string {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return def
	}
	return strings.TrimSpace(s)
}

// boolOr 取布尔参数,缺省 / 认不出时取 def。刻意容忍字符串形式的 "false" —— 模型把布尔写成
// 字符串是常见现象(args_repair 就是为这类事存在的),而 play 的默认值是 true:把 "false"
// 当成"没给"会直接违背用户「只要文件、别出声」的意图,是会被当场听见的那种错。
func boolOr(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes":
			return true
		case "false", "0", "no":
			return false
		}
	}
	return def
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
