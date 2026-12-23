//go:build unit

// FORK: M→M 与 C→M 低危第二批用例：
//   - M→M 再评估新发现：带内 error 事件未遇空行即读错误时，错误帧必须经 guard 刷出给客户端；
//   - MM-06：多行 data 帧下协议守卫只看首行、message.model 改写只看当前 data 行的限制锁定；
//   - C-M-09：终态后迟到 usage 在 include_usage 请求下于 [DONE] 前补发 usage-only chunk；
//   - C-M-12：能力判断（采样参数门控/effort 校验）使用映射后的上游模型名；
//   - C-M-03：平台路径上游 4xx/折叠 502 的 error.type 端到端锁定。
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ---------------------------------------------------------------------------
// M→M 再评估新发现：带内 error 事件 data 后无空行即读错误
// ---------------------------------------------------------------------------

// message_start 已提交（200）后，带内 error 事件的 data 行之后没有空行就发生读错误：
// finalizeInBandError 写出的错误帧必须经协议守卫 flush 给客户端，不得丢在 guard 缓冲里。
func TestGatewayService_AnthropicAPIKeyPassthrough_InBandErrorDataWithoutBlankLineThenReadErrorFlushesErrorFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
		},
		rateLimitService: &RateLimitService{},
	}
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_ib","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":4}}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"upstream_error","message":"Upstream access forbidden"}}`,
	}, "\n") + "\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &streamReadCloser{
			payload: []byte(sse),
			err:     io.ErrUnexpectedEOF,
		},
	}

	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.Error(t, err)
	require.ErrorContains(t, err, "stream read error")
	require.NotNil(t, result)
	body := rec.Body.String()
	require.Contains(t, body, "event: error", "带内 error 帧必须在读错误时刷出")
	require.Contains(t, body, "Upstream access forbidden")
	require.True(t, IsResponseCommitted(c))
}

// ---------------------------------------------------------------------------
// MM-06：多行 data 帧下守卫只看首行（已知限制锁定，调用侧注释已声明）
// ---------------------------------------------------------------------------

// 多行 data 的 raw 工具调用：首条 data 行是不完整 JSON 时整个事件不经守卫转换，
// raw <invoke> 文本原样透传（单行帧会被剥离并补合成 delta，见 protocol 测试）。
func TestAnthropicPassthroughProtocolGuard_MultilineDataRawToolCallNotStripped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	deltaPayload := `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Running raw <invoke name=\"Bash\">tool</invoke>"}}`
	parts := splitJSONForMultilineSSE(deltaPayload)
	require.Len(t, parts, 2, "夹具需要把 delta 拆成两条 data 行")

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
		},
		rateLimitService: &RateLimitService{},
	}
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_m6","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		"data: " + parts[0],
		"data: " + parts[1],
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}

	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.NoError(t, err)
	require.NotNil(t, result)
	body := rec.Body.String()
	require.Contains(t, body, "data: "+parts[0], "多行 data 帧必须按上游原始字节透传（守卫只看首行，不转换）")
	require.Contains(t, body, `<invoke name=\"Bash\">tool</invoke>`, "多行 data 的 raw 工具调用不被守卫剥离（已知限制）")
	require.NotContains(t, body, "protocol_error")
}

