package trae

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/model"
)

const replayTruncateMarker = "...[history truncated]..."

// replayTestBlocks 按原生重放的真实渲染路径生成文本块：每条消息一个块（user/assistant 交替），
// 与 provider_native_v3.go / provider_native_v5.go 全量重放时的 blocks 构造方式一致。
func replayTestBlocks(texts []string) []string {
	msgs := make([]model.Message, 0, len(texts))
	for i, text := range texts {
		role := model.RoleUser
		if i%2 == 1 {
			role = model.RoleAssistant
		}
		msgs = append(msgs, model.Message{Role: role, Content: []model.ContentPart{{Type: "text", Text: text}}})
	}
	return upstream.RenderMessageBlocks(msgs, nil, -1)
}

// cjkReplayRunes 返回 n 个中文字符（UTF-8 下 3 字节/字）。
func cjkReplayRunes(n int) string {
	const pool = "人工智能正在重塑软件开发流程并加速行业数字化转型"
	runes := []rune(pool)
	out := make([]rune, 0, n)
	for len(out) < n {
		take := n - len(out)
		if take > len(runes) {
			take = len(runes)
		}
		out = append(out, runes[:take]...)
	}
	return string(out)
}

// replayLimitFor 按重放路径的规则算出最终字符额度：token 额度与字节额度取较小值。
func replayLimitFor(chars, bytesLen int, cfgRatio float64, cfgChars int, convKey string) int {
	limit := computeNativeHistoryLimitForSize(chars, bytesLen, nil, cfgRatio, cfgChars, convKey)
	if byteLimit := nativeReplayByteLimit(bytesLen, chars); bytesLen > NativeReplayMaxBytes && (limit <= 0 || byteLimit < limit) {
		limit = byteLimit
	}
	return limit
}

// 中文为主（3 字节/字）的历史超过 300KB：必须触发中间裁剪，结果落在字节预算内，
// 保留首块头部与末块尾部，并插入截断标记。默认配置（Ratio/Chars 均未设）下也要裁。
func TestReplayByteBudgetCutsChineseHeavyHistory(t *testing.T) {
	const headSentinel = "HEAD-SENTINEL-开头"
	const tailSentinel = "TAIL-SENTINEL-结尾"
	texts := []string{headSentinel + cjkReplayRunes(20_000)}
	for i := 0; i < 30; i++ {
		texts = append(texts, cjkReplayRunes(4_000))
	}
	texts = append(texts, cjkReplayRunes(20_000)+tailSentinel)

	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= 300*1024 {
		t.Fatalf("fixture too small: %d bytes, want > 300KB", bytesLen)
	}
	if limit := computeNativeHistoryLimitForSize(chars, bytesLen, nil, 0, 0, "conv-cjk"); limit != 0 {
		t.Fatalf("default config must yield no token limit, got %d", limit)
	}

	limit := replayLimitFor(chars, bytesLen, 0, 0, "conv-cjk")
	if limit != nativeReplayByteLimit(bytesLen, chars) {
		t.Fatalf("over budget with no token limit must use byte limit %d, got %d", nativeReplayByteLimit(bytesLen, chars), limit)
	}
	prompt, usedLimit := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-cjk")

	if got := len(prompt); got > NativeReplayMaxBytes {
		t.Fatalf("cut prompt still over byte budget: %d > %d", got, NativeReplayMaxBytes)
	}
	if usedLimit <= 0 {
		t.Fatalf("byte budget must produce a positive rune limit, got %d", usedLimit)
	}
	if !strings.Contains(prompt, replayTruncateMarker) {
		t.Fatalf("cut prompt missing marker %q", replayTruncateMarker)
	}
	// 块按 "[user]\n<text>" 渲染，头部标记紧跟角色前缀；只看开头一小段即可确认首块头部被保留。
	if head := string([]rune(prompt)[:min(48, utf8.RuneCountInString(prompt))]); !strings.Contains(head, headSentinel) {
		t.Fatalf("first block head not preserved, prompt starts with %q", head)
	}
	if !strings.HasSuffix(prompt, tailSentinel) {
		t.Fatalf("last block tail not preserved, prompt ends with %q", string([]rune(prompt)[max(0, utf8.RuneCountInString(prompt)-32):]))
	}
	if n := utf8.RuneCountInString(prompt); n > usedLimit+64 {
		t.Fatalf("cut prompt has %d runes, exceeds limit %d (+ marker slack)", n, usedLimit)
	}
}

