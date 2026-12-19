package web

import "testing"

func boolp(b bool) *bool { return &b }

// === 并发工具调用的结果配对(issue #243)===
//
// 并行执行后,一轮里 N 条 tool_call 会在任何 tool_result 之前全部发完,结果再陆续回来、
// 且顺序不定。原来按"最近一个同名 running"配对在这种时序下必然串位置 —— 下面锁住按
// CallID 配对的新行为,以及对不带 id 的旧事件源的回退兼容。

// TestToolPairing_ConcurrentSameNameOutOfOrder:三个并发 Read 先全部 start,
// 结果**乱序**回来。每条结果必须落到自己那条工具条上。
func TestToolPairing_ConcurrentSameNameOutOfOrder(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	for _, c := range []struct{ callID, args string }{
		{"call_0", `{"path":"a.go"}`},
		{"call_1", `{"path":"b.go"}`},
		{"call_2", `{"path":"c.go"}`},
	} {
		h.Broadcast(Event{Kind: "tool_call", CallID: c.callID, Name: "Read", Args: c.args})
	}
	// 乱序回填:2 → 0 → 1
	h.Broadcast(Event{Kind: "tool_result", CallID: "call_2", Name: "Read", Output: "C", Success: boolp(true)})
	h.Broadcast(Event{Kind: "tool_result", CallID: "call_0", Name: "Read", Output: "A", Success: boolp(false)})
	h.Broadcast(Event{Kind: "tool_result", CallID: "call_1", Name: "Read", Output: "B", Success: boolp(true)})

	snap := h.SnapshotCopy()
	if len(snap.ToolCalls) != 3 {
		t.Fatalf("want 3 tool calls, got %d", len(snap.ToolCalls))
	}
	wantOut := []string{"A", "B", "C"}
	wantStatus := []string{"failed", "done", "done"}
	for i, tc := range snap.ToolCalls {
		if tc.Output != wantOut[i] {
			t.Errorf("ToolCalls[%d].Output = %q, want %q(结果串位置了)", i, tc.Output, wantOut[i])
		}
		if tc.Status != wantStatus[i] {
			t.Errorf("ToolCalls[%d].Status = %q, want %q", i, tc.Status, wantStatus[i])
		}
	}
	// 对话流里的工具条必须同步成一样的内容。
	var seen int
	for _, m := range snap.Messages {
		if m.Role != "tool" {
			continue
		}
		if m.Output != wantOut[seen] || m.Status != wantStatus[seen] {
			t.Errorf("Messages tool[%d] = (%q,%q), want (%q,%q)", seen, m.Output, m.Status, wantOut[seen], wantStatus[seen])
		}
		seen++
	}
	if seen != 3 {
		t.Errorf("对话流里应有 3 条工具条, got %d", seen)
	}
}

// TestToolPairing_SynthesizedIDsReusedAcrossRounds:供应商不给 id 时 call id 是按轮合成的
// (call_0/call_1),**跨轮会重复**。第 N 轮的结果必定早于第 N+1 轮的 tool_call,
// 所以"开始时覆盖写映射"是对的 —— 第二轮不能把结果写回第一轮那条。
func TestToolPairing_SynthesizedIDsReusedAcrossRounds(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "tool_call", CallID: "call_0", Name: "Read", Args: `{"path":"r1"}`})
	h.Broadcast(Event{Kind: "tool_result", CallID: "call_0", Name: "Read", Output: "round1", Success: boolp(true)})
	h.Broadcast(Event{Kind: "tool_call", CallID: "call_0", Name: "Read", Args: `{"path":"r2"}`})
	h.Broadcast(Event{Kind: "tool_result", CallID: "call_0", Name: "Read", Output: "round2", Success: boolp(true)})

	snap := h.SnapshotCopy()
	if len(snap.ToolCalls) != 2 {
		t.Fatalf("want 2 tool calls, got %d", len(snap.ToolCalls))
	}
	if snap.ToolCalls[0].Output != "round1" || snap.ToolCalls[1].Output != "round2" {
		t.Errorf("跨轮复用的 call id 串了: %q / %q", snap.ToolCalls[0].Output, snap.ToolCalls[1].Output)
	}
	if snap.ToolCalls[0].ID == snap.ToolCalls[1].ID {
		t.Error("视图 id 必须唯一(前端拿它当 DOM key),不能跟着 call id 一起复用")
	}
}

// TestToolPairing_FallsBackToNameWhenNoCallID:不带 CallID 的事件(旧事件源 / 快照重放)
// 仍按"最近一个同名 running"配对,行为与并行化之前一致。
func TestToolPairing_FallsBackToNameWhenNoCallID(t *testing.T) {
	h := NewHub("flash", "pro", "/tmp/ws", "zh")
	h.Broadcast(Event{Kind: "tool_call", Name: "Grep", Args: `{"pattern":"x"}`})
	h.Broadcast(Event{Kind: "tool_result", Name: "Grep", Output: "hit", Success: boolp(true)})

	snap := h.SnapshotCopy()
	if len(snap.ToolCalls) != 1 {
		t.Fatalf("want 1 tool call, got %d", len(snap.ToolCalls))
	}
	if snap.ToolCalls[0].Status != "done" || snap.ToolCalls[0].Output != "hit" {
		t.Errorf("无 CallID 时应退回按名配对, got (%q,%q)", snap.ToolCalls[0].Status, snap.ToolCalls[0].Output)
	}
	var found bool
	for _, m := range snap.Messages {
		if m.Role == "tool" {
			found = true
			if m.Status != "done" || m.Output != "hit" {
				t.Errorf("对话流工具条未同步: (%q,%q)", m.Status, m.Output)
			}
		}
	}
	if !found {
		t.Error("对话流里应有一条工具条")
	}
}