// 多行 message_start 的 message.model 改写：守卫与透传改写都只看当前 data 行，
// model 落在第二条 data 行时不改写为客户端公开模型名（单行帧会改写）。
func TestAnthropicPassthroughProtocolGuard_MultilineMessageStartModelRewriteLimitation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.WithValue(context.Background(), ctxkey.RequestedPublicModel, "public-claude")
	ctx = context.WithValue(ctx, ctxkey.ResolvedUpstreamModel, "upstream-k3")

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
		},
		rateLimitService: &RateLimitService{},
	}
	run := func(t *testing.T, sse string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}
		result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, &Account{ID: 1}, time.Now(), "upstream-k3")
		require.NoError(t, err)
		require.NotNil(t, result)
		return rec.Body.String()
	}

	t.Run("single_line_rewrites_to_public_model", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"msg_m6s","type":"message","role":"assistant","model":"upstream-k3","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		body := run(t, sse)
		require.Contains(t, body, `"model":"public-claude"`, "单行 message_start 的 model 必须改写为客户端公开模型名")
		require.NotContains(t, body, `"model":"upstream-k3"`)
	})

	t.Run("multiline_message_in_second_data_line_not_rewritten", func(t *testing.T) {
		payload := `{"type":"message_start","message":{"id":"msg_m6m","type":"message","role":"assistant","model":"upstream-k3","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`
		parts := splitJSONForMultilineSSE(payload)
		require.Len(t, parts, 2)
		require.Contains(t, parts[1], `"model":"upstream-k3"`, "夹具要求 model 落在第二条 data 行")
		sse := strings.Join([]string{
			"event: message_start",
			"data: " + parts[0],
			"data: " + parts[1],
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		body := run(t, sse)
		require.Contains(t, body, `"model":"upstream-k3"`, "model 在第二条 data 行时不改写（守卫只看首行，已知限制）")
		require.NotContains(t, body, "public-claude")
	})
}

// ---------------------------------------------------------------------------
// C-M-09：终态后迟到 usage 补发（平台路径与 native 路径）
// ---------------------------------------------------------------------------

const ccLateUsageStreamSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_late","type":"message","role":"assistant","model":"k3","content":[],"stop_reason":null,"usage":{"input_tokens":100,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}

event: message_stop
data: {"type":"message_stop"}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":25}}

`

// collectCCStreamChunks 按顺序收集 data: 帧，返回 [DONE] 之前的 usage chunk 列表与
// [DONE] 之后是否还有 chunk。
func collectCCStreamChunks(t *testing.T, body string) (usageChunks []apicompat.ChatCompletionsChunk, chunksAfterDone int, doneCount int) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			doneCount++
			continue
		}
		if doneCount > 0 {
			chunksAfterDone++
			continue
		}
		var chunk apicompat.ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		if chunk.Usage != nil {
			usageChunks = append(usageChunks, chunk)
		}
	}
	return
}

func TestHandleCCStreamingFromAnthropic_LateUsageAfterTerminalReplayedBeforeDone(t *testing.T) {
	t.Run("include_usage requests replay chunk with billing value", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		resp := &http.Response{
			Header: http.Header{"x-request-id": []string{"rid_late_platform"}},
			Body:   io.NopCloser(strings.NewReader(ccLateUsageStreamSSE)),
		}
		svc := &GatewayService{}
		result, err := svc.handleCCStreamingFromAnthropic(resp, c, "k3", "k3", nil, time.Now(),
			ccNativeStreamOptions{IncludeUsage: true})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 25, result.Usage.OutputTokens, "迟到 usage 必须进计费")

		usageChunks, chunksAfterDone, doneCount := collectCCStreamChunks(t, rec.Body.String())
		require.Equal(t, 1, doneCount)
		require.Zero(t, chunksAfterDone, "[DONE] 之后不得有 chunk")
		require.Len(t, usageChunks, 2, "终态 usage chunk + 迟到补发 usage chunk")
		require.Equal(t, 100, usageChunks[0].Usage.PromptTokens)
		require.Equal(t, 10, usageChunks[0].Usage.CompletionTokens, "终态事件携带的客户端可见值")
		require.Empty(t, usageChunks[1].Choices, "补发块必须是 usage-only（choices:[]）")
		require.Equal(t, 100, usageChunks[1].Usage.PromptTokens)
		require.Equal(t, 25, usageChunks[1].Usage.CompletionTokens, "补发值必须等于计费值")
		require.Equal(t, 125, usageChunks[1].Usage.TotalTokens)
	})

	t.Run("no usage chunk when client did not request include_usage", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		resp := &http.Response{
			Header: http.Header{"x-request-id": []string{"rid_late_platform_nousage"}},
			Body:   io.NopCloser(strings.NewReader(ccLateUsageStreamSSE)),
		}
		svc := &GatewayService{}
		result, err := svc.handleCCStreamingFromAnthropic(resp, c, "k3", "k3", nil, time.Now())
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 25, result.Usage.OutputTokens, "未请求 include_usage 不影响计费")

		usageChunks, chunksAfterDone, doneCount := collectCCStreamChunks(t, rec.Body.String())
		require.Equal(t, 1, doneCount)
		require.Zero(t, chunksAfterDone)
		require.Empty(t, usageChunks, "客户端未请求 include_usage 时不得出现任何 usage 块")
	})
}

func TestHandleCCStreamingFromNativeAnthropic_LateUsageAfterTerminalReplayedBeforeDone(t *testing.T) {
	t.Run("include_usage requests replay chunk with billing value", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		resp := &http.Response{
			Header: http.Header{"x-request-id": []string{"rid_late_native"}},
			Body:   io.NopCloser(strings.NewReader(ccLateUsageStreamSSE)),
		}
		svc := &OpenAIGatewayService{}
		result, err := svc.handleCCStreamingFromNativeAnthropic(resp, c, "k3", "k3", "k3", nil, time.Now(),
			ccNativeStreamOptions{IncludeUsage: true})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 25, result.Usage.OutputTokens, "迟到 usage 必须进计费")

		usageChunks, chunksAfterDone, doneCount := collectCCStreamChunks(t, rec.Body.String())
		require.Equal(t, 1, doneCount)
		require.Zero(t, chunksAfterDone, "[DONE] 之后不得有 chunk")
		require.Len(t, usageChunks, 2, "终态 usage chunk + 迟到补发 usage chunk")
		require.Equal(t, 100, usageChunks[0].Usage.PromptTokens)
		require.Equal(t, 10, usageChunks[0].Usage.CompletionTokens)
		require.Empty(t, usageChunks[1].Choices)
		require.Equal(t, 100, usageChunks[1].Usage.PromptTokens)
		require.Equal(t, 25, usageChunks[1].Usage.CompletionTokens)
		require.Equal(t, 125, usageChunks[1].Usage.TotalTokens)
	})

	t.Run("no usage chunk when client did not request include_usage", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		resp := &http.Response{
			Header: http.Header{"x-request-id": []string{"rid_late_native_nousage"}},
			Body:   io.NopCloser(strings.NewReader(ccLateUsageStreamSSE)),
		}
		svc := &OpenAIGatewayService{}
		result, err := svc.handleCCStreamingFromNativeAnthropic(resp, c, "k3", "k3", "k3", nil, time.Now())
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 25, result.Usage.OutputTokens)

		usageChunks, chunksAfterDone, doneCount := collectCCStreamChunks(t, rec.Body.String())
		require.Equal(t, 1, doneCount)
		require.Zero(t, chunksAfterDone)
		require.Empty(t, usageChunks)
	})
}

// ---------------------------------------------------------------------------
// C-M-12：能力判断使用映射后的上游模型名
// ---------------------------------------------------------------------------

const ccSamplingGateAnthropicSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_cm12","type":"message","role":"assistant","model":"k3","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`

func TestForwardAsChatCompletions_SamplingGateUsesMappedModel(t *testing.T) {
	const requestBody = `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"stream":true,"temperature":0.7,"top_p":0.9}`

	t.Run("mapped to gpt-5.2 drops sampling params", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(ccSamplingGateAnthropicSSE)),
		}}
		svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
		account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
			"api_key":       "sk-test",
			"model_mapping": map[string]any{"claude-sonnet-4-5": "gpt-5.2"},
		}}

		result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(requestBody), nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, "gpt-5.2", gjson.GetBytes(upstream.lastBody, "model").String())
		require.False(t, gjson.GetBytes(upstream.lastBody, "temperature").Exists(), "采样参数门控必须按映射后的上游模型（gpt-5.2 是推理模型）")
		require.False(t, gjson.GetBytes(upstream.lastBody, "top_p").Exists())
	})

	t.Run("unmapped claude model keeps sampling params", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(ccSamplingGateAnthropicSSE)),
		}}
		svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
		account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}}

		result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(requestBody), nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, "claude-sonnet-4-5", gjson.GetBytes(upstream.lastBody, "model").String())
		require.True(t, gjson.GetBytes(upstream.lastBody, "temperature").Exists())
	})
}

