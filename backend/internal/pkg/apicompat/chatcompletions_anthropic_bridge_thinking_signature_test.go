// FORK: CC 直桥出站 anthropic 的空 thinking 签名补合成签名用例。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsResponseToAnthropic_SyntheticThinkingSignatureBackfill(t *testing.T) {
	t.Run("empty signature filled with synthetic value", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			ID:    "chatcmpl_sig_backfill",
			Model: "deepseek-v4",
			Choices: []ChatChoice{{
				Index: 0,
				Message: ChatMessage{
					Role:             "assistant",
					ReasoningContent: "plan first",
					Content:          json.RawMessage(`"answer"`),
				},
				FinishReason: "stop",
			}},
		}

		out := ChatCompletionsResponseToAnthropic(resp, "claude-sonnet-4-20250514")
		require.Len(t, out.Content, 2)
		require.Equal(t, "thinking", out.Content[0].Type)
		require.Equal(t, "plan first", out.Content[0].Thinking)
		require.Equal(t, ccAnthropicBridgeSyntheticThinkingSignature, out.Content[0].Signature)
		require.Equal(t, "sub2api-native-thought-v1", out.Content[0].Signature)

		raw, err := json.Marshal(out)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"signature":"`+ccAnthropicBridgeSyntheticThinkingSignature+`"`)
	})

	t.Run("no reasoning produces no thinking block", func(t *testing.T) {
		resp := &ChatCompletionsResponse{
			ID:    "chatcmpl_sig_none",
			Model: "deepseek-v4",
			Choices: []ChatChoice{{
				Index:        0,
				Message:      ChatMessage{Role: "assistant", Content: json.RawMessage(`"answer"`)},
				FinishReason: "stop",
			}},
		}

		out := ChatCompletionsResponseToAnthropic(resp, "claude-sonnet-4-20250514")
		require.Len(t, out.Content, 1)
		require.Equal(t, "text", out.Content[0].Type)
	})

	t.Run("existing signature is preserved", func(t *testing.T) {
		require.Equal(t, "real-sig", ccAnthropicThinkingSignature("real-sig", "plan first"))
	})

	t.Run("empty thinking text is not signed", func(t *testing.T) {
		require.Equal(t, "", ccAnthropicThinkingSignature("", ""))
		require.Equal(t, "", ccAnthropicThinkingSignature("", "   \n"))

		blocks := chatMessageToAnthropicBlocks(ChatMessage{
			Role:             "assistant",
			ReasoningContent: "   \n",
			Content:          json.RawMessage(`"answer"`),
		})
		require.Len(t, blocks, 2)
		require.Equal(t, "thinking", blocks[0].Type)
		require.Equal(t, "", blocks[0].Signature, "空正文 thinking 块不得补签")
	})
}

func TestChatCompletionsChunkToAnthropicEvents_SyntheticThinkingSignatureBackfill(t *testing.T) {
	signatureDeltas := func(events []AnthropicStreamEvent) []AnthropicStreamEvent {
		var out []AnthropicStreamEvent
		for _, event := range events {
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "signature_delta" {
				out = append(out, event)
			}
		}
		return out
	}

	t.Run("unsigned thinking block emits signature_delta before stop", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking..."}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})

		assertStrictAnthropicBlockLifecycle(t, events)

		sigs := signatureDeltas(events)
		require.Len(t, sigs, 1)
		require.Equal(t, ccAnthropicBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)
		require.NotNil(t, sigs[0].Index)
		require.Equal(t, 0, *sigs[0].Index)

		sigPos, stopPos := -1, -1
		for i, event := range events {
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "signature_delta" {
				sigPos = i
			}
			if event.Type == "content_block_stop" && event.Index != nil && *event.Index == 0 {
				stopPos = i
			}
		}
		require.NotEqual(t, -1, sigPos)
		require.NotEqual(t, -1, stopPos)
		require.Less(t, sigPos, stopPos, "signature_delta must precede thinking block stop")

		sse, err := ResponsesAnthropicEventToSSE(sigs[0])
		require.NoError(t, err)
		require.Contains(t, sse, `"type":"signature_delta"`)
		require.Contains(t, sse, `"signature":"`+ccAnthropicBridgeSyntheticThinkingSignature+`"`)
	})

	t.Run("reasoning-only stream backfills on finalize", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking only"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})

		assertStrictAnthropicBlockLifecycle(t, events)

		sigs := signatureDeltas(events)
		require.Len(t, sigs, 1)
		require.Equal(t, ccAnthropicBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)

		sigPos, stopPos := -1, -1
		for i, event := range events {
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "signature_delta" {
				sigPos = i
			}
			if event.Type == "content_block_stop" {
				stopPos = i
			}
		}
		require.Less(t, sigPos, stopPos, "finalize must emit signature_delta before content_block_stop")
	})

	t.Run("existing signature is not overwritten", func(t *testing.T) {
		state := NewChatCompletionsToAnthropicStreamState("deepseek-v4")
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(
			`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking..."}}]}`), &chunk))
		events := ChatCompletionsChunkToAnthropicEvents(&chunk, state)

		// 模拟上游已在本块发送过真签名。
		realSigEvents := ccAnthropicDelta(state, &AnthropicDelta{
			Type:      "signature_delta",
			Signature: "real-sig",
		})
		require.True(t, state.currentThinkingSigned)
		events = append(events, realSigEvents...)

		var contentChunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(
			`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`), &contentChunk))
		events = append(events, ChatCompletionsChunkToAnthropicEvents(&contentChunk, state)...)
		events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)

		assertStrictAnthropicBlockLifecycle(t, events)

		sigs := signatureDeltas(events)
		require.Len(t, sigs, 1)
		require.Equal(t, "real-sig", sigs[0].Delta.Signature)
		require.NotEqual(t, ccAnthropicBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)
	})

	t.Run("empty thinking block is not signed", func(t *testing.T) {
		state := NewChatCompletionsToAnthropicStreamState("deepseek-v4")
		var events []AnthropicStreamEvent
		events = append(events, ensureCCAnthropicThinkingBlock(state)...)
		events = append(events, closeCCAnthropicBlock(state)...)
		require.Empty(t, signatureDeltas(events), "空正文 thinking 块不得补签")
	})

	t.Run("whitespace-only thinking block is not signed", func(t *testing.T) {
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"   "}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})
		require.Empty(t, signatureDeltas(events), "空白正文 thinking 块不得补签")
	})

	t.Run("late reasoning after text is dropped", func(t *testing.T) {
		// FORK-ANCHOR: cc-anthropic-bridge-late-reasoning-drop-test（二开：text 之后的 late reasoning 丢弃，只保留首个 thinking 块）
		events := collectAnthropicStreamEvents(t, []string{
			`{"choices":[{"index":0,"delta":{"reasoning_content":"first"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"mid"}}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":"second"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"tail"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		})

		assertStrictAnthropicBlockLifecycle(t, events)

		// 仅首个 thinking 块（index 0）被补签；late reasoning 不产出第二个 thinking 块。
		sigs := signatureDeltas(events)
		require.Len(t, sigs, 1)
		require.Equal(t, 0, *sigs[0].Index)
		require.Equal(t, ccAnthropicBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature)

		var blockTypes []string
		var text string
		for _, event := range events {
			if event.Type == "content_block_start" && event.ContentBlock != nil {
				blockTypes = append(blockTypes, event.ContentBlock.Type)
			}
			if event.Type == "content_block_delta" && event.Delta != nil && event.Delta.Type == "text_delta" {
				text += event.Delta.Text
			}
		}
		require.Equal(t, []string{"thinking", "text"}, blockTypes)
		require.Equal(t, "midtail", text)
	})
}
