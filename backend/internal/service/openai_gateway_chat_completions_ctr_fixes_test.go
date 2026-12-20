//go:build unit

// FORK: C→R 方向第 2 轮修复的服务层回归测试（stop 门控、官方 OpenAI APIKey 的 summary-only reasoning 输入项过滤）。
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
	"github.com/tidwall/gjson"
)

func ctrRunChatCompletionsCaptureUpstream(t *testing.T, account *Account, body []byte) (*httptest.ResponseRecorder, *httpUpstreamRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"stop after body capture"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: structuredInputRetryTestConfig(), httpUpstream: upstream}
	_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	return rec, upstream, err
}

// Chat 入站的 stop 只在第三方兼容 Responses 基址上保留；官方 OpenAI APIKey 与
// Codex OAuth 上游会以 Unknown parameter: 'stop' 400，必须在出站前剔除。
func TestForwardAsChatCompletions_ChatStopGateByResponsesUpstream(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stop":["END"],"stream":false}`)
	for _, tc := range []struct {
		name         string
		account      *Account
		wantStopKept bool
	}{
		{
			name: "third-party compatible Responses keeps stop",
			account: &Account{
				ID: 201, Name: "commandcode", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "sk-cc", "base_url": "https://api.commandcode.ai/provider/v1"},
				Extra:       map[string]any{"openai_responses_supported": true},
			},
			wantStopKept: true,
		},
		{
			name: "official OpenAI APIKey drops stop",
			account: &Account{
				ID: 202, Name: "openai-official", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "sk-openai"},
				Extra:       map[string]any{"openai_responses_supported": true},
			},
			wantStopKept: false,
		},
		{
			name: "Codex OAuth drops stop",
			account: &Account{
				ID: 203, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
			},
			wantStopKept: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, upstream, err := ctrRunChatCompletionsCaptureUpstream(t, tc.account, body)
			require.Error(t, err)
			require.NotEmpty(t, upstream.lastBody)
			require.True(t, gjson.GetBytes(upstream.lastBody, "input").Exists(), "must be a Responses body: %s", upstream.lastBody)
			if tc.wantStopKept {
				require.Equal(t, "END", gjson.GetBytes(upstream.lastBody, "stop.0").String(), "%s", upstream.lastBody)
			} else {
				require.False(t, gjson.GetBytes(upstream.lastBody, "stop").Exists(), "stop must be stripped: %s", upstream.lastBody)
			}
		})
	}
}

func ctrResponsesInputTypes(body []byte) []string {
	var types []string
	for _, item := range gjson.GetBytes(body, "input").Array() {
		types = append(types, item.Get("type").String())
	}
	return types
}

