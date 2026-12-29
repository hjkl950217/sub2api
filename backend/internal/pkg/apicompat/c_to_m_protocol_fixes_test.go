// FORK: C→M 方向协议合规修复回归用例（原生 Anthropic 目标 effort 枚举门控、
// 零参数工具调用流式 arguments "{}"、图片 MIME 白名单、parallel_tool_calls、
// thinking.enabled 采样清理、ccTextGuard 按块重置、重复推理守卫 Equal/EqualHold、
// 非流式消息块顺序、终止块空 delta、content:null、空 tool_use/call_id 兜底）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------- helpers

func cmChunkJSON(t *testing.T, delta map[string]any, finish any) string {
	t.Helper()
	choice := map[string]any{"index": 0, "delta": delta}
	if finish != nil {
		choice["finish_reason"] = finish
	}
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl_cm",
		"object":  "chat.completion.chunk",
		"model":   "deepseek-v4",
		"choices": []any{choice},
	})
	require.NoError(t, err)
	return string(raw)
}

func cmCollectMToC(t *testing.T, payloads ...string) []AnthropicStreamEvent {
	t.Helper()
	state := NewChatCompletionsToAnthropicStreamState("deepseek-v4")
	var events []AnthropicStreamEvent
	for _, payload := range payloads {
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events = append(events, ChatCompletionsChunkToAnthropicEvents(&chunk, state)...)
	}
	events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)
	return events
}

func cmCollectCToR(t *testing.T, payloads ...string) []ResponsesStreamEvent {
	t.Helper()
	state := NewChatCompletionsToResponsesStreamState("deepseek-v4")
	var events []ResponsesStreamEvent
	for _, payload := range payloads {
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events = append(events, ChatCompletionsChunkToResponsesEvents(&chunk, state)...)
	}
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	return events
}

func cmSummarizeAnthropicStream(events []AnthropicStreamEvent) (text, thinking string) {
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil {
			switch evt.Delta.Type {
			case "text_delta":
				text += evt.Delta.Text
			case "thinking_delta":
				thinking += evt.Delta.Thinking
			}
		}
	}
	return text, thinking
}

func cmCollectAnthropicEvents(t *testing.T, events []AnthropicStreamEvent) []ResponsesStreamEvent {
	t.Helper()
	state := NewAnthropicEventToResponsesState()
	state.Model = "claude-sonnet-4-5"
	var out []ResponsesStreamEvent
	for i := range events {
		out = append(out, AnthropicEventToResponsesEvents(&events[i], state)...)
	}
	return out
}

func cmFeedAnthropicEvents(t *testing.T, events []AnthropicStreamEvent) ([]ResponsesStreamEvent, []ChatCompletionsChunk) {
	t.Helper()
	anthState := NewAnthropicEventToResponsesState()
	anthState.Model = "claude-sonnet-4-5"
	ccState := NewResponsesEventToChatState()
	ccState.Model = "claude-sonnet-4-5"
	var respEvents []ResponsesStreamEvent
	var chunks []ChatCompletionsChunk
	for i := range events {
		for _, re := range AnthropicEventToResponsesEvents(&events[i], anthState) {
			respEvents = append(respEvents, re)
			chunks = append(chunks, ResponsesEventToChatChunks(&re, ccState)...)
		}
	}
	return respEvents, chunks
}

// ---------------------------------------------------------------- C→M#1

func TestCMNativeEffortEnumGate(t *testing.T) {
	mk := func(effort string) *ResponsesRequest {
		return &ResponsesRequest{
			Model:     "claude-sonnet-4-6",
			Input:     json.RawMessage(`"hello"`),
			Reasoning: &ResponsesReasoning{Effort: effort},
		}
	}

	// 默认门控保持原行为（Gemini/Antigravity 兼容依赖 none/minimal 原值）。
	for _, effort := range []string{"none", "minimal"} {
		out, err := ResponsesToAnthropicRequestWithOptions(mk(effort), ResponsesAnthropicOptions{})
		require.NoError(t, err)
		require.NotNil(t, out.OutputConfig)
		require.Equal(t, effort, out.OutputConfig.Effort)
		require.Nil(t, out.Thinking)
	}

	strict := ResponsesAnthropicOptions{NativeAnthropicTarget: true}

	out, err := ResponsesToAnthropicRequestWithOptions(mk("none"), strict)
	require.NoError(t, err)
	require.Nil(t, out.OutputConfig, "none 不应写 output_config")
	require.Nil(t, out.Thinking, "none 不应开启 thinking")

	out, err = ResponsesToAnthropicRequestWithOptions(mk("minimal"), strict)
	require.NoError(t, err)
	require.NotNil(t, out.OutputConfig)
	require.Equal(t, "low", out.OutputConfig.Effort, "minimal 应按 low 处理")
	require.Nil(t, out.Thinking, "低档位不应开启 thinking")

	out, err = ResponsesToAnthropicRequestWithOptions(mk("xhigh"), strict)
	require.NoError(t, err)
	require.NotNil(t, out.OutputConfig)
	require.Equal(t, "max", out.OutputConfig.Effort)
	require.NotNil(t, out.Thinking)
	require.Equal(t, "enabled", out.Thinking.Type)

	out, err = ResponsesToAnthropicRequestWithOptions(mk("turbo"), strict)
	require.NoError(t, err)
	require.NotNil(t, out.OutputConfig, "未知 effort 不得透传，应落在合法枚举")
	switch out.OutputConfig.Effort {
	case "low", "medium", "high", "max":
	default:
		t.Fatalf("unknown effort fell through to illegal enum %q", out.OutputConfig.Effort)
	}
}

