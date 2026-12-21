//go:build unit

// FORK: C→M 服务层协议合规回归用例（usage-only 块跟随 stream_options、
// data:[DONE] 正常终止、缺 type 帧按 event 名回填、上游 4xx error.type 映射）。

package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func cmNativeStreamSSE(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func cmNativeTextStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_cm","type":"message","role":"assistant","content":[],"model":"glm-4.7","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"
}

func cmRunNativeCCStream(t *testing.T, sse string) (*httptest.ResponseRecorder, *OpenAIForwardResult) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	result, err := (&OpenAIGatewayService{}).handleCCStreamingFromNativeAnthropic(
		cmNativeStreamSSE(sse), c, "glm-4.7", "glm-4.7", "glm-4.7", nil, time.Now(),
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	return recorder, result
}

func cmDecodeChunks(t *testing.T, body string) (chunks []apicompat.ChatCompletionsChunk, doneCount int) {
	t.Helper()
	for _, frame := range strings.Split(body, "\n\n") {
		if frame == "" || strings.HasPrefix(frame, ":") {
			continue
		}
		payload, ok := strings.CutPrefix(frame, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			doneCount++
			continue
		}
		var chunk apicompat.ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		chunks = append(chunks, chunk)
	}
	return chunks, doneCount
}

// C→M#13：客户端未请求 stream_options.include_usage 时不得下发 choices:[] 的 usage-only 块。
func TestCMNativeStreamUsageOnlyChunkFollowsClientOption(t *testing.T) {
	t.Run("without_include_usage", func(t *testing.T) {
		recorder, result := cmRunNativeCCStream(t, cmNativeTextStream())
		chunks, done := cmDecodeChunks(t, recorder.Body.String())
		require.Equal(t, 1, done)
		require.NotEmpty(t, chunks)
		for i, chunk := range chunks {
			require.NotEmptyf(t, chunk.Choices, "chunk %d 不应是 choices:[] 的 usage-only 块: %s", i, recorder.Body.String())
		}
		var text strings.Builder
		var finish string
		for _, chunk := range chunks {
			for _, choice := range chunk.Choices {
				if choice.Delta.Content != nil {
					text.WriteString(*choice.Delta.Content)
				}
				if choice.FinishReason != nil {
					finish = *choice.FinishReason
				}
			}
		}
		require.Equal(t, "hello", text.String())
		require.Equal(t, "stop", finish)
		// 计费 usage 不受输出形态影响。
		require.Equal(t, 10, result.Usage.InputTokens)
		require.Equal(t, 7, result.Usage.OutputTokens)
	})

	t.Run("with_include_usage", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		result, err := (&OpenAIGatewayService{}).handleCCStreamingFromNativeAnthropic(
			cmNativeStreamSSE(cmNativeTextStream()), c, "glm-4.7", "glm-4.7", "glm-4.7", nil, time.Now(),
			ccNativeStreamOptions{IncludeUsage: true},
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		chunks, done := cmDecodeChunks(t, recorder.Body.String())
		require.Equal(t, 1, done)
		var usageChunks int
		for _, chunk := range chunks {
			if chunk.Usage != nil {
				usageChunks++
				require.Empty(t, chunk.Choices, "usage 块 choices 必须为空数组")
				require.Equal(t, 10, chunk.Usage.PromptTokens)
				require.Equal(t, 7, chunk.Usage.CompletionTokens)
				require.Equal(t, 17, chunk.Usage.TotalTokens)
			}
		}
		require.Equal(t, 1, usageChunks)
	})
}

// C→M#14：data: [DONE] 结尾且无 message_stop 时按正常完成处理，不写 stream_incomplete 错误。
func TestCMNativeStreamDoneSentinelTerminatesNormally(t *testing.T) {
	sse := strings.Replace(cmNativeTextStream(), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "", 1)
	sse += "data: [DONE]\n\n"
	recorder, result := cmRunNativeCCStream(t, sse)
	body := recorder.Body.String()
	require.NotContains(t, body, "stream_incomplete")
	require.NotContains(t, body, `"error"`)
	chunks, done := cmDecodeChunks(t, body)
	require.Equal(t, 1, done)
	require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
	var finish bool
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil {
				finish = true
			}
		}
	}
	require.True(t, finish, "正常终止必须补出 finish_reason")
	require.Equal(t, 7, result.Usage.OutputTokens)
}

