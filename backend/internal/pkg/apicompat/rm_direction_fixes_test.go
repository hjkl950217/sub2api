//go:build unit

// FORK: R→M 方向第 2 轮修复回归用例（NativeAnthropicTarget 采样裁剪、messages 空/首条 user 不变量、
// stop_sequences trim/去重/截断、终态守卫与 response.created 兜底、文本块懒开不留空 message、
// text/* 文档源改 source.type=text、user 纯空白文本块丢弃）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func floatPtr(v float64) *float64 { return &v }

// R→M#6：NativeAnthropicTarget 下 temperature/top_p 裁剪到 [0,1]；默认路径保留原值。
func TestRMNativeSamplingClampedToUnitInterval(t *testing.T) {
	makeReq := func() *ResponsesRequest {
		return &ResponsesRequest{
			Model:       "claude-sonnet-4-6",
			Input:       json.RawMessage(`[{"role":"user","content":"hi"}]`),
			Temperature: floatPtr(1.7),
			TopP:        floatPtr(1.5),
		}
	}
	native, err := ResponsesToAnthropicRequestWithOptions(makeReq(), ResponsesAnthropicOptions{NativeAnthropicTarget: true})
	require.NoError(t, err)
	require.NotNil(t, native.Temperature)
	require.Equal(t, float64(1), *native.Temperature)
	require.NotNil(t, native.TopP)
	require.Equal(t, float64(1), *native.TopP)

	def, err := ResponsesToAnthropicRequestWithOptions(makeReq(), ResponsesAnthropicOptions{})
	require.NoError(t, err)
	require.Equal(t, 1.7, *def.Temperature)
	require.Equal(t, 1.5, *def.TopP)
}

// R→M#7：NativeAnthropicTarget 下首条为 assistant 时前置 user 占位、空 input 合成占位；
// 默认（Gemini/Antigravity）路径两者都不做，保持既有结构。
func TestRMMessagesInvariants(t *testing.T) {
	assistantFirst := &ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"type":"message","role":"assistant","content":"prior"},{"type":"message","role":"user","content":"next"}]`),
	}
	out, err := ResponsesToAnthropicRequestWithOptions(assistantFirst, ResponsesAnthropicOptions{NativeAnthropicTarget: true})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(out.Messages), 2)
	require.Equal(t, "user", out.Messages[0].Role)

	// 默认路径不前置占位：首条仍是 assistant，不改变 Gemini/Antigravity 请求结构。
	defaultPrepend, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"type":"message","role":"assistant","content":"prior"},{"type":"message","role":"user","content":"next"}]`),
	})
	require.NoError(t, err)
	require.Len(t, defaultPrepend.Messages, 2)
	require.Equal(t, "assistant", defaultPrepend.Messages[0].Role)

	empty := &ResponsesRequest{Model: "claude-sonnet-4-6", Input: json.RawMessage(`[]`)}
	nativeOut, err := ResponsesToAnthropicRequestWithOptions(empty, ResponsesAnthropicOptions{NativeAnthropicTarget: true})
	require.NoError(t, err)
	require.Len(t, nativeOut.Messages, 1)
	require.Equal(t, "user", nativeOut.Messages[0].Role)

	// 默认（Gemini/Antigravity）路径保留「空 messages」既有行为。
	defaultOut, err := ResponsesToAnthropicRequest(empty)
	require.NoError(t, err)
	require.Empty(t, defaultOut.Messages)
}

// R→M#12：列表分支 trim、去重并截断到 4 条；单值分支同样 trim。
func TestRMBStopSequencesTrimDedupCap(t *testing.T) {
	require.Equal(t, []string{"END"}, responsesStopToAnthropicStopSeqs(json.RawMessage(`"  END  "`)))

	got := responsesStopToAnthropicStopSeqs(json.RawMessage(`[" a ","a","b","","  ","c","d","e"]`))
	require.Equal(t, []string{"a", "b", "c", "d"}, got)

	capped := responsesStopToAnthropicStopSeqs(json.RawMessage(`["s1","s2","s3","s4","s5","s6"]`))
	require.Equal(t, []string{"s1", "s2", "s3", "s4"}, capped)
}

