//go:build unit

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func tgcrChunkJSON(t *testing.T, index int, delta map[string]any, finish any) string {
	t.Helper()
	choice := map[string]any{"index": index, "delta": delta}
	if finish != nil {
		choice["finish_reason"] = finish
	}
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl_tgcr",
		"object":  "chat.completion.chunk",
		"model":   "deepseek-v4",
		"choices": []any{choice},
	})
	require.NoError(t, err)
	return string(raw)
}

func tgcrCollect(t *testing.T, chunks ...string) []ResponsesStreamEvent {
	t.Helper()
	state := NewChatCompletionsToResponsesStreamState("deepseek-v4")
	var events []ResponsesStreamEvent
	for _, payload := range chunks {
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events = append(events, ChatCompletionsChunkToResponsesEvents(&chunk, state)...)
	}
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	return events
}

func tgcrTextDeltas(events []ResponsesStreamEvent) []string {
	var out []string
	for _, evt := range events {
		if evt.Type == "response.output_text.delta" {
			out = append(out, evt.Delta)
		}
	}
	return out
}

func tgcrReasoningDeltas(events []ResponsesStreamEvent) []string {
	var out []string
	for _, evt := range events {
		if evt.Type == "response.reasoning_summary_text.delta" {
			out = append(out, evt.Delta)
		}
	}
	return out
}

func tgcrCompleted(t *testing.T, events []ResponsesStreamEvent) *ResponsesResponse {
	t.Helper()
	for _, evt := range events {
		if evt.Type == "response.completed" {
			require.NotNil(t, evt.Response)
			return evt.Response
		}
	}
	t.Fatal("response.completed missing")
	return nil
}

// 非流式：整段正文被一个思考标签包住时，内容进 reasoning，message 的可见正文为空。
func TestTagGuardChatToRespNonStreamWholeTag(t *testing.T) {
	resp := &ChatCompletionsResponse{Choices: []ChatChoice{{
		Index:   0,
		Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"<thinking>private plan</thinking>"`)},
	}}}
	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4", nil, nil, false, nil)

	// 二开：标签外没有可见正文时不再合成空 message 项，只保留 reasoning。
	require.Len(t, out.Output, 1)
	require.Equal(t, "reasoning", out.Output[0].Type)
	require.Equal(t, "summary_text", out.Output[0].Summary[0].Type)
	require.Equal(t, "private plan", out.Output[0].Summary[0].Text)
}

// 非流式：标签后跟正文时，reasoning 项排在 message 项之前，可见正文只留标签外的部分。
func TestTagGuardChatToRespNonStreamTagThenBody(t *testing.T) {
	resp := &ChatCompletionsResponse{Choices: []ChatChoice{{
		Index:   0,
		Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"<analysis>check</analysis>final answer"`)},
	}}}
	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4", nil, nil, false, nil)

	require.Len(t, out.Output, 2)
	require.Equal(t, "reasoning", out.Output[0].Type)
	require.Equal(t, "check", out.Output[0].Summary[0].Text)
	require.Equal(t, "message", out.Output[1].Type)
	require.Equal(t, "final answer", out.Output[1].Content[0].Text)
}

