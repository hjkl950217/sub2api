//go:build unit

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func r5StrPtr(s string) *string { return &s }

func r5ChunkJSON(t *testing.T, delta map[string]any, finish any) string {
	t.Helper()
	choice := map[string]any{"index": 0, "delta": delta}
	if finish != nil {
		choice["finish_reason"] = finish
	}
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl_r5",
		"object":  "chat.completion.chunk",
		"model":   "deepseek-v4",
		"choices": []any{choice},
	})
	require.NoError(t, err)
	return string(raw)
}

func r5Collect(t *testing.T, chunks ...string) []AnthropicStreamEvent {
	t.Helper()
	state := NewChatCompletionsToAnthropicStreamState("deepseek-v4")
	var events []AnthropicStreamEvent
	for _, payload := range chunks {
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events = append(events, ChatCompletionsChunkToAnthropicEvents(&chunk, state)...)
	}
	events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)
	return events
}

type r5StreamResult struct {
	text       string
	thinking   string
	signatures []string
	toolUses   int
	textBlocks int
	thinkBlock int
}

func r5Summarize(t *testing.T, events []AnthropicStreamEvent) r5StreamResult {
	t.Helper()
	var out r5StreamResult
	for _, ev := range events {
		if ev.Type == "content_block_delta" && ev.Delta != nil {
			switch ev.Delta.Type {
			case "text_delta":
				out.text += ev.Delta.Text
			case "thinking_delta":
				out.thinking += ev.Delta.Thinking
			case "signature_delta":
				out.signatures = append(out.signatures, ev.Delta.Signature)
			}
		}
		if ev.Type == "content_block_start" && ev.ContentBlock != nil {
			switch ev.ContentBlock.Type {
			case "tool_use":
				out.toolUses++
			case "text":
				out.textBlocks++
			case "thinking":
				out.thinkBlock++
			}
		}
	}
	return out
}

func r5RunSplit(t *testing.T, text string, splitAt int) r5StreamResult {
	t.Helper()
	runes := []rune(text)
	if splitAt < 0 || splitAt > len(runes) {
		splitAt = len(runes)
	}
	var chunks []string
	if splitAt == 0 {
		chunks = []string{r5ChunkJSON(t, map[string]any{"content": text}, nil)}
	} else if splitAt >= len(runes) {
		for _, r := range runes {
			chunks = append(chunks, r5ChunkJSON(t, map[string]any{"content": string(r)}, nil))
		}
	} else {
		chunks = []string{
			r5ChunkJSON(t, map[string]any{"content": string(runes[:splitAt])}, nil),
			r5ChunkJSON(t, map[string]any{"content": string(runes[splitAt:])}, nil),
		}
	}
	chunks = append(chunks, r5ChunkJSON(t, map[string]any{}, "stop"))
	events := r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	return r5Summarize(t, events)
}

func TestRound5TagGuardNormalTextUntouched(t *testing.T) {
	for _, text := range []string{
		"hello <thinking>x</thinking>",
		"normal answer",
		"```xml\n<thinking>example</thinking>\n```",
	} {
		for _, splitAt := range []int{0, 1, 3, len([]rune(text))} {
			r := r5RunSplit(t, text, splitAt)
			require.Equal(t, text, r.text, "splitAt=%d", splitAt)
			require.Empty(t, r.thinking, "splitAt=%d", splitAt)
		}
	}
}

func TestRound5TagGuardLeakedBlockAndAnswer(t *testing.T) {
	text := "<thinking>ABC</thinking>answer"
	for splitAt := 1; splitAt < len([]rune(text)); splitAt++ {
		r := r5RunSplit(t, text, splitAt)
		require.Equal(t, "answer", r.text, "splitAt=%d", splitAt)
		require.Equal(t, "ABC", r.thinking, "splitAt=%d", splitAt)
		require.Equal(t, []string{ccAnthropicBridgeSyntheticThinkingSignature}, r.signatures, "splitAt=%d", splitAt)
		require.NotContains(t, r.text, "<thinking>")
	}
	// 1 字节/Rune 逐片
	r := r5RunSplit(t, text, len([]rune(text)))
	require.Equal(t, "answer", r.text)
	require.Equal(t, "ABC", r.thinking)
	require.Equal(t, []string{ccAnthropicBridgeSyntheticThinkingSignature}, r.signatures)
}

func TestRound5TagGuardMultipleBlocksAndAliases(t *testing.T) {
	r := r5RunSplit(t, "\n  <THINKING>first</THINKING><analysis>second</analysis>tail", 0)
	require.Equal(t, "tail", r.text)
	require.Equal(t, "firstsecond", r.thinking)
	require.Equal(t, []string{ccAnthropicBridgeSyntheticThinkingSignature}, r.signatures)

	r = r5RunSplit(t, "<think type=\"x\">no</think", 0) // 带属性的非法标签不当作思考，保持原文
	require.Equal(t, "<think type=\"x\">no</think", r.text)
	require.Empty(t, r.thinking)

	r = r5RunSplit(t, "  <reasoning>r</reasoning>ok", 0)
	require.Equal(t, "ok", r.text)
	require.Equal(t, "r", r.thinking)
}

