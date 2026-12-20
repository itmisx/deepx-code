package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"deepx/tools"
)

func tc(name string, args string) ToolCall {
	return ToolCall{ID: "call_" + name + args, Type: "function", Function: ToolCallFunc{Name: name, Arguments: args}}
}

// TestPlanToolGroups_AllReadOnlyOneGroup:一批纯读取合成一段 —— 这正是 issue #243 要优化的
// 主场景(模型一口气发多个 Read/Grep)。
func TestPlanToolGroups_AllReadOnlyOneGroup(t *testing.T) {
	calls := []ToolCall{tc("Read", "{}"), tc("Grep", "{}"), tc("Glob", "{}"), tc("Fetch", "{}")}
	got := planToolGroups(calls, AgentMode_Auto)
	want := [][]int{{0, 1, 2, 3}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want %v, got %v", want, got)
	}
}

// TestPlanToolGroups_NoReorderAcrossWrite:**不跨越串行调用重排**。
// [Read, Write, Read] 必须切成三段,绝不能把两个 Read 并到一起提到 Write 前面 ——
// 模型在一条消息里的调用顺序是它表达的意图,重排是语义改写。
func TestPlanToolGroups_NoReorderAcrossWrite(t *testing.T) {
	calls := []ToolCall{tc("Read", "{}"), tc("Write", "{}"), tc("Read", "{}")}
	got := planToolGroups(calls, AgentMode_Auto)
	want := [][]int{{0}, {1}, {2}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want %v, got %v", want, got)
	}
}

// TestPlanToolGroups_MixedRuns:混合序列按"连续安全段"切,段内并发、段间串行,顺序不变。
func TestPlanToolGroups_MixedRuns(t *testing.T) {
	calls := []ToolCall{
		tc("Read", "{}"), tc("Read", "{}"), // 并行段
		tc("Bash", "{}"),                                     // 串行
		tc("Grep", "{}"), tc("Tree", "{}"), tc("List", "{}"), // 并行段
		tc("Update", "{}"), // 串行
	}
	got := planToolGroups(calls, AgentMode_Auto)
	want := [][]int{{0, 1}, {2}, {3, 4, 5}, {6}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want %v, got %v", want, got)
	}
}

// TestPlanToolGroups_CoversEveryCallInOrder:分组拼起来必须严格等于 0..n-1 且顺序不变。
// 这是"结果按原 toolCalls 顺序入 convo、前缀缓存不抖"的前提,漏一个就是丢工具调用。
func TestPlanToolGroups_CoversEveryCallInOrder(t *testing.T) {
	names := []string{"Read", "Write", "Grep", "Bash", "Fetch", "Search", "AskUser", "OCR", "Tree", "Explore"}
	calls := make([]ToolCall, len(names))
	for i, n := range names {
		calls[i] = tc(n, fmt.Sprintf("{\"i\":%d}", i))
	}
	for _, mode := range []AgentMode{AgentMode_Auto, AgentMode_Plan, AgentMode_Review} {
		var flat []int
		for _, g := range planToolGroups(calls, mode) {
			if len(g) == 0 {
				t.Fatalf("mode=%v: 出现空段", mode)
			}
			flat = append(flat, g...)
		}
		for i := range calls {
			if i >= len(flat) || flat[i] != i {
				t.Fatalf("mode=%v: 分组未覆盖全部调用或顺序被打乱: %v", mode, flat)
			}
		}
	}
}

// TestPlanToolGroups_InterceptedToolsStaySerial:被 agent 循环拦截的工具(改 agent 自身状态
// 或派子 agent)一律单独成段,否则并发跑它们会绕过拦截逻辑。
func TestPlanToolGroups_InterceptedToolsStaySerial(t *testing.T) {
	for _, name := range []string{
		"AskUser", "Workflow", "CreatePlan", "Todo", "UpdatePlanStatus",
		"SwitchModel", "Explore", "Remember", "OCR", "Write", "Update", "Bash",
		"KillBash", "Memory", "LoadSkill", "BashOutput", "structured_output",
		"mcp__srv__anything",
	} {
		if isParallelSafe(tc(name, "{}"), AgentMode_Auto) {
			t.Errorf("%s 不该被判为并行安全", name)
		}
	}
}

// TestIsParallelSafe_ReviewableNeverParallel:review 模式下需要人工确认的调用必须串行。
// allowlist 里本来就没有它们,这里锁住那道纵深防御,防止将来往 allowlist 加工具时漏考虑。
func TestIsParallelSafe_ReviewableNeverParallel(t *testing.T) {
	parallelSafeToolNames["Write"] = true // 模拟"将来有人误把 Write 加进 allowlist"
	defer delete(parallelSafeToolNames, "Write")
	if isParallelSafe(tc("Write", "{}"), AgentMode_Review) {
		t.Error("review 模式下 Write 必须串行(要弹确认框)")
	}
}