// 非流式：标签不在正文开头时不做任何拆分，原文原样保留。
func TestTagGuardChatToRespNonStreamPlainTextUnchanged(t *testing.T) {
	content := "plain answer with <thinking>inline example</thinking> kept"
	resp := &ChatCompletionsResponse{Choices: []ChatChoice{{
		Index:   0,
		Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"` + content + `"`)},
	}}}
	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4", nil, nil, false, nil)

	require.Len(t, out.Output, 1)
	require.Equal(t, "message", out.Output[0].Type)
	require.Equal(t, content, out.Output[0].Content[0].Text)
}

// 流式：逐 rune 分片时标签仍被正确识别，思考走 reasoning 摘要增量，正文走 output_text。
func TestTagGuardChatToRespStreamSplitPerRune(t *testing.T) {
	text := "<thinking>alpha</thinking>beta"
	var chunks []string
	for _, r := range []rune(text) {
		chunks = append(chunks, tgcrChunkJSON(t, 0, map[string]any{"content": string(r)}, nil))
	}
	chunks = append(chunks, tgcrChunkJSON(t, 0, map[string]any{}, "stop"))
	events := tgcrCollect(t, chunks...)

	require.Equal(t, "alpha", strings.Join(tgcrReasoningDeltas(events), ""))
	require.Equal(t, "beta", strings.Join(tgcrTextDeltas(events), ""))

	open := map[int]string{}
	for _, evt := range events {
		switch evt.Type {
		case "response.output_item.added":
			require.NotNil(t, evt.Item)
			open[evt.OutputIndex] = evt.Item.Type
		case "response.reasoning_summary_text.delta":
			require.Equal(t, "reasoning", open[evt.OutputIndex], "reasoning delta before its item was opened")
			require.NotEmpty(t, evt.ItemID)
			require.Equal(t, 0, evt.SummaryIndex)
		case "response.output_text.delta":
			require.Equal(t, "message", open[evt.OutputIndex], "text delta before its item was opened")
			require.NotContains(t, evt.Delta, "alpha")
		}
	}

	completed := tgcrCompleted(t, events)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, "alpha", completed.Output[0].Summary[0].Text)
	require.Equal(t, "message", completed.Output[1].Type)
	require.Equal(t, "beta", completed.Output[1].Content[0].Text)
}

// 流式：标签块和后续正文分在不同 chunk 时，reasoning 项先关闭，正文再开 message 项。
func TestTagGuardChatToRespStreamTagThenBody(t *testing.T) {
	events := tgcrCollect(t,
		tgcrChunkJSON(t, 0, map[string]any{"content": "<reasoning>plan</reasoning>"}, nil),
		tgcrChunkJSON(t, 0, map[string]any{"content": "\n\nfinal answer"}, nil),
		tgcrChunkJSON(t, 0, map[string]any{}, "stop"),
	)

	require.Equal(t, "plan", strings.Join(tgcrReasoningDeltas(events), ""))
	require.Equal(t, "\n\nfinal answer", strings.Join(tgcrTextDeltas(events), ""))

	var sawReasoningDoneBeforeText bool
	reasoningDone := false
	for _, evt := range events {
		switch evt.Type {
		case "response.output_item.done":
			if evt.Item != nil && evt.Item.Type == "reasoning" {
				reasoningDone = true
			}
		case "response.output_text.delta":
			sawReasoningDoneBeforeText = reasoningDone
		}
	}
	require.True(t, sawReasoningDoneBeforeText, "reasoning item must be closed before visible text starts")

	completed := tgcrCompleted(t, events)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "plan", completed.Output[0].Summary[0].Text)
	require.Equal(t, "\n\nfinal answer", completed.Output[1].Content[0].Text)
}

// 流式：未闭合标签的残留缓冲在收尾时 flush，内容仍归 reasoning，不进入可见正文。
func TestTagGuardChatToRespStreamFinishFlushesPending(t *testing.T) {
	events := tgcrCollect(t,
		tgcrChunkJSON(t, 0, map[string]any{"content": "<thinking>abc</thi"}, nil),
		tgcrChunkJSON(t, 0, map[string]any{}, "stop"),
	)

	require.Equal(t, "abc</thi", strings.Join(tgcrReasoningDeltas(events), ""))
	require.Empty(t, tgcrTextDeltas(events))

	completed := tgcrCompleted(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, "abc</thi", completed.Output[0].Summary[0].Text)
}

// 流式：同一 chunk 带多个候选时只取 index 0，其余候选的正文和推理都不进入响应。
func TestTagGuardChatToRespStreamChoiceZeroOnly(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("deepseek-v4")
	raw, err := json.Marshal(map[string]any{
		"id":     "chatcmpl_tgcr_multi",
		"object": "chat.completion.chunk",
		"model":  "deepseek-v4",
		"choices": []any{
			map[string]any{"index": 0, "delta": map[string]any{"content": "hello"}},
			map[string]any{"index": 1, "delta": map[string]any{
				"content":           "SECRET",
				"reasoning_content": "hidden plan",
			}},
		},
	})
	require.NoError(t, err)
	var chunk ChatCompletionsChunk
	require.NoError(t, json.Unmarshal(raw, &chunk))
	events := ChatCompletionsChunkToResponsesEvents(&chunk, state)

	var finish string = "stop"
	events = append(events, ChatCompletionsChunkToResponsesEvents(&ChatCompletionsChunk{
		Choices: []ChatChunkChoice{{Index: 0, Delta: ChatDelta{}, FinishReason: &finish}},
	}, state)...)
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	require.Equal(t, []string{"hello"}, tgcrTextDeltas(events))
	require.Empty(t, tgcrReasoningDeltas(events))

	completed := tgcrCompleted(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "message", completed.Output[0].Type)
	require.Equal(t, "hello", completed.Output[0].Content[0].Text)
}