func TestRound5TagGuardUnclosedAndLeadingWhitespace(t *testing.T) {
	r := r5RunSplit(t, "\n\t <thinking>unclosed text", 0)
	require.Equal(t, "", r.text)
	require.Equal(t, "unclosed text", r.thinking)
	require.Equal(t, []string{ccAnthropicBridgeSyntheticThinkingSignature}, r.signatures)

	r = r5RunSplit(t, "  plain <thinking>not leading</thinking>", 0)
	require.Equal(t, "  plain <thinking>not leading</thinking>", r.text)
	require.Empty(t, r.thinking)
}

func TestRound5TagGuardCodeFenceAndInline(t *testing.T) {
	text := "<thinking>hidden</thinking>\n```xml\n<thinking>code</thinking>\n```\ninline `<analysis>keep</analysis>` done"
	r := r5RunSplit(t, text, 0)
	require.Equal(t, "hidden", r.thinking)
	require.Contains(t, r.text, "<thinking>code</thinking>")
	require.Contains(t, r.text, "<analysis>keep</analysis>")
	require.NotContains(t, r.text, "<thinking>hidden</thinking>")
	require.Contains(t, r.text, "done")
}

func TestRound5TagGuardToolCall(t *testing.T) {
	chunks := []string{
		r5ChunkJSON(t, map[string]any{"reasoning_content": "plan"}, nil),
		r5ChunkJSON(t, map[string]any{"content": "<thinking>ABC</thinking>"}, nil),
		`{"id":"chatcmpl_r5","object":"chat.completion.chunk","model":"deepseek-v4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"t1","arguments":"{}"}}]}}]}`,
		r5ChunkJSON(t, map[string]any{}, "tool_calls"),
	}
	events := r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r := r5Summarize(t, events)
	require.Equal(t, "", r.text)
	require.Equal(t, "planABC", r.thinking)
	require.Equal(t, 1, r.toolUses)
	require.NotEmpty(t, r.signatures)
}

// finish() 收尾后必须回到 Deciding 态：首个文本块是普通正文时 mode 会置为
// Inactive，若不重置，后续新文本块首行的思考标签会被当普通文本放行泄露。
func TestRound5TagGuardFinishResetsToDeciding(t *testing.T) {
	var g ccTextGuard
	first := append(g.feed("hello"), g.finish()...)
	var firstText strings.Builder
	for _, span := range first {
		require.Equal(t, ccTextSpanText, span.Kind)
		_, _ = firstText.WriteString(span.Text)
	}
	require.Equal(t, "hello", firstText.String())

	// 首块普通正文已把 mode 判成 Inactive；finish 后的新文本块首行标签仍须被拦截。
	spans := append(g.feed("<thinking>secret</thinking>answer"), g.finish()...)
	var think, text strings.Builder
	for _, span := range spans {
		require.NotContains(t, span.Text, "<thinking>")
		switch span.Kind {
		case ccTextSpanThinking:
			_, _ = think.WriteString(span.Text)
		case ccTextSpanText:
			_, _ = text.WriteString(span.Text)
		}
	}
	require.Contains(t, think.String(), "secret")
	require.Contains(t, text.String(), "answer")
}

// 端到端：工具调用之后新来的以思考标签开头的文本块仍须被守卫拦截，
// 标签与思考内容不得进入可见正文。
func TestRound5TagGuardToolCallThenTaggedText(t *testing.T) {
	chunks := []string{
		r5ChunkJSON(t, map[string]any{"content": "hello"}, nil),
		`{"id":"chatcmpl_r5","object":"chat.completion.chunk","model":"deepseek-v4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"t1","arguments":"{}"}}]}}]}`,
		r5ChunkJSON(t, map[string]any{}, "tool_calls"),
		r5ChunkJSON(t, map[string]any{"content": "<thinking>secret</thinking>answer"}, nil),
		r5ChunkJSON(t, map[string]any{}, "stop"),
	}
	events := r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r := r5Summarize(t, events)
	require.Equal(t, "helloanswer", r.text)
	require.NotContains(t, r.text, "<thinking>")
	require.Equal(t, "secret", r.thinking)
	require.Equal(t, 1, r.toolUses)
}