// ---------------------------------------------------------------- C→M#6

func TestCMStrictThinkingEnabledStripsSampling(t *testing.T) {
	temp := 0.7
	topP := 0.9
	// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
	// 低于 thinking 预算现在返回冲突错误而非抬高；本用例聚焦采样参数剥离，取高于 medium
	// 预算（4096）的显式值，避免触发冲突。）
	maxTokens := 5000
	req := &ResponsesRequest{
		Model:           "claude-sonnet-4-6",
		Input:           json.RawMessage(`"hello"`),
		Reasoning:       &ResponsesReasoning{Effort: "medium"},
		Temperature:     &temp,
		TopP:            &topP,
		MaxOutputTokens: &maxTokens,
	}

	out, err := ResponsesToAnthropicRequestWithOptions(req, ResponsesAnthropicOptions{NativeAnthropicTarget: true})
	require.NoError(t, err)
	require.Nil(t, out.Temperature, "thinking.type=enabled 时 temperature 必须丢弃")
	require.Nil(t, out.TopP, "thinking.type=enabled 时 top_p 必须丢弃")
	require.NotNil(t, out.Thinking)
	require.Equal(t, "enabled", out.Thinking.Type)
	require.Equal(t, 5000, out.MaxTokens, "显式 max_tokens 高于预算时原样保留")

	// 默认门控（Gemini/Antigravity）保持复制采样参数。
	defaultOut, err := ResponsesToAnthropicRequestWithOptions(req, ResponsesAnthropicOptions{})
	require.NoError(t, err)
	require.NotNil(t, defaultOut.Temperature)
	require.Equal(t, 0.7, *defaultOut.Temperature)
	require.NotNil(t, defaultOut.TopP)
	require.Equal(t, 0.9, *defaultOut.TopP)
}

// ---------------------------------------------------------------- C→M#3

func TestCMStreamZeroArgToolCallArguments(t *testing.T) {
	idx := 0
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_zero", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{
			Type: "tool_use", ID: "toolu_zero", Name: "clock", Input: json.RawMessage(`{}`),
		}},
		{Type: "content_block_stop", Index: &idx},
		{Type: "message_delta", Delta: &AnthropicDelta{StopReason: "tool_use"}, Usage: &AnthropicUsage{OutputTokens: 2}},
		{Type: "message_stop"},
	}

	respEvents, chunks := cmFeedAnthropicEvents(t, events)

	var argsDelta, argsDone string
	var sawDone bool
	for _, evt := range respEvents {
		switch evt.Type {
		case "response.function_call_arguments.delta":
			argsDelta += evt.Delta
		case "response.function_call_arguments.done":
			sawDone = true
			argsDone = evt.Arguments
		}
	}
	require.True(t, sawDone, "必须发出 function_call_arguments.done")
	require.Equal(t, "{}", argsDone, "零参数工具调用的 done arguments 必须是 {}")
	require.Equal(t, argsDone, argsDelta, "delta 累积结果必须与 done 一致")

	arguments := map[int]string{}
	var finish string
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			for _, tc := range choice.Delta.ToolCalls {
				if tc.Index != nil {
					arguments[*tc.Index] += tc.Function.Arguments
				}
			}
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	require.NotEmpty(t, arguments)
	require.Equal(t, "{}", arguments[0], "CC 客户端累积到的 arguments 必须是 {}")
	require.Equal(t, "tool_calls", finish)
}

