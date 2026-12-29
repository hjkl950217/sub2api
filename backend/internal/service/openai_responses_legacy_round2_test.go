// FORK: legacy messages 入口的 Anthropic 扩展内容块、Chat-only 顶层字段剥离与 file_id 下游保留回归测试。

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIResponsesLegacyIngressAssistantThinkingPreservesSignature(t *testing.T) {
	// FORK: Claude 目标保留 anthropic-thinking-v1 信封（R→M 回放需要）；GPT 目标只留 summary。
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[` +
		`{"role":"user","content":"think"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"step one","signature":"sig_abc"},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(3), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String())
	require.True(t, strings.HasPrefix(gjson.GetBytes(normalized, "input.1.encrypted_content").String(), "anthropic-thinking-v1:"),
		"thinking 签名必须保存为 reasoning.encrypted_content 信封：%s", normalized)

	var responsesReq apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(normalized, &responsesReq))
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	require.NoError(t, err)
	found := false
	for _, msg := range anthropicReq.Messages {
		var blocks []apicompat.AnthropicContentBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type == "thinking" && block.Thinking == "step one" && block.Signature == "sig_abc" {
				found = true
			}
		}
	}
	require.True(t, found, "thinking 签名必须经信封回传到 Anthropic 请求：%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressAssistantThinkingGPTTargetDropsForeignSignature(t *testing.T) {
	// FORK: GPT 推理目标不接收 Anthropic 信封，外来签名丢弃 encrypted_content 仅留 summary。
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"think"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"step one","signature":"sig_abc"},` +
		`{"type":"redacted_thinking","data":"opaque_redacted"},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(normalized), "anthropic-thinking-v1:", "GPT 目标不得携带 Anthropic 信封：%s", normalized)
	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "input.1.encrypted_content").Exists(), "%s", normalized)
	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.2.type").String(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "input.2.encrypted_content").Exists(), "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressAssistantRedactedThinkingAndWebSearchBlocks(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"plan","signature":"sig_1"},` +
		`{"type":"redacted_thinking","data":"opaque_redacted"},` +
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"golang generics"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://go.dev/doc","title":"Generics"}]},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(5), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)

	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "plan", gjson.GetBytes(normalized, "input.1.summary.0.text").String())
	require.True(t, strings.HasPrefix(gjson.GetBytes(normalized, "input.1.encrypted_content").String(), "anthropic-thinking-v1:"))

	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.2.type").String())
	require.True(t, strings.HasPrefix(gjson.GetBytes(normalized, "input.2.encrypted_content").String(), "anthropic-thinking-v1:"))
	require.True(t, gjson.GetBytes(normalized, "input.2.summary").IsArray(), "redacted_thinking 的 reasoning 项应带 summary 数组：%s", normalized)
	require.Equal(t, int64(0), gjson.GetBytes(normalized, "input.2.summary.#").Int())

	require.Equal(t, "web_search_call", gjson.GetBytes(normalized, "input.3.type").String(), "%s", normalized)
	require.Equal(t, "ws_legacy_srvtoolu_1", gjson.GetBytes(normalized, "input.3.id").String(), "%s", normalized)
	require.Equal(t, "completed", gjson.GetBytes(normalized, "input.3.status").String())
	require.Equal(t, "search", gjson.GetBytes(normalized, "input.3.action.type").String())
	require.Equal(t, "golang generics", gjson.GetBytes(normalized, "input.3.action.query").String())
	require.Contains(t, gjson.GetBytes(normalized, "input.3.action.sources").Raw, "https://go.dev/doc")
	require.Equal(t, "assistant", gjson.GetBytes(normalized, "input.4.role").String())
	require.Equal(t, "answer", gjson.GetBytes(normalized, "input.4.content.0.text").String())

	// 回传 Anthropic 链路时，签名 thinking / redacted_thinking / 搜索块都应还原。
	var responsesReq apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(normalized, &responsesReq))
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, msg := range anthropicReq.Messages {
		var blocks []apicompat.AnthropicContentBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			switch block.Type {
			case "thinking":
				if block.Signature == "sig_1" {
					seen["thinking"] = true
				}
			case "redacted_thinking":
				if block.Data == "opaque_redacted" {
					seen["redacted_thinking"] = true
				}
			case "server_tool_use":
				if block.Name == "web_search" {
					seen["server_tool_use"] = true
				}
			case "web_search_tool_result":
				if block.ToolUseID != "" {
					seen["web_search_tool_result"] = true
				}
			}
		}
	}
	require.True(t, seen["thinking"], "thinking 块未回传到 Anthropic 请求")
	require.True(t, seen["redacted_thinking"], "redacted_thinking 块未回传到 Anthropic 请求")
	require.True(t, seen["server_tool_use"], "server_tool_use 块未回传到 Anthropic 请求")
	require.True(t, seen["web_search_tool_result"], "web_search_tool_result 块未回传到 Anthropic 请求")
}

func TestNormalizeOpenAIResponsesLegacyIngressUnmappedAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"run"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srv_1","name":"code_execution","input":{"code":"print(1)"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_missing","content":[{"type":"web_search_result","url":"https://example.com/result","title":"Example Result"}]},` +
		`{"type":"text","text":"done"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)

	assistant := gjson.GetBytes(normalized, "input.1.content")
	require.True(t, assistant.IsArray(), "%s", normalized)
	var text strings.Builder
	for _, part := range assistant.Array() {
		_, _ = text.WriteString(part.Get("text").String())
	}
	require.Contains(t, text.String(), "code_execution")
	require.Contains(t, text.String(), "print(1)")
	require.Contains(t, text.String(), "Example Result")
	require.Contains(t, text.String(), "https://example.com/result")
	require.Contains(t, text.String(), "done")
}

func TestNormalizeOpenAIResponsesLegacyIngressToolResultToolReference(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{"query":"WebFetch"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` +
		`{"type":"text","text":"found"},` +
		`{"type":"tool_reference","tool_name":"WebFetch"}` +
		`]}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"ToolSearch","input":{"query":"Bash"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"tool_reference","tool_name":"Bash"}]}]}` +
		`]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "function_call", gjson.GetBytes(normalized, "input.0.type").String())
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.1.type").String())
	require.Equal(t, "found[tool_reference: WebFetch]", gjson.GetBytes(normalized, "input.1.output").String(), "%s", normalized)
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.3.type").String())
	require.Equal(t, "[tool_reference: Bash]", gjson.GetBytes(normalized, "input.3.output").String(), "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressStripsChatOnlyTopLevelFields(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "messages_only",
			body: `{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"}],"frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"top_logprobs":2,"temperature":0.3,"top_p":0.9,"truncation":"auto"}`,
		},
		{
			name: "merged_input",
			body: `{"model":"gpt-4.1","input":"latest","messages":[{"role":"user","content":"earlier"}],"frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"top_logprobs":2,"temperature":0.3,"top_p":0.9,"truncation":"auto"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			for _, key := range []string{"frequency_penalty", "presence_penalty", "logprobs", "seed", "stream_options"} {
				require.False(t, gjson.GetBytes(normalized, key).Exists(), "%s 不应带到 Responses 上游：%s", key, normalized)
			}
			require.Equal(t, int64(2), gjson.GetBytes(normalized, "top_logprobs").Int(), "%s", normalized)
			require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
			require.Equal(t, 0.9, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
			require.Equal(t, "auto", gjson.GetBytes(normalized, "truncation").String(), "%s", normalized)
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressReasoningModelStripsSampling(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"temperature":0.4,"top_p":0.8,"reasoning_effort":"high","frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true}}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "temperature").Exists(), "推理模型不能带 temperature：%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "top_p").Exists(), "推理模型不能带 top_p：%s", normalized)
	require.Equal(t, "high", gjson.GetBytes(normalized, "reasoning.effort").String())
	require.Equal(t, "auto", gjson.GetBytes(normalized, "reasoning.summary").String())
	for _, key := range []string{"frequency_penalty", "presence_penalty", "logprobs", "seed", "stream_options"} {
		require.False(t, gjson.GetBytes(normalized, key).Exists(), "%s 不应带到 Responses 上游：%s", key, normalized)
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressFileIDSourcesReachAnthropicRequest(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"file","file_id":"file_img"}},` +
		`{"type":"document","title":"spec.pdf","source":{"type":"file","file_id":"file_doc"}}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "input_image", gjson.GetBytes(normalized, "input.0.content.0.type").String())
	require.Equal(t, "file_img", gjson.GetBytes(normalized, "input.0.content.0.file_id").String())
	require.Equal(t, "input_file", gjson.GetBytes(normalized, "input.0.content.1.type").String())
	require.Equal(t, "file_doc", gjson.GetBytes(normalized, "input.0.content.1.file_id").String())

	var responsesReq apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(normalized, &responsesReq))
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	require.NoError(t, err)
	require.Len(t, anthropicReq.Messages, 1, "file_id 引用不能在 downstream 整条消息丢失")
	content := string(anthropicReq.Messages[0].Content)
	require.Contains(t, content, `"type":"image"`)
	require.Contains(t, content, `"type":"file"`)
	require.Contains(t, content, `"file_id":"file_img"`)
	require.Contains(t, content, `"type":"document"`)
	require.Contains(t, content, `"file_id":"file_doc"`)
}