// Chat 历史里的纯文本推理在官方 OpenAI APIKey Responses 基址上会变成无
// encrypted_content 的 summary-only reasoning 输入项，官方端点校验/回放可能 400；
// 只对官方 APIKey 基址剔除，第三方兼容基址与 Codex OAuth 仍保留回放。
func TestForwardAsChatCompletions_ReasoningInputItemGateByOfficialBase(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"question"},` +
		`{"role":"assistant","reasoning_content":"secret thought","content":"answer"},` +
		`{"role":"user","content":"follow up"}],"stream":false}`)

	t.Run("official OpenAI APIKey strips summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 211, Name: "openai-official", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-openai"},
			Extra:       map[string]any{"openai_responses_supported": true},
		}
		_, upstream, err := ctrRunChatCompletionsCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Equal(t, []string{"message", "message", "message"}, ctrResponsesInputTypes(upstream.lastBody), "%s", upstream.lastBody)
		require.NotContains(t, string(upstream.lastBody), "secret thought")
		require.Equal(t, "question", gjson.GetBytes(upstream.lastBody, "input.0.content").String())
		require.Equal(t, "answer", gjson.GetBytes(upstream.lastBody, "input.1.content.0.text").String())
		require.Equal(t, "follow up", gjson.GetBytes(upstream.lastBody, "input.2.content").String())
	})

	t.Run("custom third-party base keeps summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 212, Name: "commandcode", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-cc", "base_url": "https://api.commandcode.ai/provider/v1"},
			Extra:       map[string]any{"openai_responses_supported": true},
		}
		_, upstream, err := ctrRunChatCompletionsCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Equal(t, []string{"message", "reasoning", "message", "message"}, ctrResponsesInputTypes(upstream.lastBody), "%s", upstream.lastBody)
		require.Equal(t, "secret thought", gjson.GetBytes(upstream.lastBody, "input.1.summary.0.text").String())
	})

	t.Run("Codex OAuth keeps summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 213, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
			Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		}
		_, upstream, err := ctrRunChatCompletionsCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Contains(t, ctrResponsesInputTypes(upstream.lastBody), "reasoning", "%s", upstream.lastBody)
		require.Contains(t, string(upstream.lastBody), "secret thought")
	})
}

// ctrRunChatCompletionsStreamingUpstream 把上游 SSE 流交给 ForwardAsChatCompletions 的
// 流式路径，返回 recorder、上游记录器和错误。
func ctrRunChatCompletionsStreamingUpstream(t *testing.T, account *Account, body []byte, upstreamBody string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_chat_terminal"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "gpt-5.5")
	return rec, err
}

func ctrChatOAuthAccount() *Account {
	return &Account{
		ID: 1, Name: "openai-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
	}
}

// response.cancelled 终止事件必须回写 api_error 且不写正常 finish_reason=stop 与 [DONE]。
func TestForwardAsChatCompletions_StreamCancelledEventEmitsErrorNoDone(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	upstreamBody := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_cancel","model":"gpt-5.5","status":"in_progress","output":[]}}`, "",
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}`, "",
		`event: response.cancelled`,
		`data: {"type":"response.cancelled","response":{"id":"resp_cancel","status":"cancelled","output":[]}}`, "",
	}, "\n")
	rec, err := ctrRunChatCompletionsStreamingUpstream(t, ctrChatOAuthAccount(), body, upstreamBody)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "cancelled 不得触发 failover")
	respBody := rec.Body.String()
	require.Contains(t, respBody, "partial")
	require.Contains(t, respBody, "Upstream response was cancelled")
	require.Contains(t, respBody, `"error"`)
	require.NotContains(t, respBody, `"finish_reason":"stop"`)
	require.NotContains(t, respBody, "[DONE]")
}

// 终止事件带 status=cancelled（无独立 cancelled 事件类型）同样回写错误、不写 [DONE]。
func TestForwardAsChatCompletions_StreamCompletedWithCancelledStatusEmitsErrorNoDone(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	upstreamBody := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_cancel","model":"gpt-5.5","status":"in_progress","output":[]}}`, "",
		`data: {"type":"response.completed","response":{"id":"resp_cancel","status":"cancelled","output":[]}}`, "",
	}, "\n")
	rec, err := ctrRunChatCompletionsStreamingUpstream(t, ctrChatOAuthAccount(), body, upstreamBody)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))
	respBody := rec.Body.String()
	require.Contains(t, respBody, "Upstream response was cancelled")
	require.NotContains(t, respBody, `"finish_reason":"stop"`)
	require.NotContains(t, respBody, "[DONE]")
}

// done 参数与已累积增量失配时，service 层必须把转换器的终止标记变成 error 帧且不写 [DONE]。
func TestForwardAsChatCompletions_StreamToolArgumentsMismatchEmitsErrorNoDone(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	upstreamBody := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_mismatch","model":"gpt-5.5","status":"in_progress","output":[]}}`, "",
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"exec"}}`, "",
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"a\":"}`, "",
		`data: {"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"b\":2}"}`, "",
		`data: {"type":"response.completed","response":{"id":"resp_mismatch","status":"completed","output":[]}}`, "",
	}, "\n")
	rec, err := ctrRunChatCompletionsStreamingUpstream(t, ctrChatOAuthAccount(), body, upstreamBody)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))
	respBody := rec.Body.String()
	require.Contains(t, respBody, `"error"`)
	require.NotContains(t, respBody, "[DONE]")
}

// buffered 终止 status=cancelled 必须回写 Chat error，而不是 finish_reason=stop 的 JSON 响应。
func TestForwardAsChatCompletions_BufferedCancelledStatusEmitsError(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	upstreamBody := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_cancel","model":"gpt-5.5","status":"in_progress","output":[]}}`, "",
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_cancel","status":"cancelled","output":[]}}`, "",
	}, "\n")
	rec, err := ctrRunChatCompletionsStreamingUpstream(t, ctrChatOAuthAccount(), body, upstreamBody)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))
	require.Equal(t, http.StatusBadGateway, rec.Code)
	respBody := rec.Body.String()
	require.Contains(t, respBody, "Upstream response was cancelled")
	require.NotContains(t, respBody, `"finish_reason":"stop"`)
}