func TestCMStreamNonEmptyToolDeltasUnchanged(t *testing.T) {
	idx := 0
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_args", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{
			Type: "tool_use", ID: "toolu_args", Name: "lookup", Input: json.RawMessage(`{}`),
		}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "input_json_delta", PartialJSON: `{"a":`}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "input_json_delta", PartialJSON: `1}`}},
		{Type: "content_block_stop", Index: &idx},
		{Type: "message_delta", Delta: &AnthropicDelta{StopReason: "tool_use"}},
		{Type: "message_stop"},
	}
	respEvents, _ := cmFeedAnthropicEvents(t, events)

	var deltas []string
	var done string
	for _, evt := range respEvents {
		switch evt.Type {
		case "response.function_call_arguments.delta":
			deltas = append(deltas, evt.Delta)
		case "response.function_call_arguments.done":
			done = evt.Arguments
		}
	}
	require.Equal(t, []string{`{"a":`, `1}`}, deltas, "既有 input_json_delta 输出应保持不变")
	require.Equal(t, `{"a":1}`, done)
}

func TestCMNonStreamZeroArgToolCallRemainsEmptyObject(t *testing.T) {
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "clock", Input: json.RawMessage(`{}`)}},
	})
	chat := ResponsesToChatCompletions(resp, "m")
	require.Len(t, chat.Choices[0].Message.ToolCalls, 1)
	require.Equal(t, "{}", chat.Choices[0].Message.ToolCalls[0].Function.Arguments)
}

// ---------------------------------------------------------------- C→M#4

func TestCMAudioImageInputDropped(t *testing.T) {
	require.Nil(t, dataURIToAnthropicImageSource("data:audio/ogg;base64,QUJD"))
	// FORK-ANCHOR: c-to-audio-document-source（二开：上游 0.2.33 chat input audio 需 audio/*
	// 经 input_file 转 document/image 块下发，file source 不再拒绝 audio/*）
	audioDoc := dataURIToAnthropicFileSource("data:audio/ogg;base64,QUJD")
	require.NotNil(t, audioDoc)
	require.Equal(t, "audio/ogg", audioDoc.MediaType)

	src := dataURIToAnthropicImageSource("data:image/png;base64,QUJD")
	require.NotNil(t, src)
	require.Equal(t, "base64", src.Type)
	require.Equal(t, "image/png", src.MediaType)
	require.Equal(t, "QUJD", src.Data)

	// 大小写不敏感、可剥参数。
	src = dataURIToAnthropicImageSource("data:IMAGE/WEBP;base64,QUJD")
	require.NotNil(t, src)
	require.Equal(t, "image/webp", src.MediaType)
	src = dataURIToAnthropicImageSource("data:image/jpeg;name=a.jpg;base64,QUJD")
	require.NotNil(t, src)
	require.Equal(t, "image/jpeg", src.MediaType)

	// 非法图片类型仍被丢弃。
	require.Nil(t, dataURIToAnthropicImageSource("data:image/svg+xml;base64,PHN2Zz4="))

	pdf := dataURIToAnthropicFileSource("data:application/pdf;base64,JVBERi0=")
	require.NotNil(t, pdf)
	require.Equal(t, "application/pdf", pdf.MediaType)
	textDoc := dataURIToAnthropicFileSource("data:text/plain;base64,aGk=")
	require.NotNil(t, textDoc)
	require.Equal(t, "text/plain", textDoc.MediaType)
	require.Equal(t, "text", textDoc.Type)
	require.Equal(t, "hi", textDoc.Data, "source.type=text 的 data 必须是解码后的明文")

	// 混合 text + audio：Anthropic 请求侧只剩 text 块。
	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"type":"message","role":"user","content":[` +
			`{"type":"input_text","text":"describe"},` +
			`{"type":"input_image","image_url":"data:audio/ogg;base64,QUJD"}]}]`),
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	blocks := parseContentBlocks(out.Messages[0].Content)
	require.Len(t, blocks, 1)
	require.Equal(t, "text", blocks[0].Type)
	require.Equal(t, "describe", blocks[0].Text)
	require.NotContains(t, string(out.Messages[0].Content), "audio/")

	// 整条只含音频的 user 消息被跳过。
	onlyAudio, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"type":"message","role":"user","content":[` +
			`{"type":"input_image","image_url":"data:audio/ogg;base64,QUJD"}]}]`),
	})
	require.NoError(t, err)
	require.Empty(t, onlyAudio.Messages)

	// input_file 的 pdf data URI 仍转成 document。
	fileOut, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"type":"message","role":"user","content":[` +
			`{"type":"input_text","text":"read"},` +
			`{"type":"input_file","filename":"token.pdf","file_data":"data:application/pdf;base64,JVBERi0="}]}]`),
	})
	require.NoError(t, err)
	require.Contains(t, string(fileOut.Messages[0].Content), `"type":"document"`)
	require.Contains(t, string(fileOut.Messages[0].Content), `"media_type":"application/pdf"`)

	// input_file 的 audio data URI 同样接受（上游 0.2.33 chat input audio 通道）。
	audioFile := dataURIToAnthropicFileSource("data:audio/mpeg;base64,QUJD")
	require.NotNil(t, audioFile)
	require.Equal(t, "audio/mpeg", audioFile.MediaType)
}

// ---------------------------------------------------------------- C→M#5

func TestCMParallelToolCallsDisable(t *testing.T) {
	parFalse := false
	parTrue := true
	base := func(choice string, parallel *bool) *ResponsesRequest {
		req := &ResponsesRequest{
			Model:             "claude-sonnet-4-6",
			Input:             json.RawMessage(`"hello"`),
			Tools:             []ResponsesTool{{Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
			ParallelToolCalls: parallel,
		}
		if choice != "" {
			req.ToolChoice = json.RawMessage(choice)
		}
		return req
	}

	t.Run("false without tools and tool_choice", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
			Model:             "claude-sonnet-4-6",
			Input:             json.RawMessage(`"hello"`),
			ParallelToolCalls: &parFalse,
		})
		require.NoError(t, err)
		require.Empty(t, out.ToolChoice, "无 tools 时不得凭空合成 tool_choice")
	})
	t.Run("false without tool_choice", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base("", &parFalse))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"auto","disable_parallel_tool_use":true}`, string(out.ToolChoice))
	})
	t.Run("false with required", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`"required"`, &parFalse))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"any","disable_parallel_tool_use":true}`, string(out.ToolChoice))
	})
	t.Run("false with function object", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`{"type":"function","name":"lookup"}`, &parFalse))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`, string(out.ToolChoice))
	})
	t.Run("false with none", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`"none"`, &parFalse))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"none"}`, string(out.ToolChoice))
		require.NotContains(t, string(out.ToolChoice), "disable_parallel_tool_use")
	})
	t.Run("true leaves choice unchanged", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`"auto"`, &parTrue))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"auto"}`, string(out.ToolChoice))
		require.NotContains(t, string(out.ToolChoice), "disable_parallel_tool_use")
	})
	t.Run("nil leaves choice unchanged", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`"auto"`, nil))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"auto"}`, string(out.ToolChoice))
		require.NotContains(t, string(out.ToolChoice), "disable_parallel_tool_use")
	})
	t.Run("already disabled keeps original bytes", func(t *testing.T) {
		raw := `{"type":"any","disable_parallel_tool_use":true}`
		out, err := ResponsesToAnthropicRequest(base(raw, &parFalse))
		require.NoError(t, err)
		require.Equal(t, raw, string(out.ToolChoice))
	})
	t.Run("existing object without flag gets merged", func(t *testing.T) {
		out, err := ResponsesToAnthropicRequest(base(`{"type":"tool","name":"lookup"}`, &parFalse))
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`, string(out.ToolChoice))
	})
}

