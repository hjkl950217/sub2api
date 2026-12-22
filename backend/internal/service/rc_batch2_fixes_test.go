//go:build unit

// FORK: R→C 请求侧协议修复回归用例（采样参数门控、refusal 历史映射、usage 明细）。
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

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesChatFallback_SamplingParamsGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name         string
		model        string
		effort       string
		wantTempKept bool
	}{
		{name: "gpt-5.4 reasoning model strips", model: "gpt-5.4", wantTempKept: false},
		{name: "gpt-6.1-sol strips", model: "gpt-6.1-sol", wantTempKept: false},
		{name: "gpt-6-sol none keeps", model: "gpt-6-sol", effort: "none", wantTempKept: true},
		{name: "non reasoning keeps", model: "deepseek-chat", wantTempKept: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reasoning := ""
			if tc.effort != "" {
				reasoning = `,"reasoning":{"effort":"` + tc.effort + `"}`
			}
			body := []byte(`{"model":"` + tc.model + `","input":"hello","stream":false,"temperature":0.7,"top_p":0.9` + reasoning + `}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"id":"chatcmpl_samp","object":"chat.completion","model":"` + tc.model + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
				)),
			}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			_, err := svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
			require.NoError(t, err)
			require.Equal(t, tc.wantTempKept, gjson.GetBytes(upstream.lastBody, "temperature").Exists(), "temperature: %s", upstream.lastBody)
			require.Equal(t, tc.wantTempKept, gjson.GetBytes(upstream.lastBody, "top_p").Exists(), "top_p: %s", upstream.lastBody)
		})
	}
}

func TestResponsesToChatCompletionsRequest_RefusalHistoryMapsToChatMessage(t *testing.T) {
	input := json.RawMessage(`[{"role":"user","content":"hi"},{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that."}]},{"role":"user","content":"ok"}]`)
	out, err := apicompat.ResponsesToChatCompletionsRequest(&apicompat.ResponsesRequest{
		Model: "deepseek-chat",
		Input: input,
	})
	require.NoError(t, err)
	var assistant *apicompat.ChatMessage
	for i := range out.Messages {
		if out.Messages[i].Role == "assistant" {
			assistant = &out.Messages[i]
		}
	}
	require.NotNil(t, assistant)
	require.Equal(t, "I cannot help with that.", assistant.Refusal)
}

func TestChatUsageToResponsesUsage_DetailsAndDeepSeekCacheHit(t *testing.T) {
	hit := 800
	out := apicompat.ChatUsageToResponsesUsage(&apicompat.ChatUsage{
		PromptTokens:         1200,
		CompletionTokens:     30,
		TotalTokens:          1230,
		PromptCacheHitTokens: &hit,
		CompletionTokensDetails: &apicompat.ChatTokenDetails{
			ReasoningTokens: 12,
			AudioTokens:     3,
		},
	})
	require.NotNil(t, out)
	require.NotNil(t, out.InputTokensDetails)
	require.Equal(t, 800, out.InputTokensDetails.CachedTokens)
	require.NotNil(t, out.OutputTokensDetails)
	require.Equal(t, 12, out.OutputTokensDetails.ReasoningTokens)
	require.Equal(t, 3, out.OutputTokensDetails.AudioTokens)
}

func TestResponsesChatFallback_RejectsPreviousResponseIDAndItemReference(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "previous_response_id",
			body: `{"model":"gpt-5.4","input":"hello","previous_response_id":"resp_abc"}`,
			want: "previous_response_id is not supported",
		},
		{
			name: "item_reference",
			body: `{"model":"gpt-5.4","input":[{"type":"item_reference","id":"msg_1"}]}`,
			want: "item_reference is not supported",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(tc.body)))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl_x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)),
			}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			_, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), c, forceChatResponsesFallbackAccount(), []byte(tc.body), time.Now())
			require.Error(t, err)
			require.Contains(t, rec.Body.String(), tc.want)
			require.Nil(t, upstream.lastReq, "拒绝前不得向上游发请求")
		})
	}
}
