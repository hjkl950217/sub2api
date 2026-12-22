package apicompat

// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：正文中的
// <thinking>/<think>/<analysis>/<reasoning> 标签搬回 thinking 块，并拦截整段
// reasoning 被原样复制进 content；见同名函数下的保护范围说明。）

import (
	"strings"
	"unicode"
)

// 思考标签保护：部分上游会把思考内容用 <thinking>/<think...> 等 XML 标签包在
// 正文里返回。转换桥若原样转成可见文本，思考内容就会出现在用户界面中。这里只在
// 「整条可见正文以四个开标签之一开头」时启用解析，把同名成对标签及内容搬进
// thinking / reasoning 通道；普通回复完全不变。
//
// 保护的标签名（大小写不敏感）。
var ccThinkingTagNames = []string{"thinking", "think", "analysis", "reasoning"}

type ccTextGuardMode uint8

const (
	// ccTextGuardDeciding：尚未决定这条回复是否需要解析；零值即可用。
	ccTextGuardDeciding ccTextGuardMode = iota
	ccTextGuardInactive
	ccTextGuardActive
)

type ccTagMatch uint8

const (
	ccTagMismatch ccTagMatch = iota
	ccTagNeedMore
	ccTagComplete
)

// ccTextSpanKind 标识一段输出属于可见正文还是思考内容。
type ccTextSpanKind uint8

const (
	ccTextSpanText ccTextSpanKind = iota
	ccTextSpanThinking
)

// ccTextSpan 是守卫输出的一段文本。各协议桥自行决定把 text 与 thinking
// 分别映射到哪个通道（text_delta / thinking_delta、output_text / reasoning 等）。
type ccTextSpan struct {
	Kind ccTextSpanKind
	Text string
}

// ccTextGuard 保存流式正文的增量解析状态。
// pending 只保留跨 chunk 的未决前缀（前导空白、半个标签、行首前缀），大段正文
// 会立即输出。
type ccTextGuard struct {
	mode        ccTextGuardMode
	inThinking  bool
	thinkingTag string
	pending     []rune
	linePrefix  []rune
	atLineStart bool
	inFence     bool
}

func ccRuneEqualFoldLower(r rune, lower rune) bool {
	if r >= 'A' && r <= 'Z' {
		r += 'a' - 'A'
	}
	return r == lower
}