// ---------------------------------------------------------------- C→M#8

func TestCMTextGuardMultiTextBlockTags(t *testing.T) {
	collect := func(out []ResponsesStreamEvent) (text, summary string) {
		var t, s strings.Builder
		for _, evt := range out {
			switch evt.Type {
			case "response.output_text.delta":
				_, _ = t.WriteString(evt.Delta)
			case "response.reasoning_summary_text.delta":
				_, _ = s.WriteString(evt.Delta)
			}
		}
		return t.String(), s.String()
	}

	idx0, idx1 := 0, 1
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_blocks", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx0, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx0, Delta: &AnthropicDelta{Type: "text_delta", Text: "hello"}},
		{Type: "content_block_stop", Index: &idx0},
		{Type: "content_block_start", Index: &idx1, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx1, Delta: &AnthropicDelta{Type: "text_delta", Text: "<thinking>secret</thinking>answer"}},
		{Type: "content_block_stop", Index: &idx1},
		{Type: "message_stop"},
	}
	text, summary := collect(cmCollectAnthropicEvents(t, events))
	require.Equal(t, "helloanswer", text, "第二块开头的 <thinking> 标签不得作为可见正文")
	require.Equal(t, "secret", summary)
	require.NotContains(t, text, "<thinking>")
	require.NotContains(t, text, "secret")

	// 第一块本身以标签开头时，第二块标签同样必须被拦截。
	idx0, idx1 = 0, 1
	events = []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_blocks2", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx0, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx0, Delta: &AnthropicDelta{Type: "text_delta", Text: "<thinking>one</thinking>alpha"}},
		{Type: "content_block_stop", Index: &idx0},
		{Type: "content_block_start", Index: &idx1, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx1, Delta: &AnthropicDelta{Type: "text_delta", Text: "<analysis>two</analysis>beta"}},
		{Type: "content_block_stop", Index: &idx1},
		{Type: "message_stop"},
	}
	text, summary = collect(cmCollectAnthropicEvents(t, events))
	require.Equal(t, "alphabeta", text)
	require.Equal(t, "onetwo", summary)
	require.NotContains(t, text, "<")
}