// TestRunToolsConcurrent_ResultsStayOrdered:并发执行后结果必须按入参下标对位 ——
// 这是"与串行执行逐字节一致"的核心。用一批真实 Read 跑,每个文件内容不同,
// 错位会立刻暴露。-race 下同时验证无数据竞争。
func TestRunToolsConcurrent_ResultsStayOrdered(t *testing.T) {
	dir := t.TempDir()
	const n = 12
	calls := make([]ToolCall, n)
	for i := range calls {
		p := filepath.Join(dir, fmt.Sprintf("f%02d.txt", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("CONTENT-%02d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		calls[i] = ToolCall{
			ID:       fmt.Sprintf("call_%d", i),
			Type:     "function",
			Function: ToolCallFunc{Name: "Read", Arguments: fmt.Sprintf(`{"path":%q}`, p)},
		}
	}
	results := runToolsConcurrent(calls, AgentMode_Auto, nil)
	if len(results) != n {
		t.Fatalf("want %d results, got %d", n, len(results))
	}
	for i, r := range results {
		if !strings.Contains(r.Output, fmt.Sprintf("CONTENT-%02d", i)) {
			t.Errorf("results[%d] 错位: %q", i, r.Output)
		}
	}
}

// TestRunToolsConcurrent_RespectsConcurrencyCap:并发度受 maxToolConcurrency 限,
// 超出的排队但仍然**全部执行**(不是被丢弃)。
func TestRunToolsConcurrent_RespectsConcurrencyCap(t *testing.T) {
	var mu sync.Mutex
	var cur, peak, total int
	// 临时往工具表塞一个探针工具(tools.Tools 是包级 slice,测试内顺序执行,用完还原)。
	gate := make(chan struct{})
	var gateOnce sync.Once
	orig := tools.Tools
	tools.Tools = append(append([]tools.Tool(nil), orig...), tools.Tool{
		Name:     "ParallelProbe",
		ReadOnly: true,
		Executor: func(map[string]any) tools.ToolResult {
			mu.Lock()
			cur++
			total++
			if cur > peak {
				peak = cur
			}
			reached := cur
			mu.Unlock()
			// 前 maxToolConcurrency 个到齐之前都卡住 —— 这样"峰值能打到上限"和
			// "超出的确实在排队"两件事都被真正验证到,而不是碰运气。
			//
			// 必须用 Once:闸门放开后,后面几波同样会再次把 cur 顶到上限,
			// 裸 close 第二次就是 "close of closed channel" panic(本测试最初就是这么挂的)。
			if reached == maxToolConcurrency {
				gateOnce.Do(func() { close(gate) })
			}
			<-gate
			mu.Lock()
			cur--
			mu.Unlock()
			return tools.ToolResult{Output: "ok", Success: true}
		},
	})
	defer func() { tools.Tools = orig }()
	parallelSafeToolNames["ParallelProbe"] = true
	defer delete(parallelSafeToolNames, "ParallelProbe")

	const n = maxToolConcurrency * 3
	calls := make([]ToolCall, n)
	for i := range calls {
		calls[i] = tc("ParallelProbe", fmt.Sprintf("{\"i\":%d}", i))
	}
	runToolsConcurrent(calls, AgentMode_Auto, nil)

	mu.Lock()
	defer mu.Unlock()
	if total != n {
		t.Errorf("全部调用都应执行(超出上限的只排队、不丢弃): want %d, got %d", n, total)
	}
	if peak > maxToolConcurrency {
		t.Errorf("并发度 %d 超过上限 %d", peak, maxToolConcurrency)
	}
	if peak != maxToolConcurrency {
		t.Errorf("并发度应打满上限 %d, 实际峰值 %d", maxToolConcurrency, peak)
	}
}

// TestNoteLastFile_MatchesSerialOrder:并行段 join 之后按原顺序补记 lastFile,
// 结果必须与串行执行一致 —— 即"调用顺序上最后一个 fileToolNames 工具的 path"。
func TestNoteLastFile_MatchesSerialOrder(t *testing.T) {
	calls := []ToolCall{
		tc("Read", `{"path":"a.go"}`),
		tc("Grep", `{"path":"somewhere/"}`), // 不在 fileToolNames,不该污染 lastFile
		tc("Read", `{"path":"b.go"}`),
		tc("List", `{"path":"dir/"}`), // 同上
	}
	last := ""
	for _, c := range calls {
		noteLastFile(c, &last)
	}
	if last != "b.go" {
		t.Errorf("lastFile 应为调用顺序上最后一个 Read 的 path(b.go), got %q", last)
	}
}

// TestNoteLastFile_NilSafe:并行段把 nil lastFile 传进 executeTool,补记路径也得容忍 nil。
func TestNoteLastFile_NilSafe(t *testing.T) {
	noteLastFile(tc("Read", `{"path":"a.go"}`), nil)
	noteLastFilePath("Read", "a.go", nil)
}