// matchCCOpeningTag 检查 runes 是否以 <name> 开头（name 来自四个受保护标签）。
// 返回匹配到的标签名、消耗的 rune 数和匹配状态。
func matchCCOpeningTag(runes []rune) (string, int, ccTagMatch) {
	needMore := false
	for _, name := range ccThinkingTagNames {
		n := len(name) + 2 // <name>
		m := len(runes)
		ok := true
		limit := m
		if limit > n {
			limit = n
		}
		for i := 0; i < limit; i++ {
			var want rune
			switch i {
			case 0:
				want = '<'
			case n - 1:
				want = '>'
			default:
				want = rune(name[i-1])
			}
			if !ccRuneEqualFoldLower(runes[i], want) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if m >= n {
			return name, n, ccTagComplete
		}
		needMore = true
	}
	if needMore {
		return "", 0, ccTagNeedMore
	}
	return "", 0, ccTagMismatch
}

// matchCCClosingTag 检查 runes 是否以 </name> 开头。
func matchCCClosingTag(runes []rune, name string) (int, ccTagMatch) {
	n := len(name) + 3 // </name>
	m := len(runes)
	limit := m
	if limit > n {
		limit = n
	}
	for i := 0; i < limit; i++ {
		var want rune
		switch i {
		case 0:
			want = '<'
		case 1:
			want = '/'
		case n - 1:
			want = '>'
		default:
			want = rune(name[i-2])
		}
		if !ccRuneEqualFoldLower(runes[i], want) {
			return 0, ccTagMismatch
		}
	}
	if m >= n {
		return n, ccTagComplete
	}
	return 0, ccTagNeedMore
}

// feed 接收一段文本增量，返回带类型的文本片段。
func (g *ccTextGuard) feed(text string) []ccTextSpan {
	if text == "" {
		return nil
	}
	if g.mode == ccTextGuardInactive {
		return []ccTextSpan{{Kind: ccTextSpanText, Text: text}}
	}
	g.pending = append(g.pending, []rune(text)...)
	return g.process(false)
}

// finish 在流结束或遇到工具调用、终结事件前调用：把尚未决定的缓冲全部释放。
// 仍在未闭合标签里的内容归 thinking，普通文本归 text；块本身由调用方随后关闭。
func (g *ccTextGuard) finish() []ccTextSpan {
	spans := g.process(true)
	if len(g.linePrefix) > 0 {
		spans = append(spans, ccTextSpan{Kind: ccTextSpanText, Text: string(g.linePrefix)})
		g.linePrefix = g.linePrefix[:0]
	}
	if len(g.pending) > 0 {
		kind := ccTextSpanText
		if g.mode == ccTextGuardActive && g.inThinking {
			kind = ccTextSpanThinking
		}
		spans = append(spans, ccTextSpan{Kind: kind, Text: string(g.pending)})
		g.pending = g.pending[:0]
	}
	g.inThinking = false
	g.thinkingTag = ""
	// FORK-ANCHOR: cc-text-guard-finish-restores-line-start（二开：finish 收尾后重置回 Deciding 态并恢复行首态，
	// 共享调用方进入新文本块时仍可识别并拦截首行思考标签，不让已判 Inactive 的旧决定放行新块）
	g.mode = ccTextGuardDeciding
	g.atLineStart = true
	g.inFence = false
	return spans
}

func (g *ccTextGuard) process(final bool) []ccTextSpan {
	var spans []ccTextSpan
	var outText, outThink strings.Builder
	flushText := func() {
		if outText.Len() > 0 {
			spans = append(spans, ccTextSpan{Kind: ccTextSpanText, Text: outText.String()})
			outText.Reset()
		}
	}
	flushThink := func() {
		if outThink.Len() > 0 {
			spans = append(spans, ccTextSpan{Kind: ccTextSpanThinking, Text: outThink.String()})
			outThink.Reset()
		}
	}

	if g.mode == ccTextGuardDeciding {
		i := 0
		for i < len(g.pending) && unicode.IsSpace(g.pending[i]) {
			i++
		}
		if i == len(g.pending) {
			if !final {
				return nil
			}
			g.mode = ccTextGuardInactive
			spans = append(spans, ccTextSpan{Kind: ccTextSpanText, Text: string(g.pending)})
			g.pending = g.pending[:0]
			return spans
		}
		if g.pending[i] != '<' {
			g.mode = ccTextGuardInactive
			spans = append(spans, ccTextSpan{Kind: ccTextSpanText, Text: string(g.pending)})
			g.pending = g.pending[:0]
			return spans
		}
		tail := g.pending[i:]
		name, consumed, status := matchCCOpeningTag(tail)
		if status == ccTagComplete {
			g.mode = ccTextGuardActive
			g.inThinking = true
			g.thinkingTag = name
			g.atLineStart = true
			g.pending = append(g.pending[:0], tail[consumed:]...)
		} else if status == ccTagNeedMore && !final {
			return nil
		} else {
			g.mode = ccTextGuardInactive
			spans = append(spans, ccTextSpan{Kind: ccTextSpanText, Text: string(g.pending)})
			g.pending = g.pending[:0]
			return spans
		}
	}

	i := 0
	for i < len(g.pending) {
		pend := g.pending
		if g.inThinking {
			j := i
			for j < len(pend) && pend[j] != '<' {
				j++
			}
			if j > i {
				_, _ = outThink.WriteString(string(pend[i:j]))
			}
			if j == len(pend) {
				break
			}
			consumed, status := matchCCClosingTag(pend[j:], g.thinkingTag)
			switch status {
			case ccTagComplete:
				flushThink()
				g.inThinking = false
				g.atLineStart = true
				i = j + consumed
			case ccTagNeedMore:
				if !final {
					flushThink()
					g.pending = append(g.pending[:0], pend[j:]...)
					return spans
				}
				_, _ = outThink.WriteRune('<')
				i = j + 1
			default:
				_, _ = outThink.WriteRune('<')
				i = j + 1
			}
			continue
		}

		r := pend[i]
		if g.atLineStart {
			if r == ' ' || r == '\t' || r == '\r' {
				g.linePrefix = append(g.linePrefix, r)
				i++
				continue
			}
			if r == '\n' {
				if len(g.linePrefix) > 0 {
					_, _ = outText.WriteString(string(g.linePrefix))
					g.linePrefix = g.linePrefix[:0]
				}
				_, _ = outText.WriteRune('\n')
				i++
				continue
			}
			if r == '`' {
				if len(pend)-i < 3 {
					if !final {
						flushText()
						g.pending = append(g.pending[:0], pend[i:]...)
						return spans
					}
				} else if pend[i+1] == '`' && pend[i+2] == '`' {
					if len(g.linePrefix) > 0 {
						_, _ = outText.WriteString(string(g.linePrefix))
						g.linePrefix = g.linePrefix[:0]
					}
					_, _ = outText.WriteString("```")
					g.inFence = !g.inFence
					g.atLineStart = false
					i += 3
					continue
				}
			}
			if r == '<' && !g.inFence {
				name, consumed, status := matchCCOpeningTag(pend[i:])
				if status == ccTagComplete {
					flushText()
					g.linePrefix = g.linePrefix[:0]
					g.inThinking = true
					g.thinkingTag = name
					g.atLineStart = false
					i += consumed
					continue
				}
				if status == ccTagNeedMore && !final {
					flushText()
					g.pending = append(g.pending[:0], pend[i:]...)
					return spans
				}
			}
			if len(g.linePrefix) > 0 {
				_, _ = outText.WriteString(string(g.linePrefix))
				g.linePrefix = g.linePrefix[:0]
			}
			_, _ = outText.WriteRune(r)
			g.atLineStart = false
			i++
			continue
		}

		if r == '\n' {
			_, _ = outText.WriteRune(r)
			g.atLineStart = true
			i++
			continue
		}
		_, _ = outText.WriteRune(r)
		i++
	}

	flushText()
	flushThink()
	g.pending = g.pending[:0]
	return spans
}

// ccReasoningDuplicateGuard 检测上游把整段 reasoning 原样放进 content 的情况。
// 只有当可见正文是从 reasoning 前缀一路完全相等时才在结束时丢弃；一旦出现
// 不同字符或在相等后又有更多正文，就把缓冲按普通正文放行。
type ccDuplicateMode uint8

const (
	ccDuplicateInitial ccDuplicateMode = iota
	ccDuplicatePass
	ccDuplicateHolding
	ccDuplicateEqual
	// FORK-ANCHOR: cc-reasoning-dup-guard-equal-hold（二开：整段匹配后 reasoning 继续增长时保持丢弃，收尾不把已判重复的缓冲当正文吐出）
	ccDuplicateEqualHold
)

type ccReasoningDuplicateGuard struct {
	mode      ccDuplicateMode
	reasoning strings.Builder
	content   strings.Builder
	// FORK-ANCHOR: cc-reasoning-dup-guard-equal-no-leak（二开：记录已确认与 reasoning 完全相等的前缀长度，分歧放行时剥掉）
	matchedLen int
}

func (g *ccReasoningDuplicateGuard) appendReasoning(text string) {
	if text == "" {
		return
	}
	_, _ = g.reasoning.WriteString(text)
	// FORK-ANCHOR: cc-reasoning-dup-guard-equal-hold（二开：Equal 收到更多 reasoning 转 EqualHold）
	if (g.mode == ccDuplicateEqual || g.mode == ccDuplicateEqualHold) && g.content.Len() < g.reasoning.Len() {
		g.mode = ccDuplicateEqualHold
	}
}

// ccReasoningDupFeed 把正文增量喂给重复推理守卫：内容仍可能是 reasoning 的
// 逐字复制时先扣住，确认出现差异后再经 emit 一次性放行；整段完全等于 reasoning
// 时在 flush 阶段丢弃。emit 由各协议桥提供，负责把放行的正文交给自己的文本出口。
func ccReasoningDupFeed[T any](g *ccReasoningDuplicateGuard, text string, emit func(string) []T) []T {
	if text == "" {
		return nil
	}
	switch g.mode {
	case ccDuplicatePass:
		return emit(text)
	case ccDuplicateInitial:
		if g.reasoning.Len() == 0 {
			g.mode = ccDuplicatePass
			return emit(text)
		}
		_, _ = g.content.WriteString(text)
		g.mode = ccDuplicateHolding
		return ccReasoningDupEvaluate(g, emit)
	case ccDuplicateHolding:
		_, _ = g.content.WriteString(text)
		return ccReasoningDupEvaluate(g, emit)
	case ccDuplicateEqual:
		// FORK-ANCHOR: cc-reasoning-dup-guard-equal-no-leak（二开：Equal 收到新正文时丢弃已扣住的 reasoning 副本，只放行新文本）
		g.content.Reset()
		g.matchedLen = 0
		g.mode = ccDuplicatePass
		return emit(text)
	case ccDuplicateEqualHold:
		// FORK-ANCHOR: cc-reasoning-dup-guard-equal-hold（二开：EqualHold 下的新正文继续按重复候选比较，只有与 reasoning 不同才放行）
		_, _ = g.content.WriteString(text)
		return ccReasoningDupEvaluate(g, emit)
	}
	return emit(text)
}

func ccReasoningDupEvaluate[T any](g *ccReasoningDuplicateGuard, emit func(string) []T) []T {
	held := g.content.String()
	reason := g.reasoning.String()
	if held == reason {
		// FORK-ANCHOR: cc-reasoning-dup-guard-equal-hold（二开：EqualHold 下即使内容再次追平也保持丢弃）
		if g.mode == ccDuplicateEqualHold {
			g.matchedLen = len(reason)
			return nil
		}
		g.matchedLen = len(reason)
		g.mode = ccDuplicateEqual
		return nil
	}
	if strings.HasPrefix(reason, held) {
		// FORK-ANCHOR: cc-reasoning-dup-guard-equal-hold-no-leak（二开：EqualHold 下已匹配前缀继续增长时同步记录长度，分歧时一并剥掉）
		if g.mode == ccDuplicateEqualHold && len(held) > g.matchedLen {
			g.matchedLen = len(held)
		}
		return nil
	}
	g.content.Reset()
	g.mode = ccDuplicatePass
	// FORK-ANCHOR: cc-reasoning-dup-guard-equal-no-leak（二开：已确认等于 reasoning 的前缀不再随正文放行）
	if g.matchedLen > 0 {
		if len(held) >= g.matchedLen && held[:g.matchedLen] == reason[:g.matchedLen] {
			held = held[g.matchedLen:]
		}
		g.matchedLen = 0
	}
	if held == "" {
		return nil
	}
	return emit(held)
}

// ccReasoningDupFlush 在流结束或工具调用前释放比较中的正文；整段完全等于推理时丢弃。
func ccReasoningDupFlush[T any](g *ccReasoningDuplicateGuard, emit func(string) []T) []T {
	switch g.mode {
	// FORK-ANCHOR: cc-reasoning-dup-guard-equal-no-leak（二开：Equal/EqualHold 收尾丢弃已判重复缓冲时一并清空前缀记录）
	case ccDuplicateEqual, ccDuplicateEqualHold:
		g.content.Reset()
		g.matchedLen = 0
		g.mode = ccDuplicatePass
		return nil
	case ccDuplicateHolding, ccDuplicateInitial:
		if g.content.Len() == 0 {
			g.mode = ccDuplicatePass
			return nil
		}
		held := g.content.String()
		g.content.Reset()
		g.mode = ccDuplicatePass
		// FORK-ANCHOR: cc-reasoning-dup-guard-equal-no-leak（二开：Holding 阶段若已确认过 Equal 前缀，收尾放行时同样剥掉）
		if g.matchedLen > 0 {
			reason := g.reasoning.String()
			if len(held) >= g.matchedLen && len(reason) >= g.matchedLen && held[:g.matchedLen] == reason[:g.matchedLen] {
				held = held[g.matchedLen:]
			}
			g.matchedLen = 0
		}
		if held == "" {
			return nil
		}
		return emit(held)
	default:
		return nil
	}
}

func (g *ccReasoningDuplicateGuard) feed(state *ChatCompletionsToAnthropicStreamState, text string) []AnthropicStreamEvent {
	return ccReasoningDupFeed(g, text, func(s string) []AnthropicStreamEvent {
		return state.ccGuardEmitSpans(state.textGuard.feed(s))
	})
}

// flush 在流结束或工具调用前释放比较中的正文；整段完全等于推理时丢弃。
func (g *ccReasoningDuplicateGuard) flush(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	return ccReasoningDupFlush(g, func(s string) []AnthropicStreamEvent {
		return state.ccGuardEmitSpans(state.textGuard.feed(s))
	})
}

// ccSplitThinkingTagsFromText 是非流式路径复用的同一套解析规则：
// 返回去掉标签包装后的可见文本，以及被搬出的思考片段。
func ccSplitThinkingTagsFromText(text string) (string, []string) {
	if text == "" {
		return "", nil
	}
	var guard ccTextGuard
	spans := append(guard.feed(text), guard.finish()...)
	var visible strings.Builder
	var leaked []string
	for _, span := range spans {
		switch span.Kind {
		case ccTextSpanText:
			_, _ = visible.WriteString(span.Text)
		case ccTextSpanThinking:
			if span.Text != "" {
				leaked = append(leaked, span.Text)
			}
		}
	}
	return visible.String(), leaked
}