func TestCMTextGuardFinishRestoresLineStart(t *testing.T) {
	var guard ccTextGuard
	first := append(guard.feed("<thinking>a</thinking>"), guard.finish()...)
	require.NotEmpty(t, first)

	second := append(guard.feed("<thinking>b</thinking>tail"), guard.finish()...)
	var think, text strings.Builder
	for _, span := range second {
		switch span.Kind {
		case ccTextSpanThinking:
			_, _ = think.WriteString(span.Text)
		case ccTextSpanText:
			_, _ = text.WriteString(span.Text)
		}
	}
	require.Equal(t, "b", think.String(), "finish 后继续到来的文本块首行标签仍应被识别")
	require.Equal(t, "tail", text.String())
}

// ---------------------------------------------------------------- C→M#9

func TestCMDuplicateReasoningEqualDoesNotLeak(t *testing.T) {
	events := cmCollectMToC(t,
		cmChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
		cmChunkJSON(t, map[string]any{"content": "step1 step2"}, nil),
		cmChunkJSON(t, map[string]any{"content": " answer"}, nil),
		cmChunkJSON(t, map[string]any{}, "stop"),
	)
	text, thinking := cmSummarizeAnthropicStream(events)
	require.Equal(t, " answer", text, "Equal 态后的正文不得包含 reasoning 副本")
	require.Equal(t, "step1 step2", thinking)
	require.NotContains(t, text, "step1")

	// C→R 方向共用同一守卫。
	cToR := cmCollectCToR(t,
		cmChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
		cmChunkJSON(t, map[string]any{"content": "step1 step2"}, nil),
		cmChunkJSON(t, map[string]any{"content": " answer"}, nil),
		cmChunkJSON(t, map[string]any{}, "stop"),
	)
	var textDelta, reasoningDelta strings.Builder
	for _, evt := range cToR {
		switch evt.Type {
		case "response.output_text.delta":
			_, _ = textDelta.WriteString(evt.Delta)
		case "response.reasoning_summary_text.delta":
			_, _ = reasoningDelta.WriteString(evt.Delta)
		}
	}
	require.Equal(t, " answer", textDelta.String())
	require.Equal(t, "step1 step2", reasoningDelta.String())
}

func TestCMDuplicateReasoningEqualHoldDoesNotLeak(t *testing.T) {
	cases := []struct {
		name     string
		payloads []string
	}{
		{
			name: "divergent_body_after_growth",
			payloads: []string{
				cmChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
				cmChunkJSON(t, map[string]any{"content": "step1 step2"}, nil),
				cmChunkJSON(t, map[string]any{"reasoning_content": " step3"}, nil),
				cmChunkJSON(t, map[string]any{"content": " answer"}, nil),
			},
		},
		{
			name: "matching_continuation_then_body",
			payloads: []string{
				cmChunkJSON(t, map[string]any{"reasoning_content": "step1 step2"}, nil),
				cmChunkJSON(t, map[string]any{"content": "step1 step2"}, nil),
				cmChunkJSON(t, map[string]any{"reasoning_content": " step3"}, nil),
				cmChunkJSON(t, map[string]any{"content": " step3"}, nil),
				cmChunkJSON(t, map[string]any{"content": " answer"}, nil),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := cmCollectMToC(t, append(tc.payloads, cmChunkJSON(t, map[string]any{}, "stop"))...)
			text, thinking := cmSummarizeAnthropicStream(events)
			require.Equal(t, " answer", text, "EqualHold 分歧只应放行已确认前缀之后的正文")
			require.Equal(t, "step1 step2 step3", thinking)
			require.NotContains(t, text, "step1")

			cToR := cmCollectCToR(t, append(tc.payloads, cmChunkJSON(t, map[string]any{}, "stop"))...)
			var textDelta strings.Builder
			for _, evt := range cToR {
				if evt.Type == "response.output_text.delta" {
					_, _ = textDelta.WriteString(evt.Delta)
				}
			}
			require.Equal(t, " answer", textDelta.String())
		})
	}

	t.Run("partial_continuation_then_divergent_body", func(t *testing.T) {
		payloads := []string{
			cmChunkJSON(t, map[string]any{"reasoning_content": "ab"}, nil),
			cmChunkJSON(t, map[string]any{"content": "ab"}, nil),
			cmChunkJSON(t, map[string]any{"reasoning_content": "cd"}, nil),
			cmChunkJSON(t, map[string]any{"content": "c"}, nil),
			cmChunkJSON(t, map[string]any{"content": "X"}, nil),
		}
		events := cmCollectMToC(t, append(payloads, cmChunkJSON(t, map[string]any{}, "stop"))...)
		text, thinking := cmSummarizeAnthropicStream(events)
		require.Equal(t, "X", text, "EqualHold 下已与 reasoning 匹配的前缀同样必须剥掉")
		require.Equal(t, "abcd", thinking)
		require.NotContains(t, text, "c")

		cToR := cmCollectCToR(t, append(payloads, cmChunkJSON(t, map[string]any{}, "stop"))...)
		var textDelta strings.Builder
		for _, evt := range cToR {
			if evt.Type == "response.output_text.delta" {
				_, _ = textDelta.WriteString(evt.Delta)
			}
		}
		require.Equal(t, "X", textDelta.String())
	})
}