func TestCMNativeStreamFrameTypeFilledFromEventName(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"message":{"id":"msg_notype","type":"message","role":"assistant","content":[],"model":"glm-4.7","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: content_block_stop`,
		`data: {"index":0}`,
		``,
		`event: message_delta`,
		`data: {"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
		``,
		`event: message_stop`,
		`data: {}`,
		"",
	}, "\n") + "\n"
	recorder, result := cmRunNativeCCStream(t, sse)
	body := recorder.Body.String()
	require.NotContains(t, body, `"error"`)
	var text strings.Builder
	chunks, done := cmDecodeChunks(t, body)
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != nil {
				text.WriteString(*choice.Delta.Content)
			}
		}
	}
	require.Equal(t, "hi", text.String(), "缺 type 的帧必须按 event 行名回填并正常解析")
	require.Equal(t, 1, done)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
}

// Responses 原生路径同根因：data:[DONE] 与缺 type 帧。
func TestCMResponsesNativeStreamDoneAndEventName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"message":{"id":"msg_r_notype","type":"message","role":"assistant","content":[],"model":"glm-4.7","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: content_block_stop`,
		`data: {"index":0}`,
		``,
		`data: [DONE]`,
		"",
	}, "\n") + "\n"
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	result, err := (&OpenAIGatewayService{}).handleResponsesStreamingFromNativeAnthropic(
		cmNativeStreamSSE(sse), c, "glm-4.7", "glm-4.7", "glm-4.7", nil, time.Now(), apicompat.ResponsesClientToolMapping{},
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	body := recorder.Body.String()
	require.NotContains(t, body, "response.failed")
	require.Contains(t, body, "response.completed")
	require.Contains(t, body, "hi")
}

// C→M#18：上游 4xx 按状态码映射 OpenAI error.type。
func TestCMNativeUpstreamStatusToErrorType(t *testing.T) {
	cases := []struct {
		status   int
		wantType string
	}{
		{http.StatusBadRequest, "invalid_request_error"},
		{http.StatusUnauthorized, "authentication_error"},
		{http.StatusForbidden, "permission_error"},
		{http.StatusNotFound, "not_found_error"},
		{http.StatusTooManyRequests, "rate_limit_error"},
		{http.StatusInternalServerError, "server_error"},
		{529, "server_error"},
	}
	for _, tc := range cases {
		require.Equal(t, tc.wantType, chatCompletionsErrorTypeForStatus(tc.status), "status=%d", tc.status)
	}
}

func TestCMNativeCCUpstream400WritesInvalidRequestError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"type":"error","error":{"type":"invalid_request_error","message":"bad temperature"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := []byte(`{"model":"glm-4.7","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	_, err := svc.forwardChatCompletionsViaNativeAnthropic(c.Request.Context(), c, nativeAnthropicTestAccount(), body, "")
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Equal(t, "invalid_request_error", gjson.Get(recorder.Body.String(), "error.type").String())
}

// R→M 原生路径同根因：上游 400 也按状态码映射 error type。
func TestCMNativeResponsesUpstream400WritesInvalidRequestError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := []byte(`{"model":"glm-4.7","input":"hi","stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
	_, err := svc.forwardResponsesViaNativeAnthropic(c.Request.Context(), c, nativeAnthropicTestAccount(), body, "")
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	// FORK: Responses 错误体按 OpenAI 规范用 error.type 承载错误类别（error.code 只在有细化错误码时才带值）。
	require.Equal(t, "invalid_request_error", gjson.Get(recorder.Body.String(), "error.type").String())
	require.Equal(t, gjson.Null, gjson.Get(recorder.Body.String(), "error.code").Type)
}
