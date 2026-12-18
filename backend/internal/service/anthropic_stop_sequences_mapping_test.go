//go:build unit

// FORK: Anthropic stop_sequences→Responses stop 平台门控与出站用例。

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestShouldMapAnthropicStopSequencesToResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name    string
		account *Account
		want    bool
	}{
		{name: "nil account", account: nil, want: false},
		{name: "openai api key", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, want: false},
		{name: "openai api key official base", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com"}}, want: false},
		{name: "openai api key official base v1", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1"}}, want: false},
		{name: "openai api key custom base", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "http://upstream.example"}}, want: true},
		{name: "openai oauth codex", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, want: false},
		{name: "openai setup token codex", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, want: false},
		{name: "grok api key", account: &Account{Platform: PlatformGrok, Type: AccountTypeAPIKey}, want: false},
		{name: "grok oauth", account: &Account{Platform: PlatformGrok, Type: AccountTypeOAuth}, want: false},
		{name: "kimi api key", account: &Account{Platform: PlatformKimi, Type: AccountTypeAPIKey}, want: true},
		{name: "zhipu api key", account: &Account{Platform: PlatformZhipu, Type: AccountTypeAPIKey}, want: true},
		{name: "deepseek api key", account: &Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey}, want: true},
		{name: "minimax api key", account: &Account{Platform: PlatformMiniMax, Type: AccountTypeAPIKey}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, shouldMapAnthropicStopSequencesToResponses(tc.account))
		})
	}
}

func TestForwardAsAnthropic_MapsStopSequencesToResponsesStop(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name     string
		account  func() *Account
		wantStop bool
	}{
		{name: "openai api key", wantStop: true, account: func() *Account {
			a := rawChatCompletionsTestAccount()
			a.Credentials["api_protocol"] = APIProtocolResponses
			a.Credentials["api_base_urls"] = map[string]any{APIProtocolResponses: "http://upstream.example"}
			return a
		}},
		{name: "openai api key official base", wantStop: false, account: func() *Account {
			a := rawChatCompletionsTestAccount()
			a.Credentials["api_protocol"] = APIProtocolResponses
			a.Credentials["base_url"] = "https://api.openai.com/v1"
			a.Credentials["api_base_urls"] = map[string]any{APIProtocolResponses: "https://api.openai.com/v1"}
			return a
		}},
		{name: "kimi api key", wantStop: true, account: func() *Account {
			a := rawChatCompletionsTestAccount()
			a.Platform = PlatformKimi
			a.Credentials["api_protocol"] = APIProtocolResponses
			a.Credentials["api_base_urls"] = map[string]any{APIProtocolResponses: "http://upstream.example"}
			return a
		}},
		{name: "grok api key", wantStop: false, account: func() *Account {
			a := rawChatCompletionsTestAccount()
			a.Platform = PlatformGrok
			a.Credentials["api_protocol"] = APIProtocolResponses
			a.Credentials["api_base_urls"] = map[string]any{APIProtocolResponses: "http://upstream.example"}
			return a
		}},
		{name: "codex oauth", wantStop: false, account: func() *Account {
			a := rawChatCompletionsTestAccount()
			a.Type = AccountTypeOAuth
			delete(a.Credentials, "api_key")
			a.Credentials["access_token"] = "oauth-token"
			a.Credentials["refresh_token"] = "refresh-token"
			a.Credentials["expires_at"] = time.Now().Add(2 * time.Hour).Format(time.RFC3339)
			a.Credentials["chatgpt_account_id"] = "chatgpt-account-1"
			return a
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forwardAnthropicStopBody(t, tc.account(), tc.wantStop)
		})
	}
}

// forwardAnthropicStopBody 发一条带 stop_sequences 的 Messages 请求，断言上游
// Responses 请求体里是否存在 stop 字段（以及映射值）。
func forwardAnthropicStopBody(t *testing.T, account *Account, wantStop bool) {
	t.Helper()
	body := []byte(`{"model":"gpt-5.5","max_tokens":32,"stop_sequences":["END","STOP"],"messages":[{"role":"user","content":"hi"}],"stream":false}`)
	responseBody := "data: " + `{"type":"response.completed","response":{"id":"resp_stop","object":"response","model":"gpt-5.5","status":"completed","output":[{"type":"message","id":"msg_stop","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\ndata: [DONE]\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(responseBody)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	recorder := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(recorder)
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(body))).WithContext(context.Background())

	result, err := svc.ForwardAsAnthropic(context.Background(), ginContext, account, body, "", "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.NotEmpty(t, upstream.requests)
	require.True(t, strings.HasSuffix(upstream.lastReq.URL.Path, "/responses"), upstream.lastReq.URL.String())
	if wantStop {
		require.Equal(t, `["END","STOP"]`, gjson.GetBytes(upstream.lastBody, "stop").Raw)
	} else {
		require.False(t, gjson.GetBytes(upstream.lastBody, "stop").Exists(), "stop 不应出现在上游请求体: %s", string(upstream.lastBody))
	}
}
