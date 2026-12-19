package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// TestRenderUserBubbleNoOverflow 验证用户消息里的超长无空格单行(日志/JSON/minified
// 代码)会被硬折行、且每行都补白到统一宽度铺满 chat 区。这里同时钉死两件事:
//   - 不横向溢出:任何行显示宽度都不超过 viewportW(= 色条 1 列 + boxW)。
//   - 不双倍行距:lipgloss 的 Width 已经硬折行 + 补白,绝不能再套 ansi.Wrap 二次折行 ——
//     那会把行尾补白顶到新行、生成交替空行并打散补白。故此处要求每行都恰好铺满 viewportW、
//     且每行都含实际内容(无空的 "┃ " 行)。任一条不满足即说明二次折行回归复现。
func TestRenderUserBubbleNoOverflow(t *testing.T) {
	const viewportW = 40
	longNoSpace := strings.Repeat("x", 200) // 200 字符无空格,远超 boxW
	out := renderUserBubble(longNoSpace, viewportW)

	lines := strings.Split(out, "\n")
	if len(lines) == 0 {
		t.Fatal("empty output")
	}
	for i, line := range lines {
		plain := ansi.Strip(line)
		w := ansi.StringWidth(plain)
		// 每行都应铺满 viewportW:不足=补白被打散(二次折行回归),超过=横向溢出。
		if w != viewportW {
			t.Fatalf("line %d width %d != viewportW %d (overflow or broken padding): %q", i, w, viewportW, plain)
		}
		// 去掉色条与补白后必须还有实际内容:出现空行=二次折行插入的交替空行。
		if strings.Trim(plain, "┃ ") == "" {
			t.Fatalf("line %d is a blank/padding-only row (double-wrap regression): %q", i, plain)
		}
	}
}

// TestRenderUserBubbleNormalText 验证普通带空格文本仍正常按行渲染。
func TestRenderUserBubbleNormalText(t *testing.T) {
	out := renderUserBubble("hello world\nsecond line", 40)
	if !strings.Contains(out, "hello world") || !strings.Contains(out, "second line") {
		t.Fatalf("normal text lost: %q", out)
	}
}

// TestRenderUserBubbleBackgroundStaysFlush 守住"底色可以铺"这个前提。
//
// 底色一度被关掉(34fe398「避免整片底色显乱」),成因是二次折行打散了行尾补白 —— 没底色
// 时那片补白是透明的、参差看不见;铺上底色立刻变成右边缘参差 + 条纹。上面那个测试守的是
// 补白本身,这里补上**底色视角**的覆盖:宽度 × 内容类型的矩阵,每行都必须严格等于 viewportW。
//
// 为什么要单独列 CJK / emoji / 无空格长串:这仓库的宽度计算是反复出问题的地方
// (scripts/widthprobe、ensureEmojiSpacing、stripVS16,以及"分割线对齐 / 控制字符顶歪"两次修复)。
// 一旦这些路径上的宽度算错,底色会把它从"看不见"升级成"看得见的缺陷"。
func TestRenderUserBubbleBackgroundStaysFlush(t *testing.T) {
	samples := map[string]string{
		"ascii":       "帮我把 agent/llm.go:882 的串行循环改成并发调度",
		"longNoSpace": strings.Repeat("x", 200),
		"cjk":         strings.Repeat("中文测试", 40),
		"emoji":       "修好了 ✅ 并行执行 🚀 tool call ⚡️ 完成 🎉",
		"mixed":       "见 agent/parallel_tools.go —— planToolGroups 把 [Read, Write, Read] 切三段 ✅",
		"multiline":   "第一行\n第二行稍微长一点点\n第三行",
	}
	for _, w := range []int{40, 72, 100, 120} {
		for name, s := range samples {
			for i, line := range strings.Split(renderUserBubble(s, w), "\n") {
				if got := ansi.StringWidth(ansi.Strip(line)); got != w {
					t.Errorf("w=%d %s line%d 宽度 %d != %d —— 右边缘参差,铺底色后会显乱",
						w, name, i, got, w)
				}
			}
		}
	}
}