// ---------------------------------------------------------------- C→M#10

func TestCMNonStreamMessageToolMessageOrder(t *testing.T) {
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		Model: "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{
			{Type: "text", Text: "first"},
			{Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: json.RawMessage(`{"a":1}`)},
			{Type: "text", Text: "second"},
		},
	})
	require.Len(t, resp.Output, 3)
	require.Equal(t, "message", resp.Output[0].Type)
	require.Len(t, resp.Output[0].Content, 1)
	require.Equal(t, "first", resp.Output[0].Content[0].Text)
	require.Equal(t, "function_call", resp.Output[1].Type)
	require.Equal(t, "lookup", resp.Output[1].Name)
	require.Equal(t, "message", resp.Output[2].Type)
	require.Len(t, resp.Output[2].Content, 1)
	require.Equal(t, "second", resp.Output[2].Content[0].Text)

	// 纯文本 / 纯工具调用输出不变。
	pureText := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{{Type: "text", Text: "only"}},
	})
	require.Len(t, pureText.Output, 1)
	require.Equal(t, "message", pureText.Output[0].Type)
	pureTool := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "lookup", Input: json.RawMessage(`{}`)}},
	})
	require.Len(t, pureTool.Output, 1)
	require.Equal(t, "function_call", pureTool.Output[0].Type)
}

// ---------------------------------------------------------------- C→M#11

func TestCMChatFinishChunkEmptyDelta(t *testing.T) {
	checkFinishDeltaEmpty := func(t *testing.T, chunk ChatCompletionsChunk) {
		t.Helper()
		require.Len(t, chunk.Choices, 1)
		require.NotNil(t, chunk.Choices[0].FinishReason)
		raw, err := json.Marshal(chunk)
		require.NoError(t, err)
		var decoded struct {
			Choices []struct {
				Delta        map[string]any `json:"delta"`
				FinishReason *string        `json:"finish_reason"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(raw, &decoded))
		require.Empty(t, decoded.Choices[0].Delta, "终止块 delta 必须是空对象 {}")
		require.NotContains(t, string(raw), `"content":""`)
	}

	state := NewResponsesEventToChatState()
	state.Model = "gpt-4o"
	chunks := FinalizeResponsesChatStream(state)
	require.Len(t, chunks, 1)
	checkFinishDeltaEmpty(t, chunks[0])
	require.Equal(t, "stop", *chunks[0].Choices[0].FinishReason)

	state2 := NewResponsesEventToChatState()
	state2.Model = "gpt-4o"
	completedChunks := ResponsesEventToChatChunks(&ResponsesStreamEvent{
		Type:     "response.completed",
		Response: &ResponsesResponse{Status: "completed"},
	}, state2)
	require.NotEmpty(t, completedChunks)
	checkFinishDeltaEmpty(t, completedChunks[0])
}

// ---------------------------------------------------------------- C→M#12

func TestCMNonStreamChatContentNull(t *testing.T) {
	decodeMessage := func(t *testing.T, chat *ChatCompletionsResponse) map[string]any {
		t.Helper()
		raw, err := json.Marshal(chat)
		require.NoError(t, err)
		var decoded struct {
			Choices []struct {
				Message map[string]any `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(raw, &decoded))
		require.Len(t, decoded.Choices, 1)
		return decoded.Choices[0].Message
	}

	t.Run("reasoning only", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_reason_only",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:    "reasoning",
				Summary: []ResponsesSummary{{Type: "summary_text", Text: "thought"}},
			}},
		}
		chat := ResponsesToChatCompletions(resp, "m")
		msg := decodeMessage(t, chat)
		val, ok := msg["content"]
		require.True(t, ok, "content 键必须存在")
		require.Nil(t, val, "无可见文本时 content 应为 JSON null")
		require.Equal(t, "thought", msg["reasoning_content"])
	})

	t.Run("tool calls only", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_tool_only",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:      "function_call",
				CallID:    "call_1",
				Name:      "lookup",
				Arguments: `{"a":1}`,
			}},
		}
		chat := ResponsesToChatCompletions(resp, "m")
		msg := decodeMessage(t, chat)
		val, ok := msg["content"]
		require.True(t, ok, "content 键必须存在")
		require.Nil(t, val)
		require.NotEmpty(t, msg["tool_calls"])
	})

	t.Run("text response keeps string content", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_text",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:    "message",
				Role:    "assistant",
				Content: []ResponsesContentPart{{Type: "output_text", Text: "hello"}},
			}},
		}
		chat := ResponsesToChatCompletions(resp, "m")
		msg := decodeMessage(t, chat)
		require.Equal(t, "hello", msg["content"])
	})
}

