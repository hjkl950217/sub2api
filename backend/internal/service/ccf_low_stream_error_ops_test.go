//go:build unit

// FORK: CC 回退流式错误的 ops kind 与确定性错误不换号锁定用例（R→C N3 / M→C N3 对偶、
// R→C-12 确定性流内错误未输出不换号）。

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

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// lastOpsUpstreamError 返回本次请求记录的最后一条 ops 上游错误事件。
func lastOpsUpstreamError(t *testing.T, c *gin.Context) *OpsUpstreamErrorEvent {
	t.Helper()
	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok, "应记录 ops 上游错误事件")
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.NotEmpty(t, events)
	return events[len(events)-1]
}

// ---------------------------------------------------------------------------
// R→C N3：已输出后流内错误的 ops kind 记 stream_failed_after_output（与直转/透传
// 路径的已提交失败分类一致），区别于未输出时确定性错误的 http_error。
// ---------------------------------------------------------------------------

func TestResponsesChatFallback_StreamErrorAfterOutputRecordsAfterOutputKind(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_err","object":"chat.completion.chunk","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`,
		"",
		`data: {"error":{"type":"server_is_overloaded","message":"try again later"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_n3_rc_after_output"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	require.Error(t, err)
	require.NotNil(t, result)

	event := lastOpsUpstreamError(t, c)
	require.Equal(t, openAIStreamFailedAfterOutputKind, event.Kind, "已输出后流内错误应记 stream_failed_after_output")

	out := rec.Body.String()
	require.Contains(t, out, "partial")
	require.Equal(t, 1, strings.Count(out, "event: response.failed"))
}

// ---------------------------------------------------------------------------
// M→C N3 对偶：已输出后流内错误的 ops kind 同样记 stream_failed_after_output。
// ---------------------------------------------------------------------------

func TestMessagesChatFallback_StreamErrorAfterOutputRecordsAfterOutputKind(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ok","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`,
		"",
		`data: {"error":{"type":"server_is_overloaded","message":"try again later"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_n3_mc_after_output"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	require.Error(t, err)
	require.NotNil(t, result)

	event := lastOpsUpstreamError(t, c)
	require.Equal(t, openAIStreamFailedAfterOutputKind, event.Kind, "M→C 已输出后流内错误应记 stream_failed_after_output")

	out := rec.Body.String()
	require.Contains(t, out, "partial")
	require.Contains(t, out, "event: error")
}

// ---------------------------------------------------------------------------
// R→C-12：未输出时的确定性流内错误（invalid_request 等「换号也一样」的错误）不跨
// 账号重放，直接回写一帧带上游 message 的 response.failed；ops kind 记 http_error。
// ---------------------------------------------------------------------------

func TestResponsesChatFallback_DeterministicStreamErrorNoFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"error":{"type":"invalid_request_error","message":"the request is malformed"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_rc12_deterministic"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "确定性流内错误未输出时也不应换号")
	require.NotNil(t, result)
	require.True(t, IsResponseCommitted(c))

	out := rec.Body.String()
	require.Equal(t, 1, strings.Count(out, "event: response.failed"), "应恰有一帧 response.failed")
	require.Contains(t, out, "malformed", "response.failed 应带上游 message")

	event := lastOpsUpstreamError(t, c)
	require.Equal(t, "http_error", event.Kind, "未输出时的确定性错误仍记 http_error")
}

// M→C 对偶：未输出时的确定性流内错误不换号，回写一帧 Anthropic event: error。
func TestMessagesChatFallback_DeterministicStreamErrorNoFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"error":{"type":"invalid_request_error","message":"the request is malformed"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_mc12_deterministic"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "M→C 确定性流内错误未输出时也不应换号")
	require.NotNil(t, result)
	require.True(t, IsResponseCommitted(c))

	out := rec.Body.String()
	require.Contains(t, out, "event: error")
	require.NotContains(t, out, "partial")

	event := lastOpsUpstreamError(t, c)
	require.Equal(t, "http_error", event.Kind)
}

// ---------------------------------------------------------------------------
// 对照组：可换号的非确定性流内错误（rate_limit）未输出时仍 failover，确认
// R→C-12 的确定性挡板没有误伤既有换号行为。
// ---------------------------------------------------------------------------

func TestResponsesChatFallback_NonDeterministicStreamErrorFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"deepseek-reasoner","input":"hello","stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"error":{"type":"rate_limit_error","message":"slow down"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_rc12_rate_limit"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "非确定性流内错误未输出时仍应换号")
	require.Nil(t, result)
	require.Empty(t, rec.Body.String(), "换号前不得向客户端写出内容")
}
