//go:build unit

// FORK: M→R ForwardAsAnthropic 出站 text.verbosity 按上游模型能力与官方端点门控的用例。

package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMToR_ForwardAsAnthropic_TextVerbosityGating(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name     string
		account  func() *Account
		model    string
		wantText bool
	}{
		{
			name: "official api key gpt-5.4 keeps medium verbosity",
			account: func() *Account {
				return &Account{
					ID:          201,
					Name:        "openai-official-v54",
					Platform:    PlatformOpenAI,
					Type:        AccountTypeAPIKey,
					Concurrency: 1,
					Credentials: map[string]any{
						"api_key":  "sk-test",
						"base_url": "https://api.openai.com/v1",
					},
				}
			},
			model:    "gpt-5.4",
			wantText: true,
		},
		{
			name: "codex oauth gpt-5.4 keeps medium verbosity",
			account: func() *Account {
				return &Account{
					ID:          202,
					Name:        "openai-oauth-v54",
					Platform:    PlatformOpenAI,
					Type:        AccountTypeOAuth,
					Concurrency: 1,
					Credentials: map[string]any{
						"access_token":       "oauth-token",
						"chatgpt_account_id": "chatgpt-acc",
					},
				}
			},
			model:    "gpt-5.4",
			wantText: true,
		},
		{
			name: "official api key gpt-4o drops verbosity",
			account: func() *Account {
				return &Account{
					ID:          203,
					Name:        "openai-official-gpt4o",
					Platform:    PlatformOpenAI,
					Type:        AccountTypeAPIKey,
					Concurrency: 1,
					Credentials: map[string]any{
						"api_key":  "sk-test",
						"base_url": "https://api.openai.com/v1",
					},
				}
			},
			model:    "gpt-4o",
			wantText: false,
		},
		{
			name: "third party api key gpt-5.5 drops verbosity",
			account: func() *Account {
				return &Account{
					ID:          204,
					Name:        "third-party-v55",
					Platform:    PlatformOpenAI,
					Type:        AccountTypeAPIKey,
					Concurrency: 1,
					Credentials: map[string]any{
						"api_key":  "sk-test",
						"base_url": "http://upstream.example",
					},
				}
			},
			model:    "gpt-5.5",
			wantText: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_verbosity", tc.model)}
			svc := &OpenAIGatewayService{
				httpUpstream: upstream,
				cfg:          rawChatCompletionsTestConfig(),
			}
			body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":false}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")

			result, err := svc.ForwardAsAnthropic(context.Background(), c, tc.account(), body, "", tc.model)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotEmpty(t, upstream.requests)
			if tc.wantText {
				require.Equal(t, "medium", gjson.GetBytes(upstream.lastBody, "text.verbosity").String(), "body: %s", string(upstream.lastBody))
			} else {
				require.False(t, gjson.GetBytes(upstream.lastBody, "text.verbosity").Exists(), "text.verbosity 不应发往该上游: %s", string(upstream.lastBody))
			}
		})
	}
}