// ---------------------------------------------------------------- C→M#15

func TestCMNonStreamEmptyToolUseIDs(t *testing.T) {
	resp := &AnthropicResponse{
		Model: "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{
			{Type: "tool_use", ID: "", Name: "first", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "", Name: "second", Input: json.RawMessage(`{}`)},
		},
	}
	out := AnthropicToResponsesResponse(resp)
	var callIDs []string
	for _, item := range out.Output {
		if item.Type == "function_call" {
			require.NotEmpty(t, strings.TrimSpace(item.CallID), "空 tool_use.id 必须生成非空 call_id")
			callIDs = append(callIDs, item.CallID)
		}
	}
	require.Len(t, callIDs, 2)
	require.NotEqual(t, callIDs[0], callIDs[1], "两个缺 id 的 tool_use 必须生成互不相同的 call_id")

	chat := ResponsesToChatCompletions(out, "m")
	require.Len(t, chat.Choices[0].Message.ToolCalls, 2)
	require.NotEmpty(t, chat.Choices[0].Message.ToolCalls[0].ID)
	require.NotEmpty(t, chat.Choices[0].Message.ToolCalls[1].ID)
	require.NotEqual(t, chat.Choices[0].Message.ToolCalls[0].ID, chat.Choices[0].Message.ToolCalls[1].ID)

	// 正常非空 ID 不变。
	preserved := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{{Type: "tool_use", ID: "toolu_keep", Name: "x", Input: json.RawMessage(`{}`)}},
	})
	require.Equal(t, "toolu_keep", preserved.Output[0].CallID)
}

func TestCMStreamEmptyToolUseIDs(t *testing.T) {
	idx0, idx1 := 0, 1
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_noids", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx0, ContentBlock: &AnthropicContentBlock{Type: "tool_use", ID: "", Name: "first", Input: json.RawMessage(`{}`)}},
		{Type: "content_block_stop", Index: &idx0},
		{Type: "content_block_start", Index: &idx1, ContentBlock: &AnthropicContentBlock{Type: "tool_use", ID: "", Name: "second", Input: json.RawMessage(`{}`)}},
		{Type: "content_block_stop", Index: &idx1},
		{Type: "message_stop"},
	}
	respEvents := cmCollectAnthropicEvents(t, events)
	var ids []string
	for _, evt := range respEvents {
		if evt.Type == "response.output_item.added" && evt.Item != nil && evt.Item.Type == "function_call" {
			require.NotEmpty(t, strings.TrimSpace(evt.Item.CallID), "流式 output_item.added CallID 不得为空")
			ids = append(ids, evt.Item.CallID)
		}
	}
	require.Len(t, ids, 2)
	require.NotEqual(t, ids[0], ids[1])

	// Responses→Chat 的 output_item.added 在 CallID 为空时回退 Item.ID。
	ccState := NewResponsesEventToChatState()
	chunks := ResponsesEventToChatChunks(&ResponsesStreamEvent{
		Type:        "response.output_item.added",
		OutputIndex: 0,
		Item:        &ResponsesOutput{Type: "function_call", ID: "fc_item_fallback", CallID: "", Name: "lookup"},
	}, ccState)
	require.Len(t, chunks, 1)
	tc := chunks[0].Choices[0].Delta.ToolCalls[0]
	require.Equal(t, "fc_item_fallback", tc.ID)
}

