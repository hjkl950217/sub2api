//go:build unit

// FORK: M→C force-chat 回退链路 refusal 输出、空正文检测器非空判定与 refusal 计产出用例。

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// M→C#6：空 reasoning_content/空别名不得算已产出；非空 reasoning 别名与 refusal 算已产出。
func TestOpenAIChatSilentRefusalDetectorEmptyReasoningAndRefusal(t *testing.T) {
	finish := "stop"

	t.Run("chat_chunk_empty_reasoning_content_is_silent_refusal", func(t *testing.T) {
		empty := ""
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObserveChatChunk(apicompat.ChatCompletionsChunk{
			Choices: []apicompat.ChatChunkChoice{{
				Index:        0,
				Delta:        apicompat.ChatDelta{ReasoningContent: &empty},
				FinishReason: &finish,
			}},
		})
		require.True(t, d.IsSilentRefusal(), "空串 reasoning_content 不得算已产出")
		require.False(t, d.ShouldReleaseClientOutput())
		require.False(t, chatStreamProducedAssistantOutput(d))
	})

	t.Run("chat_chunk_empty_reasoning_alias_is_silent_refusal", func(t *testing.T) {
		empty := ""
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObserveChatChunk(apicompat.ChatCompletionsChunk{
			Choices: []apicompat.ChatChunkChoice{{
				Index:        0,
				Delta:        apicompat.ChatDelta{Reasoning: &empty},
				FinishReason: &finish,
			}},
		})
		require.True(t, d.IsSilentRefusal(), "空串 reasoning 别名不得算已产出")
		require.False(t, chatStreamProducedAssistantOutput(d))
	})

	t.Run("chat_chunk_non_empty_reasoning_alias_is_output", func(t *testing.T) {
		alias := "alias thought"
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObserveChatChunk(apicompat.ChatCompletionsChunk{
			Choices: []apicompat.ChatChunkChoice{{
				Index:        0,
				Delta:        apicompat.ChatDelta{Reasoning: &alias},
				FinishReason: &finish,
			}},
		})
		require.False(t, d.IsSilentRefusal())
		require.True(t, d.ShouldReleaseClientOutput())
		require.True(t, chatStreamProducedAssistantOutput(d))
	})

	t.Run("chat_chunk_refusal_is_output", func(t *testing.T) {
		refusal := "I can't help with that."
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObserveChatChunk(apicompat.ChatCompletionsChunk{
			Choices: []apicompat.ChatChunkChoice{{
				Index:        0,
				Delta:        apicompat.ChatDelta{Refusal: &refusal},
				FinishReason: &finish,
			}},
		})
		require.False(t, d.IsSilentRefusal(), "refusal 现在作为可见 text 输出，必须算已产出")
		require.True(t, d.ShouldReleaseClientOutput())
		require.True(t, chatStreamProducedAssistantOutput(d))
	})

	t.Run("payload_empty_reasoning_content_is_silent_refusal", func(t *testing.T) {
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObservePayload([]byte(`{"choices":[{"index":0,"delta":{"reasoning_content":""},"finish_reason":"stop"}]}`))
		require.True(t, d.IsSilentRefusal())
		require.False(t, d.ShouldReleaseClientOutput())
	})

	t.Run("payload_empty_reasoning_alias_is_silent_refusal", func(t *testing.T) {
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObservePayload([]byte(`{"choices":[{"index":0,"delta":{"reasoning":""},"finish_reason":"stop"}]}`))
		require.True(t, d.IsSilentRefusal())
	})

	t.Run("payload_non_empty_reasoning_alias_is_output", func(t *testing.T) {
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObservePayload([]byte(`{"choices":[{"index":0,"delta":{"reasoning":"alias thought"},"finish_reason":"stop"}]}`))
		require.False(t, d.IsSilentRefusal())
		require.True(t, d.ShouldReleaseClientOutput())
	})

	t.Run("payload_refusal_is_output", func(t *testing.T) {
		d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
		d.ObservePayload([]byte(`{"choices":[{"index":0,"delta":{"refusal":"I can't help with that."},"finish_reason":"stop"}]}`))
		require.False(t, d.IsSilentRefusal())
		require.True(t, d.ShouldReleaseClientOutput())
		require.True(t, chatStreamProducedAssistantOutput(d))
	})
}

// M→C#4 + #6：仅含 refusal 的流必须作为可见 text 交付，不得因检测器漏判而换号。
func TestForwardAsAnthropic_RefusalOnlyStreamDeliveredNotFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ref","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","refusal":"I can't "},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ref","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"refusal":"help"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ref","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
		"",
		`data: {"id":"chatcmpl_ref","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_refusal_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	require.Contains(t, out, `"text":"I can't "`)
	require.Contains(t, out, `"text":"help"`)
	require.Contains(t, out, `"stop_reason":"refusal"`)
}

// M→C#4 + #11：非流式 refusal 输出可见 text、stop_reason=refusal，并带 stop_sequence:null 与 msg_ id。
func TestForwardAsAnthropic_NonStreamingRefusalBecomesVisibleText(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_refusal_json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chatcmpl_refusal_json","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","refusal":"I can't help with that."},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	require.Equal(t, "Refusal: I can't help with that.", gjson.Get(out, "content.0.text").String())
	require.Equal(t, "refusal", gjson.Get(out, "stop_reason").String())
	require.Equal(t, gjson.Null, gjson.Get(out, "stop_sequence").Type, "非流式必须带 stop_sequence 键: %s", out)
	require.True(t, gjson.Get(out, "stop_sequence").Exists())
	require.True(t, strings.HasPrefix(gjson.Get(out, "id").String(), "msg_"), "响应 id 必须 msg_ 前缀: %s", out)
}
