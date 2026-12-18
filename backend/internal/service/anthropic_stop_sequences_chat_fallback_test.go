//go:build unit

// FORK: M→C force-chat 直桥把 Anthropic stop_sequences 透传为 Chat Completions stop 的出站用例。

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

func TestForwardAsAnthropic_ForceChatCompletionsMapsStopSequences(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name     string
		body     string
		wantStop string
	}{
		{
			name:     "stop_sequences mapped to stop",
			body:     `{"model":"gpt-5.4","max_tokens":16,"stop_sequences":["END","STOP"],"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			wantStop: `["END","STOP"]`,
		},
		{
			name:     "single stop sequence mapped to stop array",
			body:     `{"model":"gpt-5.4","max_tokens":16,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			wantStop: `["END"]`,
		},
		{
			name:     "only empty stop sequence omitted",
			body:     `{"model":"gpt-5.4","max_tokens":16,"stop_sequences":[""],"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			wantStop: "",
		},
		{
			name:     "no stop_sequences omitted",
			body:     `{"model":"gpt-5.4","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			wantStop: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")

			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"id":"chatcmpl_stop","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
				)),
			}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

			result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.True(t, strings.HasSuffix(upstream.lastReq.URL.Path, "/v1/chat/completions"), upstream.lastReq.URL.String())
			if tc.wantStop != "" {
				require.Equal(t, tc.wantStop, gjson.GetBytes(upstream.lastBody, "stop").Raw)
			} else {
				require.False(t, gjson.GetBytes(upstream.lastBody, "stop").Exists(), "不应向上游发送 stop: %s", string(upstream.lastBody))
			}
		})
	}
}