func TestForwardAsResponsesLegacyFileIDSourcesReachAnthropicUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"public-claude","messages":[{"role":"user","content":[` +
		`{"type":"image","source":{"type":"file","file_id":"file_img"}},` +
		`{"type":"document","title":"spec.pdf","source":{"type":"file","file_id":"file_doc"}}` +
		`]}]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(legacyRound2AnthropicStream())),
		},
	}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:       1,
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "fixture-key",
			"model_mapping": map[string]any{"public-claude": "claude-sonnet-4-6"},
		},
	}
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	upstreamBody := string(upstream.lastBody)
	require.Contains(t, upstreamBody, `"type":"image"`)
	require.Contains(t, upstreamBody, `"file_id":"file_img"`)
	require.Contains(t, upstreamBody, `"type":"document"`)
	require.Contains(t, upstreamBody, `"file_id":"file_doc"`)
}

func TestForwardAsResponsesStripsSyntheticWebSearchCallHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"public-claude","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},` +
		`{"type":"web_search_call","id":"ws_native_1","status":"completed","action":{"type":"search","query":"q","sources":[{"type":"url","url":"https://example.com/native"}]}},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer-keep"}]}` +
		`]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(legacyRound2AnthropicStream())),
		},
	}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:       1,
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "fixture-key",
			"model_mapping": map[string]any{"public-claude": "claude-sonnet-4-6"},
		},
	}
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	upstreamBody := string(upstream.lastBody)
	require.NotContains(t, upstreamBody, `"server_tool_use"`, "仿真 web_search_call 历史必须经 FilterWebSearchHistoryBlocks 剥离：%s", upstreamBody)
	require.NotContains(t, upstreamBody, `"web_search_tool_result"`, "仿真 web_search_call 历史必须经 FilterWebSearchHistoryBlocks 剥离：%s", upstreamBody)
	require.NotContains(t, upstreamBody, "srvtoolu_ws_", "仿真前缀 ID 不能发往 Anthropic 上游：%s", upstreamBody)
	require.Contains(t, upstreamBody, "answer-keep", "剥离搜索块后答案文本必须保留：%s", upstreamBody)
}

func TestForwardAsResponsesLegacyWebSearchCallIDSourcesReachAnthropicUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := `{"model":"public-claude","messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_abc","name":"web_search","input":{"query":"golang"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_abc","content":[{"type":"web_search_result","url":"https://go.dev/doc","title":"Generics"}]},` +
		`{"type":"text","text":"answer-legacy"}` +
		`]}]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(legacyRound2AnthropicStream())),
		},
	}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:       1,
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "fixture-key",
			"model_mapping": map[string]any{"public-claude": "claude-sonnet-4-6"},
		},
	}
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	upstreamBody := string(upstream.lastBody)
	require.Contains(t, upstreamBody, `"type":"server_tool_use"`, "legacy 真实搜索块在 anthropic-strict 上游不能误删：%s", upstreamBody)
	require.Contains(t, upstreamBody, `"type":"web_search_tool_result"`, "legacy 真实搜索块在 anthropic-strict 上游不能误删：%s", upstreamBody)
	require.Contains(t, upstreamBody, `"srvtoolu_abc"`, "legacy ws_legacy_ ID 必须还原成原始 srvtoolu_ ID：%s", upstreamBody)
	require.Contains(t, upstreamBody, "answer-legacy", "%s", upstreamBody)
}

func TestNormalizeOpenAIResponsesLegacyIngressNonMessagesBranchesStripChatOnlyTopLevelFields(t *testing.T) {
	chatOnlyKeys := []string{"frequency_penalty", "presence_penalty", "logprobs", "seed", "stream_options", "logit_bias", "n", "max_tokens"}
	cases := []struct {
		name         string
		body         string
		wantInput    string
		wantInputMap string
		wantNoInput  bool
	}{
		{
			name:      "prompt_alias",
			body:      `{"model":"gpt-4.1","prompt":"hello","frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"logit_bias":{"1":2},"n":2,"max_tokens":64,"temperature":0.3,"top_p":0.9,"truncation":"auto"}`,
			wantInput: "hello",
		},
		{
			name:        "empty_messages",
			body:        `{"model":"gpt-4.1","messages":[],"frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"logit_bias":{"1":2},"n":2,"max_tokens":64,"temperature":0.3,"top_p":0.9,"truncation":"auto"}`,
			wantNoInput: true,
		},
		{
			name:         "unmergeable_input",
			body:         `{"model":"gpt-4.1","input":{"keep":"native"},"messages":[{"role":"user","content":"dropped"}],"frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"logit_bias":{"1":2},"n":2,"max_tokens":64,"temperature":0.3,"top_p":0.9,"truncation":"auto"}`,
			wantInputMap: "native",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			require.False(t, gjson.GetBytes(normalized, "messages").Exists(), "%s", normalized)
			for _, key := range chatOnlyKeys {
				require.False(t, gjson.GetBytes(normalized, key).Exists(), "%s 不应带到 Responses 上游：%s", key, normalized)
			}
			require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
			require.Equal(t, 0.9, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
			require.Equal(t, "auto", gjson.GetBytes(normalized, "truncation").String(), "%s", normalized)
			switch {
			case tc.wantInput != "":
				require.Equal(t, tc.wantInput, gjson.GetBytes(normalized, "input").String(), "%s", normalized)
			case tc.wantInputMap != "":
				require.Equal(t, tc.wantInputMap, gjson.GetBytes(normalized, "input.keep").String(), "%s", normalized)
			case tc.wantNoInput:
				require.False(t, gjson.GetBytes(normalized, "input").Exists(), "%s", normalized)
			}
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressNonMessagesBranchesReasoningModelStripsSampling(t *testing.T) {
	cases := []struct {
		name                 string
		body                 string
		wantReasoningEffort  string
		wantReasoningSummary string
		keepSampling         bool
	}{
		{
			name:                 "prompt_alias",
			body:                 `{"model":"gpt-5.4","prompt":"hello","reasoning_effort":"high","temperature":0.4,"top_p":0.8,"frequency_penalty":0.5}`,
			wantReasoningEffort:  "high",
			wantReasoningSummary: "auto",
		},
		{
			name:                 "empty_messages",
			body:                 `{"model":"gpt-5.4","messages":[],"reasoning_effort":"high","temperature":0.4,"top_p":0.8,"frequency_penalty":0.5}`,
			wantReasoningEffort:  "high",
			wantReasoningSummary: "auto",
		},
		{
			name:                 "unmergeable_input",
			body:                 `{"model":"gpt-5.4","input":{"keep":"native"},"messages":[{"role":"user","content":"dropped"}],"reasoning_effort":"high","temperature":0.4,"top_p":0.8,"frequency_penalty":0.5}`,
			wantReasoningEffort:  "high",
			wantReasoningSummary: "auto",
		},
		{
			name:                "native_reasoning_effort",
			body:                `{"model":"gpt-5.4","messages":[],"reasoning":{"effort":"high"},"temperature":0.4,"top_p":0.8}`,
			wantReasoningEffort: "high",
		},
		{
			name:                 "prompt_alias_non_reasoning_model",
			body:                 `{"model":"gpt-4.1","prompt":"hello","reasoning_effort":"low","temperature":0.4,"top_p":0.8}`,
			wantReasoningEffort:  "low",
			wantReasoningSummary: "auto",
			keepSampling:         true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			if tc.keepSampling {
				require.Equal(t, 0.4, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
				require.Equal(t, 0.8, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
			} else {
				require.False(t, gjson.GetBytes(normalized, "temperature").Exists(), "推理模型不能带 temperature：%s", normalized)
				require.False(t, gjson.GetBytes(normalized, "top_p").Exists(), "推理模型不能带 top_p：%s", normalized)
			}
			require.False(t, gjson.GetBytes(normalized, "frequency_penalty").Exists(), "%s", normalized)
			require.False(t, gjson.GetBytes(normalized, "reasoning_effort").Exists(), "Chat reasoning_effort 不应带到 Responses 上游：%s", normalized)
			if tc.wantReasoningEffort != "" {
				require.Equal(t, tc.wantReasoningEffort, gjson.GetBytes(normalized, "reasoning.effort").String(), "reasoning_effort 必须转换成 reasoning.effort：%s", normalized)
			}
			if tc.wantReasoningSummary != "" {
				require.Equal(t, tc.wantReasoningSummary, gjson.GetBytes(normalized, "reasoning.summary").String(), "%s", normalized)
			}
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressAssistantUnknownAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"run"},` +
		`{"role":"assistant","content":[` +
		`{"type":"mcp_tool_use","id":"mcp_1","name":"filesystem","input":{"path":"a.txt"}},` +
		`{"type":"mcp_tool_result","tool_use_id":"mcp_1","content":[{"type":"text","text":"file body"}]},` +
		`{"type":"web_fetch_tool_result","tool_use_id":"wf_1","content":{"type":"web_fetch_result","url":"https://example.com/doc","content":"fetched body"}},` +
		`{"type":"code_execution_tool_result","tool_use_id":"ce_1","content":{"type":"code_execution_result","stdout":"forty-two"}},` +
		`{"type":"container_upload","file_id":"file_up_1"},` +
		`{"type":"tool_reference","tool_name":"WebFetch"},` +
		`{"type":"redacted_thinking","data":""},` +
		`{"type":"text","text":"done"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)

	var text strings.Builder
	for _, part := range gjson.GetBytes(normalized, "input.1.content").Array() {
		_, _ = text.WriteString(part.Get("text").String())
		_, _ = text.WriteString("\n")
	}
	got := text.String()
	for _, want := range []string{
		"mcp_tool_use", "filesystem", "a.txt",
		"mcp_tool_result", "file body",
		"web_fetch_tool_result", "https://example.com/doc", "fetched body",
		"code_execution_tool_result", "forty-two",
		"container_upload", "file_up_1",
		"tool_reference", "WebFetch",
		"redacted_thinking", "done",
	} {
		require.Contains(t, got, want, "assistant 未知块必须降级为可读文本，不能整块丢弃：%s", normalized)
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressUserUnknownAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[` +
		`{"type":"text","text":"payload"},` +
		`{"type":"mcp_tool_result","tool_use_id":"mcp_1","content":[{"type":"text","text":"tool output"}]},` +
		`{"type":"web_fetch_tool_result","tool_use_id":"wf_1","content":{"type":"web_fetch_result","url":"https://example.com/fetched"}},` +
		`{"type":"code_execution_tool_result","tool_use_id":"ce_1","content":{"type":"code_execution_result","stdout":"forty-two"}},` +
		`{"type":"container_upload","file_id":"file_up_1"},` +
		`{"type":"mcp_tool_use","id":"mcp_2","name":"calculator","input":{"x":1}}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.True(t, gjson.GetBytes(normalized, "input.0.content").IsArray(), "user 消息的文本降级分片应保留：%s", normalized)

	var text strings.Builder
	for _, part := range gjson.GetBytes(normalized, "input.0.content").Array() {
		_, _ = text.WriteString(part.Get("text").String())
		_, _ = text.WriteString("\n")
	}
	got := text.String()
	for _, want := range []string{
		"payload",
		"mcp_tool_result", "tool output",
		"web_fetch_tool_result", "https://example.com/fetched",
		"code_execution_tool_result", "forty-two",
		"container_upload", "file_up_1",
		"mcp_tool_use", "calculator",
	} {
		require.Contains(t, got, want, "非 assistant 消息的未知块必须降级为可读文本，不能整块丢弃：%s", normalized)
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressPairedWebSearchResultWithoutURLKeepsContent(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"q1"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","title":"No URL Title","text":"snippet body"}]},` +
		`{"type":"server_tool_use","id":"srvtoolu_2","name":"web_search","input":{"query":"q2"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_2","content":{"type":"web_search_result_custom","note":"custom result body"}},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "web_search_call", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	require.Equal(t, "web_search_call", gjson.GetBytes(normalized, "input.2.type").String(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "input.1.action.sources").Exists(), "%s", normalized)

	var text strings.Builder
	for _, part := range gjson.GetBytes(normalized, "input.3.content").Array() {
		_, _ = text.WriteString(part.Get("text").String())
		_, _ = text.WriteString("\n")
	}
	got := text.String()
	require.Contains(t, got, "No URL Title", "已配对的无 url 搜索结果不能静默丢弃：%s", normalized)
	require.Contains(t, got, "snippet body", "%s", normalized)
	require.Contains(t, got, "custom result body", "%s", normalized)
	require.Contains(t, got, "answer", "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressSyntheticThinkingSignatureNotEnveloped(t *testing.T) {
	cases := []struct {
		name      string
		signature string
		thinking  string
	}{
		{name: "bridge_synthetic", signature: "sub2api-native-thought-v1", thinking: "native plan"},
		{name: "ccswitch_envelope", signature: "ccswitch-openai-reasoning-v1:abc", thinking: "switch plan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.4","messages":[` +
				`{"role":"user","content":"think"},` +
				`{"role":"assistant","content":[` +
				`{"type":"thinking","thinking":"` + tc.thinking + `","signature":"` + tc.signature + `"},` +
				`{"type":"text","text":"answer"}` +
				`]}]}`)

			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
			require.NoError(t, err)
			require.True(t, changed)
			require.NotContains(t, string(normalized), "anthropic-thinking-v1:", "合成 thinking 签名不得封进可回放信封：%s", normalized)
			require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
			require.Equal(t, tc.thinking, gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "合成签名后的可读推理内容仍应保留：%s", normalized)
			require.False(t, gjson.GetBytes(normalized, "input.1.encrypted_content").Exists(), "%s", normalized)
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressWebSearchIDRoundTripAvoidsEmulationPrefix(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_abc123","name":"web_search","input":{"query":"golang"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_abc123","content":[{"type":"web_search_result","url":"https://go.dev/doc","title":"Generics"}]},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "ws_legacy_srvtoolu_abc123", gjson.GetBytes(normalized, "input.1.id").String(), "%s", normalized)

	var responsesReq apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(normalized, &responsesReq))
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	require.NoError(t, err)

	var serverToolIDs []string
	for _, msg := range anthropicReq.Messages {
		var blocks []map[string]any
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if blockType, _ := block["type"].(string); blockType == "server_tool_use" {
				id, _ := block["id"].(string)
				serverToolIDs = append(serverToolIDs, id)
			}
		}
	}
	require.Len(t, serverToolIDs, 1, "legacy server_tool_use 往返后不能丢失")
	require.Equal(t, "srvtoolu_abc123", serverToolIDs[0], "往返 ID 不能变成命中仿真块前缀的 srvtoolu_ws_*")

	anthropicBody, err := json.Marshal(map[string]any{"model": "claude-sonnet-4-6", "messages": anthropicReq.Messages})
	require.NoError(t, err)
	filtered := FilterWebSearchHistoryBlocks(anthropicBody, "claude-sonnet-4-6")
	require.Contains(t, string(filtered), `"server_tool_use"`, "真实历史搜索块不能被当作仿真块剥掉：%s", filtered)
	require.Contains(t, string(filtered), `"web_search_tool_result"`, "%s", filtered)
	require.Contains(t, string(filtered), `"srvtoolu_abc123"`, "%s", filtered)
}

func TestNormalizeOpenAIResponsesLegacyIngressToolResultUnknownAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{"query":"x"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` +
		`{"type":"mcp_tool_result","tool_use_id":"mcp_1","content":[{"type":"text","text":"mcp output body"}]},` +
		`{"type":"container_upload","file_id":"file_up_9"}` +
		`]}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "input.#").Int(), "%s", normalized)
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	output := gjson.GetBytes(normalized, "input.1.output").String()
	require.Contains(t, output, "mcp_tool_result", "tool_result 里的未知 Anthropic 块不能整块丢弃：%s", normalized)
	require.Contains(t, output, "mcp output body", "%s", normalized)
	require.Contains(t, output, "container_upload", "%s", normalized)
	require.Contains(t, output, "file_up_9", "%s", normalized)
}

// legacyRound2InputContentText 拼接指定 input 项 content 数组里的 text 字段。
func legacyRound2InputContentText(normalized []byte, index int) string {
	var text strings.Builder
	for _, part := range gjson.GetBytes(normalized, fmt.Sprintf("input.%d.content", index)).Array() {
		_, _ = text.WriteString(part.Get("text").String())
		_, _ = text.WriteString("\n")
	}
	return text.String()
}

// legacyRound2AnthropicStream 是 ForwardAsResponses 用例的最小 Anthropic SSE 流，
// 内联在此避免依赖带 unit 标签的测试辅助函数，保证本文件默认也能编译运行。
func legacyRound2AnthropicStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_legacy_round2","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":"","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
}

func TestNormalizeOpenAIResponsesLegacyIngressAssistantGPT6CiphertextReplay(t *testing.T) {
	t.Run("gpt_reasoning_keeps_raw_ciphertext", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","messages":[` +
			`{"role":"user","content":"think"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"step one","signature":"gAAAA_gpt_ciphertext"},` +
			`{"type":"text","text":"answer"}` +
			`]}]}`)

		normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
		require.NoError(t, err)
		require.True(t, changed)
		require.NotContains(t, string(normalized), "anthropic-thinking-v1:", "GPT 密文不能封进 Anthropic 信封：%s", normalized)
		require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
		require.Equal(t, "gAAAA_gpt_ciphertext", gjson.GetBytes(normalized, "input.1.encrypted_content").String(), "%s", normalized)
		require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "%s", normalized)
	})

	t.Run("non_gpt_target_drops_foreign_ciphertext", func(t *testing.T) {
		body := []byte(`{"model":"claude-sonnet-4-6","messages":[` +
			`{"role":"user","content":"think"},` +
			`{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"step one","signature":"gAAAA_foreign"},` +
			`{"type":"text","text":"answer"}` +
			`]}]}`)

		normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
		require.NoError(t, err)
		require.True(t, changed)
		require.NotContains(t, string(normalized), "gAAAA_foreign", "非 GPT 目标不得带走外来密文：%s", normalized)
		require.NotContains(t, string(normalized), "anthropic-thinking-v1:", "%s", normalized)
		require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
		require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "input.1.encrypted_content").Exists(), "%s", normalized)
	})
}