// 预算内的输入必须与改动前完全一致：输出等于 JoinNativeBlocks(blocks, 0)，且不出现标记。
func TestReplayByteBudgetLeavesSmallHistoryUntouched(t *testing.T) {
	texts := []string{"开头" + cjkReplayRunes(2_000)}
	for i := 0; i < 8; i++ {
		texts = append(texts, cjkReplayRunes(2_000)+" ascii filler text "+strings.Repeat("x", 40))
	}
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen > 64*1024 {
		t.Fatalf("fixture should be ~50KB, got %d bytes", bytesLen)
	}
	if bytesLen > NativeReplayMaxBytes {
		t.Fatalf("fixture must be under budget %d, got %d bytes", NativeReplayMaxBytes, bytesLen)
	}

	want := upstream.JoinNativeBlocks(blocks, 0)
	if len(want) != bytesLen {
		t.Fatalf("JoinNativeBlocks(blocks, 0) bytes %d != metrics %d", len(want), bytesLen)
	}
	limit := replayLimitFor(chars, bytesLen, 0, 0, "conv-small")
	if limit != 0 {
		t.Fatalf("under budget with default config must keep limit 0, got %d", limit)
	}
	got, usedLimit := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-small")
	if got != want {
		t.Fatalf("under-budget prompt changed:\n got len=%d\nwant len=%d", len(got), len(want))
	}
	if usedLimit != 0 {
		t.Fatalf("under-budget prompt must not report a cut limit, got %d", usedLimit)
	}
	if strings.Contains(got, replayTruncateMarker) {
		t.Fatalf("under-budget prompt must not contain marker %q", replayTruncateMarker)
	}
}

// ASCII/CJK 混合、略超预算（~260KB）的历史：按 预算/3 反推的额度对 ASCII 偏保守，
// 但拼接结果若仍超预算，×9/10 收缩重试必须把它压进预算。
func TestReplayByteBudgetMixedASCIIAndCJKFits(t *testing.T) {
	var texts []string
	for i := 0; i < 48; i++ {
		// 每块 ≈ 1100 个中文字（3300B）+ 2200 个 ASCII（2200B）≈ 5.5KB，48 块 ≈ 265KB，刚好略超预算。
		texts = append(texts, "mixed-turn-"+cjkReplayRunes(1_100)+" "+strings.Repeat("a", 2_200))
	}
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= NativeReplayMaxBytes {
		t.Fatalf("fixture must exceed budget %d, got %d bytes", NativeReplayMaxBytes, bytesLen)
	}
	if bytesLen > 300*1024 {
		t.Fatalf("fixture should be ~260KB, got %d bytes", bytesLen)
	}
	// 粗验混合比例：字节/字符 ≈ 2 说明确实是一半 CJK（3B）一半 ASCII（1B）。
	if ratio := float64(bytesLen) / float64(chars); ratio < 1.6 || ratio > 2.4 {
		t.Fatalf("fixture is not a real ASCII/CJK mix: bytes/char = %.2f", ratio)
	}

	limit := replayLimitFor(chars, bytesLen, 0, 0, "conv-mixed")
	prompt, usedLimit := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-mixed")
	if got := len(prompt); got > NativeReplayMaxBytes {
		t.Fatalf("mixed prompt still over byte budget: %d > %d", got, NativeReplayMaxBytes)
	}
	if usedLimit <= 0 {
		t.Fatalf("byte budget must produce a positive rune limit, got %d", usedLimit)
	}
	if !strings.Contains(prompt, replayTruncateMarker) {
		t.Fatalf("cut prompt missing marker %q", replayTruncateMarker)
	}
	if head := string([]rune(prompt)[:min(32, utf8.RuneCountInString(prompt))]); !strings.Contains(head, "mixed-turn-") {
		t.Fatalf("first block head not preserved, prompt starts with %q", head)
	}
}

// 已配置 token 额度（NativeHistoryChars）且比字节额度更紧时：沿用 token 额度（min 语义，不放宽）。
func TestReplayByteBudgetKeepsTighterTokenLimit(t *testing.T) {
	texts := []string{cjkReplayRunes(30_000)}
	for i := 0; i < 20; i++ {
		texts = append(texts, cjkReplayRunes(5_000))
	}
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= NativeReplayMaxBytes {
		t.Fatalf("fixture must exceed budget, got %d bytes", bytesLen)
	}
	if limit := computeNativeHistoryLimitForSize(chars, bytesLen, nil, 0, 30_000, "conv-tok"); limit != 30_000 {
		t.Fatalf("token limit = %d, want 30000", limit)
	}
	if nativeReplayByteLimit(0, 0) < 30_000 {
		t.Fatalf("precondition: byte limit %d should be looser than token limit 30000", nativeReplayByteLimit(0, 0))
	}

	limit := replayLimitFor(chars, bytesLen, 0, 30_000, "conv-tok")
	if limit != 30_000 {
		t.Fatalf("tighter token limit must win, got %d", limit)
	}
	prompt, usedLimit := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-tok")
	if usedLimit != 30_000 {
		t.Fatalf("tighter token limit must be kept through join: used %d, want 30000", usedLimit)
	}
	if got := len(prompt); got > NativeReplayMaxBytes {
		t.Fatalf("prompt with token limit still over byte budget: %d > %d", got, NativeReplayMaxBytes)
	}
	if n := utf8.RuneCountInString(prompt); n > 30_000+64 {
		t.Fatalf("prompt has %d runes, exceeds token limit 30000", n)
	}
}