func TestCMResponsesHistoryEmptyCallIDFallbackPairing(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"message","role":"user","content":"q"},
		{"type":"function_call","call_id":"","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"","output":"one"},
		{"type":"function_call","call_id":"   ","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"","output":"two"}
	]`)
	convert := func() (toolUseIDs, toolResultIDs []string) {
		out, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: input})
		require.NoError(t, err)
		assertAnthropicPairing(t, out.Messages)
		for _, msg := range out.Messages {
			for _, block := range parseContentBlocks(msg.Content) {
				switch block.Type {
				case "tool_use":
					require.NotEmpty(t, strings.TrimSpace(block.ID))
					require.NotEqual(t, "toolu_", block.ID)
					toolUseIDs = append(toolUseIDs, block.ID)
				case "tool_result":
					require.NotEmpty(t, strings.TrimSpace(block.ToolUseID))
					toolResultIDs = append(toolResultIDs, block.ToolUseID)
				}
			}
		}
		return toolUseIDs, toolResultIDs
	}
	useIDs, resultIDs := convert()
	require.Len(t, useIDs, 2)
	require.Len(t, resultIDs, 2)
	require.NotEqual(t, useIDs[0], useIDs[1])
	require.Equal(t, useIDs[0], resultIDs[0], "第一个缺 call_id 的输出应配对第一个缺 call_id 的调用")
	require.Equal(t, useIDs[1], resultIDs[1], "第二个缺 call_id 的输出应配对第二个缺 call_id 的调用")

	// 确定性：同一输入重复转换得到同一 ID 序列。
	useIDs2, resultIDs2 := convert()
	require.Equal(t, useIDs, useIDs2)
	require.Equal(t, resultIDs, resultIDs2)

	// 正常非空 ID 保持原语义。
	explicit := json.RawMessage(`[
		{"type":"message","role":"user","content":"q"},
		{"type":"function_call","call_id":"call_keep","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_keep","output":"ok"},
		{"type":"function_call","call_id":"fc_toolu_abc","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"fc_toolu_abc","output":"ok"}
	]`)
	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: explicit})
	require.NoError(t, err)
	assertAnthropicPairing(t, out.Messages)
	var gotUse, gotResult []string
	for _, msg := range out.Messages {
		for _, block := range parseContentBlocks(msg.Content) {
			switch block.Type {
			case "tool_use":
				gotUse = append(gotUse, block.ID)
			case "tool_result":
				gotResult = append(gotResult, block.ToolUseID)
			}
		}
	}
	require.Equal(t, []string{"call_keep", "toolu_abc"}, gotUse)
	require.Equal(t, []string{"call_keep", "toolu_abc"}, gotResult)
}

// Anthropic stop_reason=refusal 必须映射为 Responses incomplete + content_filter，
// 流式与非流式一致，避免下游 Chat 把拒答当成正常 stop。
func TestAnthropicRefusalStopReasonMapsToContentFilter(t *testing.T) {
	nonStream := AnthropicToResponsesResponse(&AnthropicResponse{
		ID:         "msg_refusal",
		Type:       "message",
		Role:       "assistant",
		Model:      "claude-sonnet-4-6",
		Content:    []AnthropicContentBlock{{Type: "text", Text: ""}},
		StopReason: AnthropicStopReasonPtr("refusal"),
		Usage:      AnthropicUsage{InputTokens: 3, OutputTokens: 1},
	})
	require.Equal(t, "incomplete", nonStream.Status)
	require.NotNil(t, nonStream.IncompleteDetails)
	require.Equal(t, "content_filter", nonStream.IncompleteDetails.Reason)

	state := NewAnthropicEventToResponsesState()
	AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type: "message_start",
		Message: &AnthropicResponse{
			ID:    "msg_refusal_stream",
			Model: "claude-sonnet-4-6",
		},
	}, state)
	AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:  "message_delta",
		Delta: &AnthropicDelta{StopReason: "refusal"},
		Usage: &AnthropicUsage{OutputTokens: 1},
	}, state)
	events := AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "message_stop"}, state)

	var terminal *ResponsesStreamEvent
	for i := range events {
		if events[i].Type == "response.incomplete" || events[i].Type == "response.completed" {
			terminal = &events[i]
		}
	}
	require.NotNil(t, terminal)
	require.Equal(t, "response.incomplete", terminal.Type)
	require.NotNil(t, terminal.Response)
	require.Equal(t, "incomplete", terminal.Response.Status)
	require.NotNil(t, terminal.Response.IncompleteDetails)
	require.Equal(t, "content_filter", terminal.Response.IncompleteDetails.Reason)
}
