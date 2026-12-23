//go:build unit

// FORK: CC 回退共享管线 usage 一致性与 R→R 剔除 stop 的回归用例（二开新增）。
package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestReadCCUpstreamJSONResponse_UnrecognizedUsageClearedFromClientResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl_u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`)),
	}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	ccResp, usage, err := svc.readCCUpstreamJSONResponse(c, resp, rawChatCompletionsTestAccount(), "gpt-5.4", writeOpenAIResponsesFallbackError)
	require.NoError(t, err)
	require.Nil(t, ccResp.Usage, "不可识别 usage 不得保留在客户端可见响应里")
	require.Zero(t, usage.InputTokens)
	require.Zero(t, usage.OutputTokens)
}

func TestReadCCUpstreamJSONResponse_MalformedNestedUsageBillsRecognizedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl_u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":"oops"}}}`)),
	}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	ccResp, usage, err := svc.readCCUpstreamJSONResponse(c, resp, rawChatCompletionsTestAccount(), "gpt-5.4", writeOpenAIResponsesFallbackError)
	require.NoError(t, err)
	require.Equal(t, 10, usage.InputTokens, "嵌套字段畸形不影响顶层 token 计费")
	require.Equal(t, 5, usage.OutputTokens)
	require.NotNil(t, ccResp.Usage, "剥离重试成功后计费值必须回填进客户端可见 usage")
	require.Equal(t, 10, ccResp.Usage.PromptTokens)
	require.Equal(t, 5, ccResp.Usage.CompletionTokens)
}

func TestReadCCUpstreamJSONResponse_MalformedTopLevelUsageStillZero(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl_u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":"abc","completion_tokens":"def","total_tokens":999}}`)),
	}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	ccResp, usage, err := svc.readCCUpstreamJSONResponse(c, resp, rawChatCompletionsTestAccount(), "gpt-5.4", writeOpenAIResponsesFallbackError)
	require.NoError(t, err)
	require.Zero(t, usage.InputTokens, "顶层 token 字段全为字符串时按缺失处理，不得计费")
	require.Zero(t, usage.OutputTokens)
	require.Nil(t, ccResp.Usage, "客户端可见 usage 必须与计费一致")
}

func TestReadCCUpstreamJSONResponse_MalformedNestedUsageInEnvelopeBillsRecognizedTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"success":true,"data":{"id":"chatcmpl_u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":"oops"}}}}}`)),
	}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	ccResp, usage, err := svc.readCCUpstreamJSONResponse(c, resp, rawChatCompletionsTestAccount(), "gpt-5.4", writeOpenAIResponsesFallbackError)
	require.NoError(t, err)
	require.Equal(t, 10, usage.InputTokens, "信封形态嵌套畸形同样按原始 body 计费")
	require.Equal(t, 5, usage.OutputTokens)
	require.NotNil(t, ccResp.Usage)
	require.Equal(t, 10, ccResp.Usage.PromptTokens)
	require.Equal(t, 5, ccResp.Usage.CompletionTokens)
}

func TestCCFallbackStream_MalformedUsageKeepsClientAndBillingConsistent(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":"bad"}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(inbound, func(t *testing.T) {
			rec, result, err := runCCFallbackStream(t, inbound, upstreamBody, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Zero(t, result.Usage.InputTokens, "畸形 usage 剥离后计费应为 0")
			require.Zero(t, result.Usage.OutputTokens)
			require.NotContains(t, rec.Body.String(), `"input_tokens":10`, "客户端可见 usage 必须与计费一致")
			require.NotContains(t, rec.Body.String(), `"prompt_tokens":10`)
		})
	}
}

func TestForward_R2RStopGateByResponsesUpstream(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stop":["END"],"stream":false}`)
	for _, tc := range []struct {
		name     string
		account  *Account
		wantStop bool
	}{
		{
			name: "official OpenAI APIKey strips stop",
			account: &Account{
				ID: 231, Name: "openai-official", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "sk-openai"},
				Extra:       map[string]any{"openai_responses_supported": true},
			},
			wantStop: false,
		},
		{
			name: "third-party compatible keeps stop",
			account: &Account{
				ID: 232, Name: "commandcode", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: map[string]any{"api_key": "sk-cc", "base_url": "https://api.commandcode.ai/provider/v1"},
				Extra:       map[string]any{"openai_responses_supported": true},
			},
			wantStop: true,
		},
		{
			name: "Codex OAuth strips stop",
			account: &Account{
				ID: 233, Name: "codex-oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
			},
			wantStop: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, upstream, err := r2rRunForwardCaptureUpstream(t, tc.account, body)
			require.Error(t, err)
			require.Equal(t, tc.wantStop, gjson.GetBytes(upstream.lastBody, "stop").Exists(), "stop 门控: %s", upstream.lastBody)
		})
	}
}