// R→M#9：终态之后的上游事件被抑制；缺 message_start 时先补 response.created 且 id 非空。
func TestRMStreamTerminalGuardAndCreatedFallback(t *testing.T) {
	idx := 0
	state := NewAnthropicEventToResponsesState()
	state.Model = "claude-sonnet-4-5"

	// 没发 message_start 直接来 content_block_start：首个事件必须是 response.created 且 id 非空。
	first := AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:         "content_block_start",
		Index:        &idx,
		ContentBlock: &AnthropicContentBlock{Type: "text", Text: ""},
	}, state)
	require.NotEmpty(t, first)
	require.Equal(t, "response.created", first[0].Type)
	require.NotEmpty(t, first[0].Response)
	require.NotEmpty(t, first[0].Response.ID)
	require.True(t, strings.HasPrefix(first[0].Response.ID, "resp_"))

	AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{Type: "text_delta", Text: "hi"},
	}, state)
	stopEvents := AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "message_stop"}, state)
	require.NotEmpty(t, stopEvents)
	state.CompletedSent = true

	for _, evt := range []*AnthropicStreamEvent{
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "text_delta", Text: "late"}},
		{Type: "message_stop"},
	} {
		require.Empty(t, AnthropicEventToResponsesEvents(evt, state), "终态之后不应再有事件: %s", evt.Type)
	}
}

// R→M#13：整块 <thinking>…</thinking> 的流式文本块不留下空 message 项。
func TestRMStreamWholeTagBlockLeavesNoEmptyMessage(t *testing.T) {
	idx := 0
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_tag", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{Type: "text"}},
	}
	for _, r := range "<thinking>secret</thinking>" {
		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_delta",
			Index: &idx,
			Delta: &AnthropicDelta{Type: "text_delta", Text: string(r)},
		})
	}
	events = append(events,
		AnthropicStreamEvent{Type: "content_block_stop", Index: &idx},
		AnthropicStreamEvent{Type: "message_stop"},
	)

	out := tagGuardAnthToRespCollectStream(events)
	completed := tagGuardAnthToRespCompleted(t, out)
	for _, item := range completed.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			require.NotEmpty(t, strings.TrimSpace(part.Text), "不得留下空 output_text 部分")
		}
	}
}

// R→M#14：text/* 文档改用 source.type=text；非文本类型仍是 base64。
func TestRMDocumentTextSourceType(t *testing.T) {
	textDoc := dataURIToAnthropicFileSource("data:text/plain;base64,aGk=")
	require.NotNil(t, textDoc)
	require.Equal(t, "text", textDoc.Type)
	require.Equal(t, "text/plain", textDoc.MediaType)
	require.Equal(t, "hi", textDoc.Data, "source.type=text 的 data 必须是解码后的明文")

	pdf := dataURIToAnthropicFileSource("data:application/pdf;base64,JVBERi0=")
	require.NotNil(t, pdf)
	require.Equal(t, "base64", pdf.Type)
}

// R→M#scene-5：user 的纯空白 input_text 分片被丢弃，正常文本保留。
func TestRMUserBlankTextBlockDropped(t *testing.T) {
	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"role":"user","content":[{"type":"input_text","text":"   "},{"type":"input_text","text":"hi"}]}]`),
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	content := string(out.Messages[0].Content)
	require.Contains(t, content, `"text":"hi"`)
	require.NotContains(t, content, `"text":"   "`)

	onlyBlank, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"role":"user","content":[{"type":"input_text","text":"   "}]}]`),
	})
	require.NoError(t, err)
	require.Empty(t, onlyBlank.Messages)
}