func TestForwardChatCompletionsViaNativeAnthropic_SamplingGateUsesMappedModel(t *testing.T) {
	const requestBody = `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"stream":true,"temperature":0.7,"top_p":0.9}`

	t.Run("mapped to gpt-5.2 drops sampling params", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(ccSamplingGateAnthropicSSE)),
		}}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
		account := nativeAnthropicTestAccount()
		account.Credentials["model_mapping"] = map[string]any{"claude-sonnet-4-5": "gpt-5.2"}

		result, err := svc.forwardChatCompletionsViaNativeAnthropic(context.Background(), c, account, []byte(requestBody), "")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, "gpt-5.2", gjson.GetBytes(upstream.lastBody, "model").String())
		require.False(t, gjson.GetBytes(upstream.lastBody, "temperature").Exists(), "采样参数门控必须按映射后的上游模型")
		require.False(t, gjson.GetBytes(upstream.lastBody, "top_p").Exists())
	})

	t.Run("mapped to gpt-6.3-astra rejects minimal effort", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		effortBody := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"stream":true,"reasoning_effort":"minimal"}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(effortBody))
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(ccSamplingGateAnthropicSSE)),
		}}
		svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
		account := nativeAnthropicTestAccount()
		account.Credentials["model_mapping"] = map[string]any{"claude-sonnet-4-5": "gpt-6.3-astra"}

		result, err := svc.forwardChatCompletionsViaNativeAnthropic(context.Background(), c, account, []byte(effortBody), "")
		require.Error(t, err)
		require.ErrorContains(t, err, "does not support reasoning effort", "effort 校验必须按映射后的上游模型")
		require.Nil(t, result)
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// C-M-03：平台路径上游 4xx 的 error.type 端到端
// ---------------------------------------------------------------------------