func TestNormalizeOpenAIResponsesLegacyIngressAssistantMediaBlocksNotDumpedAsBase64(t *testing.T) {
	// 上游 0.2.33 起非 Gemini 的 Chat→Responses 转换对 input_audio 返回
	// apicompat.ErrUnsupportedInputAudio（assistant 角色即使 allowAudio=true 也会被拒），
	// 本用例的 assistant 媒体降级不再包含 input_audio；tool_result 内的 input_audio
	// 仍走占位降级，见下方 ToolResultMediaBlocks 用例。
	const payload = "QUJDREVGRw=="
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"see"},` +
		`{"role":"assistant","content":[` +
		`{"type":"text","text":"caption"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}},` +
		`{"type":"input_image","file_id":"file_img_1"},` +
		`{"type":"file","file":{"filename":"secret.pdf","file_data":"data:application/pdf;base64,` + payload + `"}}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(normalized), payload, "媒体分片不能把 base64/data URI 载荷倒进正文：%s", normalized)
	require.NotContains(t, string(normalized), "data:image/png;base64", "%s", normalized)
	require.NotContains(t, string(normalized), "data:application/pdf;base64", "%s", normalized)
	require.Equal(t, "assistant", gjson.GetBytes(normalized, "input.1.role").String(), "%s", normalized)
	text := legacyRound2InputContentText(normalized, 1)
	require.Contains(t, text, "caption", "%s", normalized)
	require.Equal(t, 2, strings.Count(text, "[image block]"), "image_url 与 input_image 两个图片分片都要降级保留：%s", normalized)
	require.Contains(t, text, "[file block: secret.pdf]", "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressToolResultMediaBlocksNotDumpedAsBase64(t *testing.T) {
	const payload = "QUJDREVGRw=="
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_media","name":"fetch","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_media","content":[` +
		`{"type":"text","text":"ok"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}},` +
		`{"type":"file","file":{"filename":"secret.pdf","file_data":"data:application/pdf;base64,` + payload + `"}},` +
		`{"type":"input_audio","input_audio":{"data":"` + payload + `","format":"wav"}}` +
		`]}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(normalized), payload, "tool_result 媒体分片不能倾倒载荷：%s", normalized)
	require.NotContains(t, string(normalized), "data:image/png;base64", "%s", normalized)
	require.NotContains(t, string(normalized), "data:application/pdf;base64", "%s", normalized)
	require.Equal(t, "function_call_output", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	output := gjson.GetBytes(normalized, "input.1.output").String()
	require.Contains(t, output, "ok", "%s", normalized)
	require.Contains(t, output, "[image block]", "%s", normalized)
	require.Contains(t, output, "[file block: secret.pdf]", "%s", normalized)
	require.Contains(t, output, "[input_audio block]", "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressPairedWebSearchErrorStatus(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_err","name":"web_search","input":{"query":"q"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_err","content":{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "web_search_call", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
	require.Equal(t, "failed", gjson.GetBytes(normalized, "input.1.status").String(), "%s", normalized)
	assistantText := legacyRound2InputContentText(normalized, 2)
	require.Contains(t, assistantText, "max_uses_exceeded", "%s", normalized)
	require.Contains(t, assistantText, "answer", "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressNonAssistantTopLevelAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[` +
		`{"type":"text","text":"payload"},` +
		`{"type":"thinking","thinking":"internal chain"},` +
		`{"type":"redacted_thinking","data":"opaque_blob"},` +
		`{"type":"server_tool_use","id":"srv_top","name":"web_search","input":{"query":"q-top"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srv_top","content":[{"type":"web_search_result","url":"https://example.com/top","title":"Top Result"}]},` +
		`{"type":"tool_reference","tool_name":"Read"}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(6), gjson.GetBytes(normalized, "input.0.content.#").Int(), "%s", normalized)
	text := legacyRound2InputContentText(normalized, 0)
	for _, want := range []string{
		"payload", "internal chain", "opaque_blob",
		"server_tool_use", "web_search", "q-top",
		"web_search_tool_result", "https://example.com/top",
		"tool_reference", "Read",
	} {
		require.Contains(t, text, want, "非 assistant 顶层 Anthropic 块不能静默丢弃：%s", normalized)
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressNonAssistantUnlistedAnthropicBlocksDegradeToText(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"user","content":[` +
		`{"type":"text","text":"start"},` +
		`{"type":"bash_code_execution_tool_result","tool_use_id":"bash_1","content":{"type":"bash_code_execution_result","stdout":"bash-output-42"}},` +
		`{"type":"text_editor_code_execution_tool_result","tool_use_id":"edit_1","content":{"type":"text_editor_code_execution_result","content":"edited-content-43"}},` +
		`{"type":"tool_search_tool_result","tool_use_id":"ts_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"BashTool"}]}}` +
		`]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(4), gjson.GetBytes(normalized, "input.0.content.#").Int(), "%s", normalized)
	text := legacyRound2InputContentText(normalized, 0)
	for _, want := range []string{
		"start",
		"bash_code_execution_tool_result", "bash-output-42",
		"text_editor_code_execution_tool_result", "edited-content-43",
		"tool_search_tool_result", "BashTool",
	} {
		require.Contains(t, text, want, "非 assistant 未列出的 Anthropic 块不能静默丢弃：%s", normalized)
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressToolResultNonMapElementsKept(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_raw","name":"read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_raw","content":[` +
		`"plain string body",` +
		`42,` +
		`{"type":"text","text":"object text"}` +
		`]}]}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	output := gjson.GetBytes(normalized, "input.1.output").String()
	require.Contains(t, output, "plain string body", "tool_result 非对象元素不能静默跳过：%s", normalized)
	require.Contains(t, output, "42", "%s", normalized)
	require.Contains(t, output, "object text", "%s", normalized)
}

func TestResponsesNativeWebSearchCallHistoryStrippedByEmulationFilter(t *testing.T) {
	req := &apicompat.ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},` +
			`{"type":"web_search_call","id":"ws_native_1","status":"completed","action":{"type":"search","query":"q","sources":[{"type":"url","url":"https://example.com/native"}]}},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}` +
			`]`),
	}
	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(req)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{"model": "claude-sonnet-4-6", "messages": anthropicReq.Messages})
	require.NoError(t, err)
	require.Contains(t, string(body), `"id":"srvtoolu_ws_native_1"`, "native web_search_call 应沿用 srvtoolu_+item.ID 约定：%s", body)
	filtered := FilterWebSearchHistoryBlocks(body, "claude-sonnet-4-6")
	require.NotContains(t, string(filtered), "server_tool_use", "native web_search_call 历史应被仿真前缀规则剥离：%s", filtered)
	require.NotContains(t, string(filtered), "web_search_tool_result", "%s", filtered)
	require.Contains(t, string(filtered), "answer", "%s", filtered)
}