// FORK-ANCHOR: cc-anthropic-bridge-tag-guard-thinking-after-text-test（二开：text 块之后
// 守卫新识别出的 thinking 片段降级并入 text，不再新开 thinking 块）
func TestRound5TagGuardThinkingAfterTextDowngraded(t *testing.T) {
	state := NewChatCompletionsToAnthropicStreamState("deepseek-v4")
	// message_start 必须先于任何 content_block_start（生命周期断言要求）。
	events := append([]AnthropicStreamEvent{}, ensureCCAnthropicMessageStart(state)...)
	events = append(events, state.ccGuardEmitSpans([]ccTextSpan{
		{Kind: ccTextSpanText, Text: "answer"},
		{Kind: ccTextSpanThinking, Text: "secret"},
	})...)
	events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r := r5Summarize(t, events)
	require.Equal(t, 1, r.textBlocks, "只允许一个 text 块: %v", r)
	require.Equal(t, "answersecret", r.text)
	require.Empty(t, r.thinking)
	require.Equal(t, 0, r.thinkBlock, "不得出现 thinking 块")
	for _, ev := range events {
		if ev.Type == "content_block_start" && ev.ContentBlock != nil {
			require.NotEqual(t, "thinking", ev.ContentBlock.Type)
		}
	}
}

func TestRound5TagGuardNonStream(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_r5",
		Model: "deepseek-v4",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role:             "assistant",
				ReasoningContent: "plan",
				Content:          json.RawMessage(`"<thinking>ABC</thinking>answer"`),
			},
			FinishReason: "stop",
		}},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "deepseek-v4")
	var visible, thinking string
	sigs := 0
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			visible += b.Text
		case "thinking":
			thinking += b.Thinking
			if b.Signature == ccAnthropicBridgeSyntheticThinkingSignature {
				sigs++
			}
		}
	}
	require.Equal(t, "answer", visible)
	require.Contains(t, thinking, "plan")
	require.Contains(t, thinking, "ABC")
	require.Equal(t, 2, sigs)

	// 非流式：不以标签开头时保持原文
	plain := chatMessageToAnthropicBlocks(ChatMessage{
		Role:    "assistant",
		Content: json.RawMessage(`"hello <thinking>x</thinking>"`),
	})
	require.Len(t, plain, 1)
	require.Equal(t, "text", plain[0].Type)
	require.Equal(t, "hello <thinking>x</thinking>", plain[0].Text)
}

// 确保流式与非流式对同一异常正文得到相同的可见文本和思考内容。
func TestRound5TagGuardStreamNonStreamParity(t *testing.T) {
	text := "<thinking>ABC</thinking>answer"
	chunks := []string{
		r5ChunkJSON(t, map[string]any{"content": "<think"}, nil),
		r5ChunkJSON(t, map[string]any{"content": "ing>ABC</thinking>answer"}, nil),
	}
	events := r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r := r5Summarize(t, events)
	visible, leaked := ccSplitThinkingTagsFromText(text)
	require.Equal(t, r.text, visible)
	require.Equal(t, r.thinking, strings.Join(leaked, ""))
}

func TestRound5DuplicateReasoningStream(t *testing.T) {
	chunks := []string{
		r5ChunkJSON(t, map[string]any{"reasoning_content": "step1 "}, nil),
		r5ChunkJSON(t, map[string]any{"reasoning_content": "step2"}, nil),
		r5ChunkJSON(t, map[string]any{"content": "step1 step2"}, nil),
		r5ChunkJSON(t, map[string]any{}, "stop"),
	}
	events := r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r := r5Summarize(t, events)
	require.Equal(t, "", r.text)
	require.Equal(t, "step1 step2", r.thinking)
	require.Equal(t, 0, r.textBlocks)
	require.Equal(t, []string{ccAnthropicBridgeSyntheticThinkingSignature}, r.signatures)

	// 相同前缀但只要正文多出字符或中途不同，就必须按普通正文放行。
	chunks = []string{
		r5ChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
		r5ChunkJSON(t, map[string]any{"content": "step1 "}, nil),
		r5ChunkJSON(t, map[string]any{"content": "step2!"}, nil),
		r5ChunkJSON(t, map[string]any{}, "stop"),
	}
	events = r5Collect(t, chunks...)
	assertStrictAnthropicBlockLifecycle(t, events)
	r = r5Summarize(t, events)
	require.Equal(t, "step1 step2!", r.text)
	require.Equal(t, "step1 step2", r.thinking)

	// 流结束时只重复了一部分前缀，不当作整段复制，仍按正文放行。
	chunks = []string{
		r5ChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
		r5ChunkJSON(t, map[string]any{"content": "step1"}, nil),
		r5ChunkJSON(t, map[string]any{}, "stop"),
	}
	r = r5Summarize(t, r5Collect(t, chunks...))
	require.Equal(t, "step1", r.text)
	require.Equal(t, "step1 step2", r.thinking)
}

func TestRound5DuplicateReasoningNonStream(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_r5_dup",
		Model: "deepseek-v4",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role:             "assistant",
				ReasoningContent: "whole thought",
				Content:          json.RawMessage(`"whole thought"`),
			},
			FinishReason: "stop",
		}},
	}
	out := ChatCompletionsResponseToAnthropic(resp, "deepseek-v4")
	var visible, thinking string
	for _, b := range out.Content {
		if b.Type == "text" {
			visible += b.Text
		}
		if b.Type == "thinking" {
			thinking += b.Thinking
		}
	}
	require.Equal(t, "", visible)
	require.Equal(t, "whole thought", thinking)
}