// 已配置 token 额度比字节额度更宽松时：字节额度收紧它（min 语义）。
func TestReplayByteBudgetOverridesLooserTokenLimit(t *testing.T) {
	texts := []string{cjkReplayRunes(30_000)}
	for i := 0; i < 20; i++ {
		texts = append(texts, cjkReplayRunes(5_000))
	}
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= NativeReplayMaxBytes {
		t.Fatalf("fixture must exceed budget, got %d bytes", bytesLen)
	}
	// NativeHistoryChars=100000 比字节额度（≈85k）更宽松 → 应被字节额度收紧。
	limit := replayLimitFor(chars, bytesLen, 0, 100_000, "conv-tok2")
	if limit != nativeReplayByteLimit(bytesLen, chars) {
		t.Fatalf("looser token limit must be tightened to byte limit %d, got %d", nativeReplayByteLimit(bytesLen, chars), limit)
	}
	prompt, usedLimit := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-tok2")
	if usedLimit > nativeReplayByteLimit(bytesLen, chars) {
		t.Fatalf("used limit %d exceeds byte limit %d", usedLimit, nativeReplayByteLimit(bytesLen, chars))
	}
	if got := len(prompt); got > NativeReplayMaxBytes {
		t.Fatalf("prompt still over byte budget: %d > %d", got, NativeReplayMaxBytes)
	}
}

// 直接把 limit=0 交给 joinReplayPrompt（调用方漏算 min 时）也必须兜底裁剪，不能原样放行超预算内容。
func TestReplayByteBudgetGuardsZeroLimit(t *testing.T) {
	texts := []string{cjkReplayRunes(100_000)}
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= NativeReplayMaxBytes {
		t.Fatalf("fixture must exceed budget, got %d bytes", bytesLen)
	}
	prompt, usedLimit := joinReplayPromptSized(blocks, 0, bytesLen, chars, "conv-zero")
	if got := len(prompt); got > NativeReplayMaxBytes {
		t.Fatalf("zero-limit prompt still over byte budget: %d > %d", got, NativeReplayMaxBytes)
	}
	if usedLimit != nativeReplayByteLimit(bytesLen, chars) {
		t.Fatalf("zero limit must fall back to byte limit %d, got %d", nativeReplayByteLimit(bytesLen, chars), usedLimit)
	}
	if !strings.Contains(prompt, replayTruncateMarker) {
		t.Fatalf("cut prompt missing marker %q", replayTruncateMarker)
	}
}

// 英文为主（~1 字节/字）的历史：字符额度应按实际字节/字符比换算，而不是一律按 CJK 的 预算/3，
// 否则 230KB 的预算只能装 ~78k 字符，英文历史会被裁掉三分之二。
func TestReplayByteBudgetScalesLimitByActualByteRatio(t *testing.T) {
	cjkLimit := nativeReplayByteLimit(0, 0)
	asciiLimit := nativeReplayByteLimit(300_000, 300_000) // 1 byte/char
	if asciiLimit <= cjkLimit {
		t.Fatalf("ascii-derived limit %d should exceed cjk worst-case limit %d", asciiLimit, cjkLimit)
	}
	if asciiLimit > NativeReplayMaxBytes {
		t.Fatalf("ascii limit %d must not exceed byte budget %d", asciiLimit, NativeReplayMaxBytes)
	}
	// 比值异常（0 或 >3）时回落到 CJK 最坏情况
	if got := nativeReplayByteLimit(100, 0); got != cjkLimit {
		t.Fatalf("chars=0 must fall back to cjk limit, got %d", got)
	}
	if got := nativeReplayByteLimit(1_000_000, 10); got != cjkLimit {
		t.Fatalf("ratio>3 must fall back to cjk limit, got %d", got)
	}

	// 英文超预算历史：裁剪后既在预算内，又保留了比 CJK 更多的字符
	texts := []string{"HEAD" + strings.Repeat("abcde ", 20_000)}
	for i := 0; i < 30; i++ {
		texts = append(texts, strings.Repeat("xyz ", 10_000))
	}
	texts = append(texts, strings.Repeat("tail ", 20_000)+"TAIL")
	blocks := replayTestBlocks(texts)
	chars, bytesLen := upstream.NativeBlocksMetrics(blocks)
	if bytesLen <= 300*1024 {
		t.Fatalf("fixture too small: %d bytes", bytesLen)
	}
	limit := replayLimitFor(chars, bytesLen, 0, 0, "conv-ascii")
	prompt, _ := joinReplayPromptSized(blocks, limit, bytesLen, chars, "conv-ascii")
	if len(prompt) > NativeReplayMaxBytes {
		t.Fatalf("cut prompt over budget: %d", len(prompt))
	}
	if runeCount(prompt) <= cjkLimit {
		t.Fatalf("ascii history should keep more than cjk worst-case chars: got %d runes, cjk limit %d", runeCount(prompt), cjkLimit)
	}
}

func runeCount(s string) int { return len([]rune(s)) }