func TestForwardAsChatCompletions_PlatformUpstreamErrorTypeByStatus(t *testing.T) {
	tests := []struct {
		name           string
		upstreamStatus int
		upstreamBody   string
		wantStatus     int
		wantType       string
	}{
		{
			name:           "400_without_policy_invalid_request_error",
			upstreamStatus: http.StatusBadRequest,
			upstreamBody:   `{"type":"error","error":{"type":"invalid_request_error","message":"invalid prompt"}}`,
			wantStatus:     http.StatusBadRequest,
			wantType:       "invalid_request_error",
		},
		{
			name:           "404_not_found_error",
			upstreamStatus: http.StatusNotFound,
			upstreamBody:   `{"type":"error","error":{"type":"not_found_error","message":"model not found"}}`,
			wantStatus:     http.StatusNotFound,
			wantType:       "not_found_error",
		},
		{
			name:           "405_collapsed_to_502_server_error",
			upstreamStatus: http.StatusMethodNotAllowed,
			upstreamBody:   `{"type":"error","error":{"type":"api_error","message":"method not allowed"}}`,
			wantStatus:     http.StatusBadGateway,
			wantType:       "server_error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: tc.upstreamStatus,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tc.upstreamBody)),
			}}
			svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}}

			result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, tc.wantStatus, rec.Code)
			var errBody struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
			require.Equal(t, tc.wantType, errBody.Error.Type)
		})
	}
}
