//go:build unit

// FORK: C→C 直转非流式响应形态校验与 usage 缺失告警用例（二开新增测试文件）。

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const rawChatShapeTestUpstreamBody = `{"id":"chatcmpl_shape","object":"chat.completion","model":"gpt-5.4",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// runRawChatNonStream 走完整 C→C 入口（ForwardAsChatCompletions → APIProtocolChatCompletions
// → forwardAsRawChatCompletions → bufferRawChatCompletions），上游由离线 recorder 提供。
func runRawChatNonStream(t *testing.T, upstreamBody string, ctxLogger *zap.Logger) (*httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	if ctxLogger != nil {
		req = req.WithContext(logger.IntoContext(req.Context(), ctxLogger))
	}
	c.Request = req

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{"rid-raw-shape"},
		},
		Body: io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}
	account := rawChatCompletionsTestAccount()
	account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	return rec, result, err
}

func TestForwardAsRawChatCompletions_RejectsMalformedNonStreamingResponse(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name:         "missing choices",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4"}`,
		},
		{
			name:         "choices not array",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":{"index":0,"message":{"role":"assistant","content":"ok"}}}`,
		},
		{
			name:         "choices empty array",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[]}`,
		},
		{
			name:         "first choice missing message",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"finish_reason":"stop"}]}`,
		},
		{
			name:         "first choice message null",
			upstreamBody: `{"id":"chatcmpl_bad","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":null,"finish_reason":"stop"}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, result, err := runRawChatNonStream(t, tt.upstreamBody, nil)

			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
			require.Equal(t, "api_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String(), rec.Body.String())
			require.Equal(t, "Failed to parse upstream response", gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), rec.Body.String())
			require.NotContains(t, rec.Body.String(), "chatcmpl_bad", "非法上游响应不应透传给客户端")
		})
	}
}

func TestForwardAsRawChatCompletions_MissingUsageLogsWarn(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name: "usage missing",
			upstreamBody: `{"id":"chatcmpl_nousage","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
		},
		{
			name: "usage malformed",
			upstreamBody: `{"id":"chatcmpl_badusage","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":"not-an-object"}`,
		},
		{
			name: "usage empty object",
			upstreamBody: `{"id":"chatcmpl_emptyusage","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{}}`,
		},
		{
			name: "usage without recognizable token fields",
			upstreamBody: `{"id":"chatcmpl_unrecognizedusage","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"total_tokens":5,"prompt_token":3}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			rec, result, err := runRawChatNonStream(t, tt.upstreamBody, zap.New(core))

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Zero(t, result.Usage.InputTokens)
			require.Zero(t, result.Usage.OutputTokens)
			require.Contains(t, rec.Body.String(), `"content":"ok"`)

			entries := logs.FilterMessage("openai chat_completions raw: upstream response missing usage").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			require.Equal(t, "rid-raw-shape", fields["request_id"])
			require.Equal(t, "gpt-5.4", fields["upstream_model"])
			require.Equal(t, "/v1/chat/completions", fields["upstream_endpoint"])
		})
	}
}

func TestForwardAsRawChatCompletions_ValidResponseDoesNotLogUsageWarn(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	rec, result, err := runRawChatNonStream(t, rawChatShapeTestUpstreamBody, zap.New(core))

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	require.JSONEq(t, rawChatShapeTestUpstreamBody, rec.Body.String())
	require.Empty(t, logs.FilterMessage("openai chat_completions raw: upstream response missing usage").All())
}

// 合法但全 0 的 usage 仍带有可识别 token 字段，不能误判成缺失。
func TestForwardAsRawChatCompletions_ZeroTokenUsageDoesNotLogUsageWarn(t *testing.T) {
	upstreamBody := `{"id":"chatcmpl_zerousage","object":"chat.completion","model":"gpt-5.4",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`
	core, logs := observer.New(zap.WarnLevel)
	rec, result, err := runRawChatNonStream(t, upstreamBody, zap.New(core))

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Zero(t, result.Usage.InputTokens)
	require.Zero(t, result.Usage.OutputTokens)
	require.Empty(t, logs.FilterMessage("openai chat_completions raw: upstream response missing usage").All())
}

// runRawChatStream 走完整 C→C 入口发送流式请求，上游由离线 recorder 提供。
func runRawChatStream(t *testing.T, upstreamBody string, ctxLogger *zap.Logger) (*httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	if ctxLogger != nil {
		req = req.WithContext(logger.IntoContext(req.Context(), ctxLogger))
	}
	c.Request = req

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"rid-raw-shape-stream"},
		},
		Body: io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}
	account := rawChatCompletionsTestAccount()
	account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	return rec, result, err
}

func TestForwardAsRawChatCompletions_StreamMissingUsageLogsWarn(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
	}{
		{
			name: "usage missing",
			upstreamBody: strings.Join([]string{
				`data: {"id":"chatcmpl_nousage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
		{
			name: "usage empty object",
			upstreamBody: strings.Join([]string{
				`data: {"id":"chatcmpl_emptyusage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
				"",
				`data: {"id":"chatcmpl_emptyusage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
		{
			name: "usage without recognizable token fields",
			upstreamBody: strings.Join([]string{
				`data: {"id":"chatcmpl_unrecognizedusage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
				"",
				`data: {"id":"chatcmpl_unrecognizedusage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"total_tokens":5,"prompt_token":3}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			rec, result, err := runRawChatStream(t, tt.upstreamBody, zap.New(core))

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Zero(t, result.Usage.InputTokens)
			require.Zero(t, result.Usage.OutputTokens)
			require.Contains(t, rec.Body.String(), `"content":"ok"`)
			require.Contains(t, rec.Body.String(), "data: [DONE]")

			entries := logs.FilterMessage("openai chat_completions raw: upstream stream missing usage").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			require.Equal(t, "rid-raw-shape-stream", fields["request_id"])
			require.Equal(t, "gpt-5.4", fields["upstream_model"])
			require.Equal(t, "/v1/chat/completions", fields["upstream_endpoint"])
		})
	}
}

func TestForwardAsRawChatCompletions_StreamWithUsageDoesNotLogMissingUsageWarn(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_usage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
		`data: {"id":"chatcmpl_usage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	core, logs := observer.New(zap.WarnLevel)
	rec, result, err := runRawChatStream(t, upstreamBody, zap.New(core))

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
	require.Empty(t, logs.FilterMessage("openai chat_completions raw: upstream stream missing usage").All())
}

// 合法但全 0 的流式 usage 仍带可识别 token 字段，不应误报缺失。
func TestForwardAsRawChatCompletions_StreamZeroTokenUsageDoesNotLogMissingUsageWarn(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_zerousage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
		`data: {"id":"chatcmpl_zerousage","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	core, logs := observer.New(zap.WarnLevel)
	rec, result, err := runRawChatStream(t, upstreamBody, zap.New(core))

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Zero(t, result.Usage.InputTokens)
	require.Zero(t, result.Usage.OutputTokens)
	require.Empty(t, logs.FilterMessage("openai chat_completions raw: upstream stream missing usage").All())
}

// 畸形流式 chunk 即使后面跟着合法的 usage 帧和 [DONE]，也不能按 200 把空内容透传给客户端。
func TestForwardAsRawChatCompletions_RejectsMalformedStreamingChunk(t *testing.T) {
	tests := []struct {
		name           string
		malformedChunk string
	}{
		{
			name:           "missing choices",
			malformedChunk: `{"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4"}`,
		},
		{
			name:           "choices not array",
			malformedChunk: `{"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":{"index":0,"delta":{"content":"ok"}}}`,
		},
		{
			name:           "choice not object",
			malformedChunk: `{"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":["bad"]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamBody := strings.Join([]string{
				"data: " + tt.malformedChunk,
				"",
				`data: {"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n")
			rec, result, err := runRawChatStream(t, upstreamBody, nil)

			require.Error(t, err)
			require.Nil(t, result)
			require.Empty(t, rec.Body.String(), "畸形 chunk 不得被 200 透传给客户端")
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
			require.Equal(t, "upstream_stream_invalid_chunk", gjson.GetBytes(failoverErr.ResponseBody, "error.code").String())
		})
	}
}

// SSE 允许一个事件由多行 data 组成（按 \n 拼接）：多行 data 帧不得被误判为畸形
// chunk 而中断请求，拼接后的 chunk 应正常写出。
func TestForwardAsRawChatCompletions_AcceptsMultilineDataFrame(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_multi","object":"chat.completion.chunk","model":"gpt-5.4",`,
		`data: "choices":[{"index":0,"delta":{"content":"multi-line"}}]}`,
		"",
		`data: {"id":"chatcmpl_multi","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), `"content":"multi-line"`)
	require.Contains(t, rec.Body.String(), "data: [DONE]")
}

// 已经向客户端写出内容后遇到畸形 chunk：保留已写部分，但必须报带类型的流错误，
// 且畸形 chunk 与后续 [DONE] 不得继续透传。
func TestForwardAsRawChatCompletions_MalformedStreamingChunkAfterOutputFailsRequest(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
		"",
		`data: {"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":{"index":0,"delta":{"content":"bad"}}}`,
		"",
		`data: {"id":"chatcmpl_bad","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	rec, result, err := runRawChatStream(t, upstreamBody, nil)

	require.Error(t, err)
	require.NotNil(t, result, "已写出的内容仍应带回已收集的用量")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "已写出语义字节后不得再 failover")
	code, _, ok := OpenAIUpstreamStreamReadErrorDetails(err)
	require.True(t, ok)
	require.Equal(t, "upstream_stream_invalid_chunk", code)
	require.Contains(t, rec.Body.String(), `"content":"ok"`)
	require.NotContains(t, rec.Body.String(), "chatcmpl_bad")
	require.NotContains(t, rec.Body.String(), "data: [DONE]")
}
