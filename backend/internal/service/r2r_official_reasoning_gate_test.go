//go:build unit

// FORK: R→R 官方 OpenAI APIKey 出站剔除 summary-only reasoning 输入项（二开新增测试文件）。
package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func r2rRunForwardCaptureUpstream(t *testing.T, account *Account, body []byte) (*httptest.ResponseRecorder, *httpUpstreamRecorder, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"stop after body capture"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: structuredInputRetryTestConfig(), httpUpstream: upstream}
	_, err := svc.Forward(context.Background(), c, account, body)
	return rec, upstream, err
}

func r2rResponsesInputTypes(body []byte) []string {
	var types []string
	for _, item := range gjson.GetBytes(body, "input").Array() {
		types = append(types, item.Get("type").String())
	}
	return types
}

// R→R 的 legacy messages 历史里，reasoning_content 会转成无 encrypted_content 的
// summary-only reasoning 输入项；官方 OpenAI APIKey Responses 端点会 400，必须在出站前
// 剔除。第三方兼容基址与 Codex OAuth 保留回放，与 C→R 的门控一致。
func TestForward_R2ROfficialSummaryOnlyReasoningGate(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"question"},` +
		`{"role":"assistant","reasoning_content":"secret thought","content":"answer"},` +
		`{"role":"user","content":"follow up"}],"stream":false}`)

	t.Run("official OpenAI APIKey strips summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 221, Name: "openai-official", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-openai"},
			Extra:       map[string]any{"openai_responses_supported": true},
		}
		_, upstream, err := r2rRunForwardCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Equal(t, []string{"message", "message", "message"}, r2rResponsesInputTypes(upstream.lastBody), "%s", upstream.lastBody)
		require.NotContains(t, string(upstream.lastBody), "secret thought")
		require.Equal(t, "question", gjson.GetBytes(upstream.lastBody, "input.0.content").String())
		require.Equal(t, "answer", gjson.GetBytes(upstream.lastBody, "input.1.content.0.text").String())
		require.Equal(t, "follow up", gjson.GetBytes(upstream.lastBody, "input.2.content").String())
	})

	t.Run("custom third-party base keeps summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 222, Name: "commandcode", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-cc", "base_url": "https://api.commandcode.ai/provider/v1"},
			Extra:       map[string]any{"openai_responses_supported": true},
		}
		_, upstream, err := r2rRunForwardCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Equal(t, []string{"message", "reasoning", "message", "message"}, r2rResponsesInputTypes(upstream.lastBody), "%s", upstream.lastBody)
		require.Equal(t, "secret thought", gjson.GetBytes(upstream.lastBody, "input.1.summary.0.text").String())
	})

	t.Run("Codex OAuth keeps summary-only reasoning", func(t *testing.T) {
		account := &Account{
			ID: 223, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
			Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		}
		_, upstream, err := r2rRunForwardCaptureUpstream(t, account, body)
		require.Error(t, err)
		require.Contains(t, r2rResponsesInputTypes(upstream.lastBody), "reasoning", "%s", upstream.lastBody)
		require.Contains(t, string(upstream.lastBody), "secret thought")
	})
}