func TestNormalizeOpenAIResponsesLegacyIngressPrefixedReasoningModelStripsSampling(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		keepSampling bool
	}{
		{
			name: "messages_prefixed_gpt5",
			body: `{"model":"openai/gpt-5.4","messages":[{"role":"user","content":"hi"}],"temperature":0.4,"top_p":0.8,"reasoning_effort":"high"}`,
		},
		{
			name: "prompt_prefixed_gpt5",
			body: `{"model":"openai/gpt-5.4","prompt":"hello","temperature":0.4,"top_p":0.8,"reasoning_effort":"high"}`,
		},
		{
			name: "messages_prefixed_gpt6_astra",
			body: `{"model":"openai/gpt-6-astra","messages":[{"role":"user","content":"hi"}],"temperature":0.4,"top_p":0.8}`,
		},
		{
			name:         "messages_prefixed_gpt6_sol_none_keeps_sampling",
			body:         `{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none","temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:         "messages_prefixed_gpt4_control",
			body:         `{"model":"openai/gpt-4.1","messages":[{"role":"user","content":"hi"}],"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:         "messages_prefixed_gpt6_sol_native_reasoning_none_keeps_sampling",
			body:         `{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"none"},"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:         "messages_prefixed_gpt6_luna_native_reasoning_none_keeps_sampling",
			body:         `{"model":"openai/gpt-6-luna","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"none"},"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name: "messages_prefixed_gpt6_sol_native_reasoning_high_strips_sampling",
			body: `{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"},"temperature":0.4,"top_p":0.8}`,
		},
		{
			name: "messages_prefixed_gpt6_sol_reasoning_effort_wins_over_native_reasoning",
			body: `{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","reasoning":{"effort":"none"},"temperature":0.4,"top_p":0.8}`,
		},
		{
			name:         "messages_prefixed_gpt6_sol_reasoning_effort_none_wins_over_native_reasoning",
			body:         `{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none","reasoning":{"effort":"high"},"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:         "messages_gpt4_control_native_reasoning",
			body:         `{"model":"openai/gpt-4.1","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"},"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:         "prompt_prefixed_gpt4_control",
			body:         `{"model":"openai/gpt-4.1","prompt":"hello","temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			if tc.keepSampling {
				require.Equal(t, 0.4, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
				require.Equal(t, 0.8, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
			} else {
				require.False(t, gjson.GetBytes(normalized, "temperature").Exists(), "带前缀推理模型不能带 temperature：%s", normalized)
				require.False(t, gjson.GetBytes(normalized, "top_p").Exists(), "带前缀推理模型不能带 top_p：%s", normalized)
			}
		})
	}
}
