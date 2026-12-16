//go:build unit

// FORK: responses / CC 入站经国产供应商原生 Anthropic 路径时 DeepSeek thinking 补位的单测（新增文件，非上游改动）。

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

// responses 与 CC 两条「入站 → 国产供应商原生 Anthropic 端点」路径的
// DeepSeek thinking 补位：DeepSeek 官方账号 + thinking 启用时，给缺 thinking
// 的 assistant tool_use 历史在 content 首位补单个空格占位 thinking 块；
// 非 DeepSeek 账号和 thinking 关闭时不改请求体。

func nativeBridgeTestContext(t *testing.T, path string, body []byte) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return c
}

func runResponsesViaNativeAnthropicForTest(t *testing.T, account *Account, body []byte) []byte {
	t.Helper()
	upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	c := nativeBridgeTestContext(t, "/v1/responses", body)
	_, err := svc.forwardResponsesViaNativeAnthropic(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotEmpty(t, upstream.lastBody)
	return upstream.lastBody
}

func runChatCompletionsViaNativeAnthropicForTest(t *testing.T, account *Account, body []byte) []byte {
	t.Helper()
	upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	c := nativeBridgeTestContext(t, "/v1/chat/completions", body)
	_, err := svc.forwardChatCompletionsViaNativeAnthropic(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotEmpty(t, upstream.lastBody)
	return upstream.lastBody
}

// toolUseAssistantContent 返回请求体里第一条带 tool_use 的 assistant 消息的 content 数组。
func toolUseAssistantContent(t *testing.T, body []byte) []gjson.Result {
	t.Helper()
	for _, msg := range gjson.GetBytes(body, "messages").Array() {
		if msg.Get("role").String() != "assistant" {
			continue
		}
		content := msg.Get("content")
		if !content.IsArray() {
			continue
		}
		for _, block := range content.Array() {
			if block.Get("type").String() == "tool_use" {
				return content.Array()
			}
		}
	}
	t.Fatalf("未找到带 tool_use 的 assistant 历史消息: %s", string(body))
	return nil
}

func requireNoThinkingBlocks(t *testing.T, body []byte) {
	t.Helper()
	for _, msg := range gjson.GetBytes(body, "messages").Array() {
		content := msg.Get("content")
		if !content.IsArray() {
			continue
		}
		for _, block := range content.Array() {
			switch block.Get("type").String() {
			case "thinking", "redacted_thinking":
				t.Fatalf("不应补 thinking 块，实际请求体: %s", string(body))
			}
		}
	}
}

func assertToolUseHistoryBackfilled(t *testing.T, body []byte) {
	t.Helper()
	content := toolUseAssistantContent(t, body)
	require.GreaterOrEqual(t, len(content), 2, "补位后 content 至少有 thinking + tool_use: %s", string(body))
	require.Equal(t, "thinking", content[0].Get("type").String(), "占位 thinking 块必须位于 content 首位")
	require.Equal(t, " ", content[0].Get("thinking").String(), "占位 thinking 必须是非空单空格")
	require.Equal(t, "tool_use", content[1].Get("type").String())
}

func responsesBridgeToolUseBody(model, effort string) []byte {
	return []byte(`{"model":"` + model + `","reasoning":{"effort":"` + effort + `"},"stream":false,"input":[` +
		`{"role":"user","content":"hi"},` +
		`{"type":"function_call","call_id":"call_1","name":"exec","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"},` +
		`{"role":"user","content":"continue"}]}`)
}

func chatCompletionsBridgeToolUseBody(model, effort string) []byte {
	return []byte(`{"model":"` + model + `","reasoning_effort":"` + effort + `","stream":false,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"exec","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"ok"},` +
		`{"role":"user","content":"continue"}]}`)
}

func TestForwardResponsesViaNativeAnthropic_DeepSeekThinkingRepair(t *testing.T) {
	t.Run("deepseek_official_thinking_enabled_backfills_tool_use_history", func(t *testing.T) {
		body := responsesBridgeToolUseBody("deepseek-flash", "high")
		upstreamBody := runResponsesViaNativeAnthropicForTest(t, deepSeekAnthropicOfficialAccount(), body)
		assertToolUseHistoryBackfilled(t, upstreamBody)
	})

	t.Run("non_deepseek_account_untouched", func(t *testing.T) {
		body := responsesBridgeToolUseBody("deepseek-flash", "high")
		upstreamBody := runResponsesViaNativeAnthropicForTest(t, nativeAnthropicTestAccount(), body)
		requireNoThinkingBlocks(t, upstreamBody)
	})

	t.Run("deepseek_official_thinking_disabled_untouched", func(t *testing.T) {
		// haiku-5-5 + effort none 经 Responses→Anthropic 转换产出 thinking.type=disabled。
		body := responsesBridgeToolUseBody("claude-haiku-5-5", "none")
		upstreamBody := runResponsesViaNativeAnthropicForTest(t, deepSeekAnthropicOfficialAccount(), body)
		requireNoThinkingBlocks(t, upstreamBody)
	})
}

func TestForwardChatCompletionsViaNativeAnthropic_DeepSeekThinkingRepair(t *testing.T) {
	t.Run("deepseek_official_thinking_enabled_backfills_tool_use_history", func(t *testing.T) {
		body := chatCompletionsBridgeToolUseBody("deepseek-flash", "high")
		upstreamBody := runChatCompletionsViaNativeAnthropicForTest(t, deepSeekAnthropicOfficialAccount(), body)
		assertToolUseHistoryBackfilled(t, upstreamBody)
	})

	t.Run("non_deepseek_account_untouched", func(t *testing.T) {
		body := chatCompletionsBridgeToolUseBody("deepseek-flash", "high")
		upstreamBody := runChatCompletionsViaNativeAnthropicForTest(t, nativeAnthropicTestAccount(), body)
		requireNoThinkingBlocks(t, upstreamBody)
	})

	t.Run("deepseek_official_thinking_disabled_untouched", func(t *testing.T) {
		body := chatCompletionsBridgeToolUseBody("claude-haiku-5-5", "none")
		upstreamBody := runChatCompletionsViaNativeAnthropicForTest(t, deepSeekAnthropicOfficialAccount(), body)
		requireNoThinkingBlocks(t, upstreamBody)
	})
}
