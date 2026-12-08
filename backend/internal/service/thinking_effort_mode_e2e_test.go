//go:build unit

// FORK: 聚合中转账号级「思考档位」的端到端验证。真的调用三个入站转发入口，
// 断言发到上游的请求体里档位字段符合三档语义：
//   - 不发送：上游 body 里没有任何档位字段
//   - 原样发送：客户端给的档位原样出现在上游 body 里
//   - 自动：不改动（另有单元测试覆盖）
package service

import (
	"context"
	"errors"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// agHubThinkingAccount 构造三协议全声明的聚合中转账号。
func agHubThinkingAccount(mode string) *Account {
	extra := map[string]any{}
	if mode != "" {
		extra[AccountExtraThinkingEffortMode] = mode
	}
	return &Account{
		ID:          3354,
		Name:        "ag-hub-thinking",
		Platform:    PlatformAggregateHub,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Extra:       extra,
		Credentials: map[string]any{
			"api_key":           "sk-ag-hub",
			"account_mode":      AccountModePayG,
			"api_protocols":     []any{APIProtocolChatCompletions, APIProtocolResponses, APIProtocolAnthropic},
			"fallback_protocol": APIProtocolChatCompletions,
			"api_base_urls": map[string]any{
				APIProtocolChatCompletions: "http://relay.example",
				APIProtocolResponses:       "http://relay.example",
				APIProtocolAnthropic:       "http://relay.example",
			},
		},
	}
}

func agHubThinkingUpstream() (*httpUpstreamRecorder, *OpenAIGatewayService) {
	gin.SetMode(gin.TestMode)
	upstream := &httpUpstreamRecorder{err: errors.New("stop after capture")}
	return upstream, &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
}

// assertNoReasoningEffort 断言上游 body 里三条路径都没有档位字段。
func assertNoReasoningEffort(t *testing.T, body []byte) {
	t.Helper()
	for _, path := range reasoningEffortBodyPaths {
		require.Falsef(t, gjson.GetBytes(body, path).Exists(), "上游 body 不该有 %s：%s", path, string(body))
	}
}

// 不发送 × chat 入站：客户端带的 reasoning_effort 不能出现在上游。
func TestAgHubThinkingEffort_OffOmitsOnChatInbound(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.ForwardAsChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/chat/completions", body), agHubThinkingAccount(ThinkingEffortModeOff), body, "", "")

	require.Error(t, err)
	assertNoReasoningEffort(t, upstream.lastBody)
}

// 不发送 × messages 入站：output_config.effort 与 thinking 一并被摘掉。
func TestAgHubThinkingEffort_OffOmitsOnMessagesInbound(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","output_config":{"effort":"max"},"thinking":{"type":"enabled","budget_tokens":32000},"messages":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.ForwardAsAnthropic(context.Background(), adaptiveProtocolTestContext("/v1/messages", body), agHubThinkingAccount(ThinkingEffortModeOff), body, "", "")

	require.Error(t, err)
	assertNoReasoningEffort(t, upstream.lastBody)
}

// 不发送 × responses 入站：reasoning.effort 被摘掉，reasoning 空壳连壳删。
func TestAgHubThinkingEffort_OffOmitsOnResponsesInbound(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","reasoning":{"effort":"high"},"input":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.Forward(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), agHubThinkingAccount(ThinkingEffortModeOff), body)

	require.Error(t, err)
	assertNoReasoningEffort(t, upstream.lastBody)
	require.False(t, gjson.GetBytes(upstream.lastBody, "reasoning").Exists())
}

// 原样发送 × chat 入站：客户端要的 xhigh 原样到上游，不折成 high。
func TestAgHubThinkingEffort_PassthroughKeepsChatTier(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.ForwardAsChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/chat/completions", body), agHubThinkingAccount(ThinkingEffortModePassthrough), body, "", "")

	require.Error(t, err)
	require.Equal(t, "xhigh", gjson.GetBytes(upstream.lastBody, "reasoning_effort").String())
}

// 原样发送 × messages 入站转 chat 上游：max 不被转换层折成 xhigh。
func TestAgHubThinkingEffort_PassthroughKeepsMessagesTier(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.ForwardAsAnthropic(context.Background(), adaptiveProtocolTestContext("/v1/messages", body), agHubThinkingAccount(ThinkingEffortModePassthrough), body, "", "")

	require.Error(t, err)
	t.Logf("upstream body: %s", string(upstream.lastBody))
	// messages 入站可能零转换直通 anthropic（output_config.effort）、转成 chat
	// （reasoning_effort）或 responses（reasoning.effort），三条路径都接受。
	got := ""
	for _, path := range reasoningEffortBodyPaths {
		if v := gjson.GetBytes(upstream.lastBody, path).String(); v != "" {
			got = v
			break
		}
	}
	require.Equal(t, "max", got)
}

// 自动档：客户端档位维持现有归一化行为，不被账号级逻辑改写。
func TestAgHubThinkingEffort_AutoLeavesTierForNormalization(t *testing.T) {
	upstream, svc := agHubThinkingUpstream()
	body := []byte(`{"model":"m","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}],"stream":false}`)

	_, err := svc.ForwardAsChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/chat/completions", body), agHubThinkingAccount(""), body, "", "")

	require.Error(t, err)
	require.Equal(t, "medium", gjson.GetBytes(upstream.lastBody, "reasoning_effort").String())
}
