package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestMarshalAssistantEmptyContentEmitsEmptyString 防止回归:
// 模型只输出 reasoning_content 时,assistant 消息序列化必须含 content 字段(哪怕空字符串),
// 否则 DeepSeek API 会 400 "Invalid assistant message: content or tool_calls must be set"。
func TestMarshalAssistantEmptyContentEmitsEmptyString(t *testing.T) {
	m := ChatMessage{
		Role:             "assistant",
		Content:          "",
		ReasoningContent: "internal thoughts...",
		ToolCalls:        nil,
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal err: %v", err)
	}
	s := string(b)
	if !strings.Contains(s, `"content":""`) {
		t.Errorf("expected content field present (empty string), got: %s", s)
	}
}

// TestMarshalAssistantWithToolCallsOmitsContentOK:
// 有 tool_calls 时不需要 content,空 content 仍可省略(omitempty 生效)。
func TestMarshalAssistantWithToolCallsOmitsContentOK(t *testing.T) {
	m := ChatMessage{
		Role:    "assistant",
		Content: "",
		ToolCalls: []ToolCall{
			{ID: "call_1", Type: "function", Function: ToolCallFunc{Name: "Read"}},
		},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal err: %v", err)
	}
	s := string(b)
	if strings.Contains(s, `"content"`) {
		t.Errorf("assistant with tool_calls and empty content shouldn't emit content, got: %s", s)
	}
	if !strings.Contains(s, `"tool_calls"`) {
		t.Errorf("expected tool_calls present, got: %s", s)
	}
}

// TestMarshalToolMessageStillOmits:
// tool 角色 + 空 content 仍按 omitempty 省略 —— 空的工具结果是正常的,
// 这条形状线上验证过,不动。
//
// 这个测试原先断言的是 **system** 也省略("非 assistant 角色一律 omitempty")。
// 那只是当初加 assistant 兜底时写的"别误伤其它角色"守卫,并非某个服务端的要求;
// 而它恰恰锁死了一个真 bug:空的 user / system 消息发出去没有 content 字段,
// 服务端直接 `Param Incorrect: "content" is not set`,整轮对话失败。
// 现在 user / system 一律带 content(见 ChatMessage.MarshalJSON 与
// TestMarshal_UserSystemAlwaysHaveContent),这里改测 tool。
func TestMarshalToolMessageStillOmits(t *testing.T) {
	m := ChatMessage{Role: "tool", Content: "", ToolCallID: "call_1"}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal err: %v", err)
	}
	if strings.Contains(string(b), `"content"`) {
		t.Errorf("tool with empty content should still be omitted, got: %s", string(b))
	}
}

// === index 不得出站(issue #243)===
//
// 流式分片按 index 归并,于是 Index 会随 toolCalls 一路进历史;而 OpenAI 的
// assistant.tool_calls 规范里没有这个字段,发出去会被严格校验的后端判多余字段 400,
// 且该消息每轮重发 → 会话永久 400 不可自愈。下面三条锁住出站形态。

// TestMarshalToolCallsDropIndex:一条 assistant 携带多个 tool_calls 时,
// 第二个及之后的 Index>0,序列化后不得出现 index。
func TestMarshalToolCallsDropIndex(t *testing.T) {
	m := ChatMessage{
		Role: "assistant",
		ToolCalls: []ToolCall{
			{ID: "call_a", Type: "function", Index: 0, Function: ToolCallFunc{Name: "Read", Arguments: `{"path":"a.go"}`}},
			{ID: "call_b", Type: "function", Index: 1, Function: ToolCallFunc{Name: "Read", Arguments: `{"path":"b.go"}`}},
			{ID: "call_c", Type: "function", Index: 2, Function: ToolCallFunc{Name: "Grep", Arguments: `{"pattern":"x"}`}},
		},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal err: %v", err)
	}
	s := string(b)
	if strings.Contains(s, `"index"`) {
		t.Errorf("出站 tool_calls 不得含 index, got: %s", s)
	}
	// 剥 index 不能顺手剥掉别的:id/type/function 必须原样在。
	// arguments 是 JSON 编码的字符串,断言按转义后的形态比。
	for _, want := range []string{`"call_a"`, `"call_b"`, `"call_c"`, `"function"`, `"Grep"`, `{\"path\":\"b.go\"}`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in: %s", want, s)
		}
	}
}

// TestMarshalSingleToolCallIndexFromOne:index 从 1 起的供应商(issue #59 的第三方/自建
// base_url 池子)下,**单个** tool_call 的 Index 也是 1 —— omitempty 救不了,同样要剥。
func TestMarshalSingleToolCallIndexFromOne(t *testing.T) {
	m := ChatMessage{
		Role:      "assistant",
		ToolCalls: []ToolCall{{ID: "call_1", Type: "function", Index: 1, Function: ToolCallFunc{Name: "Read"}}},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal err: %v", err)
	}
	if strings.Contains(string(b), `"index"`) {
		t.Errorf("单调用(index 从 1 起)也不得带 index, got: %s", string(b))
	}
}

// TestToolCallIndexStillDecodes:剥的只是出站。入站 index 必须照常解析 ——
// 它是 toolBuf 归并分片和升序拼装的唯一依据,丢了会直接丢工具调用。
func TestToolCallIndexStillDecodes(t *testing.T) {
	var tc ToolCall
	if err := json.Unmarshal([]byte(`{"id":"call_x","type":"function","index":3,"function":{"name":"Read","arguments":"{}"}}`), &tc); err != nil {
		t.Fatalf("unmarshal err: %v", err)
	}
	if tc.Index != 3 {
		t.Errorf("入站 index 应保留, got %d", tc.Index)
	}
	if tc.ID != "call_x" || tc.Function.Name != "Read" {
		t.Errorf("unexpected decode: %+v", tc)
	}
}
