// FORK: legacy messages 入口非 messages 顶层字段转换、映射后模型门控与 Gemini 仿真搜索历史过滤回归测试。

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIResponsesLegacyIngressNonMessagesConvertChatTopLevelFields(t *testing.T) {
	t.Run("prompt_alias_converts_chat_fields", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4.1","prompt":"hello","max_tokens":64,` +
			`"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}},` +
			`"tools":[{"type":"function","function":{"name":"lookup","description":"Lookup","parameters":{"type":"object"}}}],` +
			`"tool_choice":{"type":"function","function":{"name":"lookup"}},` +
			`"web_search_options":{"search_context_size":"medium"},` +
			`"stop":"END","top_logprobs":3,"truncation":"auto","temperature":0.3,"top_p":0.9,` +
			`"frequency_penalty":0.5,"presence_penalty":0.25,"logprobs":true,"seed":7,"stream_options":{"include_usage":true},"logit_bias":{"1":2},"n":2}`)

		normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
		require.NoError(t, err)
		require.True(t, changed)

		require.Equal(t, "hello", gjson.GetBytes(normalized, "input").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "prompt").Exists(), "%s", normalized)
		require.Equal(t, int64(128), gjson.GetBytes(normalized, "max_output_tokens").Int(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "max_tokens").Exists(), "%s", normalized)
		require.Equal(t, "json_schema", gjson.GetBytes(normalized, "text.format.type").String(), "%s", normalized)
		require.Equal(t, "answer", gjson.GetBytes(normalized, "text.format.name").String(), "%s", normalized)
		require.Equal(t, "object", gjson.GetBytes(normalized, "text.format.schema.type").String(), "%s", normalized)
		require.Equal(t, false, gjson.GetBytes(normalized, "text.format.strict").Bool(), "%s", normalized)
		require.Equal(t, int64(2), gjson.GetBytes(normalized, "tools.#").Int(), "%s", normalized)
		require.Equal(t, "function", gjson.GetBytes(normalized, "tools.0.type").String(), "%s", normalized)
		require.Equal(t, "lookup", gjson.GetBytes(normalized, "tools.0.name").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "tools.0.function").Exists(), "%s", normalized)
		require.Equal(t, "web_search", gjson.GetBytes(normalized, "tools.1.type").String(), "%s", normalized)
		require.Equal(t, "function", gjson.GetBytes(normalized, "tool_choice.type").String(), "%s", normalized)
		require.Equal(t, "lookup", gjson.GetBytes(normalized, "tool_choice.name").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "tool_choice.function").Exists(), "%s", normalized)
		require.Equal(t, "END", gjson.GetBytes(normalized, "stop").String(), "%s", normalized)
		require.Equal(t, int64(3), gjson.GetBytes(normalized, "top_logprobs").Int(), "%s", normalized)
		require.Equal(t, "auto", gjson.GetBytes(normalized, "truncation").String(), "%s", normalized)
		require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
		require.Equal(t, 0.9, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
		for _, key := range []string{
			"max_tokens", "max_completion_tokens", "response_format", "functions", "function_call",
			"web_search_options", "frequency_penalty", "presence_penalty", "logprobs", "seed",
			"stream_options", "logit_bias", "n",
		} {
			require.False(t, gjson.GetBytes(normalized, key).Exists(), "%s 不应带到 Responses 上游：%s", key, normalized)
		}
	})

	t.Run("empty_messages_prefers_max_completion_tokens_and_maps_functions", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4.1","messages":[],"max_tokens":64,"max_completion_tokens":256,` +
			`"functions":[{"name":"legacy_fn","description":"Legacy","parameters":{"type":"object"}}],` +
			`"function_call":{"name":"legacy_fn"},"web_search_options":{},"temperature":0.3,"top_p":0.9}`)

		normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
		require.NoError(t, err)
		require.True(t, changed)
		require.False(t, gjson.GetBytes(normalized, "messages").Exists(), "%s", normalized)
		require.Equal(t, int64(256), gjson.GetBytes(normalized, "max_output_tokens").Int(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "max_tokens").Exists(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "max_completion_tokens").Exists(), "%s", normalized)
		require.Equal(t, int64(2), gjson.GetBytes(normalized, "tools.#").Int(), "%s", normalized)
		require.Equal(t, "function", gjson.GetBytes(normalized, "tools.0.type").String(), "%s", normalized)
		require.Equal(t, "legacy_fn", gjson.GetBytes(normalized, "tools.0.name").String(), "%s", normalized)
		require.Equal(t, "web_search", gjson.GetBytes(normalized, "tools.1.type").String(), "%s", normalized)
		require.Equal(t, "function", gjson.GetBytes(normalized, "tool_choice.type").String(), "%s", normalized)
		require.Equal(t, "legacy_fn", gjson.GetBytes(normalized, "tool_choice.name").String(), "%s", normalized)
		require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
	})

	t.Run("unmergeable_input_converts_response_format", func(t *testing.T) {
		body := []byte(`{"model":"gpt-4.1","input":{"keep":"native"},"messages":[{"role":"user","content":"dropped"}],` +
			`"max_tokens":64,"response_format":{"type":"json_object"},"temperature":0.3,"top_p":0.9,"truncation":"auto"}`)

		normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
		require.NoError(t, err)
		require.True(t, changed)
		require.False(t, gjson.GetBytes(normalized, "messages").Exists(), "%s", normalized)
		require.Equal(t, "native", gjson.GetBytes(normalized, "input.keep").String(), "%s", normalized)
		require.Equal(t, int64(128), gjson.GetBytes(normalized, "max_output_tokens").Int(), "%s", normalized)
		require.Equal(t, "json_object", gjson.GetBytes(normalized, "text.format.type").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "response_format").Exists(), "%s", normalized)
		require.Equal(t, 0.3, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
		require.Equal(t, "auto", gjson.GetBytes(normalized, "truncation").String(), "%s", normalized)
	})
}

func TestNormalizeOpenAIResponsesLegacyIngressCommandsOnlyPreservesNativeFields(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":"native","commands":{"search_query":[{"q":"news"}]},` +
		`"max_tokens":64,"response_format":{"type":"json_object"},"temperature":0.4,` +
		`"tools":[{"type":"function","function":{"name":"native_shape","parameters":{"type":"object"}}}]}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(normalized, "commands").Exists(), "%s", normalized)
	require.Equal(t, "native", gjson.GetBytes(normalized, "input").String(), "%s", normalized)
	require.Equal(t, int64(64), gjson.GetBytes(normalized, "max_tokens").Int(), "commands-only 不得清洗原生 max_tokens：%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "max_output_tokens").Exists(), "%s", normalized)
	require.Equal(t, "json_object", gjson.GetBytes(normalized, "response_format.type").String(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "text.format").Exists(), "%s", normalized)
	require.Equal(t, 0.4, gjson.GetBytes(normalized, "temperature").Float(), "commands-only 不得剥离原生采样参数：%s", normalized)
	require.Equal(t, "native_shape", gjson.GetBytes(normalized, "tools.0.function.name").String(), "commands-only 不得转换原生工具形状：%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressNonLegacyPromptWithCommandsPreservesChatFields(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","prompt":["one","two"],"commands":[{"name":"legacy"}],` +
		`"max_tokens":64,"reasoning_effort":"high","temperature":0.4}`)

	normalized, changed, err := normalizeOpenAIResponsesLegacyIngress(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(2), gjson.GetBytes(normalized, "prompt.#").Int(), "%s", normalized)
	require.False(t, gjson.GetBytes(normalized, "commands").Exists(), "%s", normalized)
	require.Equal(t, int64(64), gjson.GetBytes(normalized, "max_tokens").Int(), "%s", normalized)
	require.Equal(t, "high", gjson.GetBytes(normalized, "reasoning_effort").String(), "%s", normalized)
	require.Equal(t, 0.4, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
}

func TestNormalizeOpenAIResponsesLegacyIngressMappedModelControlsSampling(t *testing.T) {
	cases := []struct {
		name                string
		mappedModel         string
		body                string
		keepSampling        bool
		wantReasoningEffort string
	}{
		{
			name:        "alias_mapped_to_reasoning_model",
			mappedModel: "gpt-5.4",
			body:        `{"model":"public-gpt","prompt":"hello","temperature":0.4,"top_p":0.8}`,
		},
		{
			name:         "alias_mapped_to_non_reasoning_model",
			mappedModel:  "gpt-4.1",
			body:         `{"model":"public-gpt4","prompt":"hello","temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:        "messages_alias_mapped_to_reasoning_model",
			mappedModel: "gpt-5.4",
			body:        `{"model":"public-gpt","messages":[{"role":"user","content":"hello"}],"temperature":0.4,"top_p":0.8}`,
		},
		{
			name:         "messages_alias_mapped_to_non_reasoning_model",
			mappedModel:  "gpt-4.1",
			body:         `{"model":"public-gpt4","messages":[{"role":"user","content":"hello"}],"temperature":0.4,"top_p":0.8}`,
			keepSampling: true,
		},
		{
			name:                "gpt6_sol_effort_none_keeps_sampling",
			mappedModel:         "gpt-6-sol",
			body:                `{"model":"public-gpt6","prompt":"hello","reasoning_effort":"none","temperature":0.4,"top_p":0.8}`,
			keepSampling:        true,
			wantReasoningEffort: "none",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngressWithModel(nil, tc.mappedModel, []byte(tc.body))
			require.NoError(t, err)
			require.True(t, changed)
			if tc.keepSampling {
				require.Equal(t, 0.4, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
				require.Equal(t, 0.8, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
			} else {
				require.False(t, gjson.GetBytes(normalized, "temperature").Exists(), "映射后推理模型不得带 temperature：%s", normalized)
				require.False(t, gjson.GetBytes(normalized, "top_p").Exists(), "映射后推理模型不得带 top_p：%s", normalized)
			}
			if tc.wantReasoningEffort != "" {
				require.Equal(t, tc.wantReasoningEffort, gjson.GetBytes(normalized, "reasoning.effort").String(), "%s", normalized)
				require.Equal(t, "auto", gjson.GetBytes(normalized, "reasoning.summary").String(), "%s", normalized)
			} else {
				require.False(t, gjson.GetBytes(normalized, "reasoning.effort").Exists(), "%s", normalized)
			}
			require.Equal(t, gjson.Get(tc.body, "model").String(), gjson.GetBytes(normalized, "model").String(),
				"归一化不得把映射后的模型写回请求 model：%s", normalized)
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressReasoningEffortOverridesNative(t *testing.T) {
	bodies := map[string]string{
		"messages_branch": `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],` +
			`"reasoning_effort":"high","reasoning":{"effort":"none","summary":"detailed","extra":"keep"},` +
			`"temperature":0.5,"top_p":0.8}`,
		"non_messages_branch": `{"model":"gpt-5.4","prompt":"hi",` +
			`"reasoning_effort":"high","reasoning":{"effort":"none","summary":"detailed","extra":"keep"},` +
			`"temperature":0.5,"top_p":0.8}`,
	}
	for name, body := range bodies {
		t.Run(name+"/top_level_overrides_native", func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(body))
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "high", gjson.GetBytes(normalized, "reasoning.effort").String(), "%s", normalized)
			require.Equal(t, "detailed", gjson.GetBytes(normalized, "reasoning.summary").String(), "原生 summary 必须保留：%s", normalized)
			require.Equal(t, "keep", gjson.GetBytes(normalized, "reasoning.extra").String(), "原生 reasoning 其它字段必须保留：%s", normalized)
			require.False(t, gjson.GetBytes(normalized, "temperature").Exists(), "%s", normalized)
			require.False(t, gjson.GetBytes(normalized, "top_p").Exists(), "%s", normalized)
			require.False(t, gjson.GetBytes(normalized, "reasoning_effort").Exists(), "%s", normalized)
		})
	}

	preserveBodies := map[string]string{
		"messages_branch": `{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"}],` +
			`"reasoning":{"effort":"none","summary":"concise"},"temperature":0.5,"top_p":0.8}`,
		"non_messages_branch": `{"model":"gpt-4.1","prompt":"hi",` +
			`"reasoning":{"effort":"none","summary":"concise"},"temperature":0.5,"top_p":0.8}`,
	}
	for name, body := range preserveBodies {
		t.Run(name+"/native_reasoning_preserved_without_reasoning_effort", func(t *testing.T) {
			normalized, changed, err := normalizeOpenAIResponsesLegacyIngress([]byte(body))
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "none", gjson.GetBytes(normalized, "reasoning.effort").String(), "%s", normalized)
			require.Equal(t, "concise", gjson.GetBytes(normalized, "reasoning.summary").String(), "%s", normalized)
			require.Equal(t, 0.5, gjson.GetBytes(normalized, "temperature").Float(), "%s", normalized)
			require.Equal(t, 0.8, gjson.GetBytes(normalized, "top_p").Float(), "%s", normalized)
		})
	}
}

func TestNormalizeOpenAIResponsesLegacyIngressMappedModelControlsReasoningCiphertext(t *testing.T) {
	body := []byte(`{"model":"public-alias","messages":[` +
		`{"role":"user","content":"think"},` +
		`{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"step one","signature":"gAAAA_alias_ciphertext"},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	t.Run("alias_mapped_to_gpt_keeps_ciphertext", func(t *testing.T) {
		normalized, changed, err := normalizeOpenAIResponsesLegacyIngressWithModel(nil, "gpt-5.4", body)
		require.NoError(t, err)
		require.True(t, changed)
		require.NotContains(t, string(normalized), "anthropic-thinking-v1:", "%s", normalized)
		require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
		require.Equal(t, "gAAAA_alias_ciphertext", gjson.GetBytes(normalized, "input.1.encrypted_content").String(), "%s", normalized)
		require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "%s", normalized)
		require.Equal(t, "public-alias", gjson.GetBytes(normalized, "model").String(), "%s", normalized)
	})

	t.Run("alias_mapped_to_claude_drops_ciphertext", func(t *testing.T) {
		normalized, changed, err := normalizeOpenAIResponsesLegacyIngressWithModel(nil, "claude-sonnet-4-6", body)
		require.NoError(t, err)
		require.True(t, changed)
		require.NotContains(t, string(normalized), "gAAAA_alias_ciphertext", "非 GPT 目标不得带走外来密文：%s", normalized)
		require.Equal(t, "reasoning", gjson.GetBytes(normalized, "input.1.type").String(), "%s", normalized)
		require.Equal(t, "step one", gjson.GetBytes(normalized, "input.1.summary.0.text").String(), "%s", normalized)
		require.False(t, gjson.GetBytes(normalized, "input.1.encrypted_content").Exists(), "%s", normalized)
	})
}

func TestForwardAsResponsesLegacyIngressUsesMappedModelForSamplingGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name       string
		mapped     string
		keepSample bool
	}{
		{name: "mapped_to_reasoning_model", mapped: "gpt-5.4"},
		{name: "mapped_to_non_reasoning_model", mapped: "gpt-4.1", keepSample: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := `{"model":"public-gpt","prompt":"hello","temperature":0.4,"top_p":0.8}`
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
					"model_mapping": map[string]any{"public-gpt": tc.mapped},
				},
			}
			result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, upstream.lastReq)
			upstreamBody := string(upstream.lastBody)
			if tc.keepSample {
				require.Contains(t, upstreamBody, `"temperature":0.4`, "%s", upstreamBody)
				require.Contains(t, upstreamBody, `"top_p":0.8`, "%s", upstreamBody)
			} else {
				require.NotContains(t, upstreamBody, `"temperature"`, "映射后推理模型不得带 temperature：%s", upstreamBody)
				require.NotContains(t, upstreamBody, `"top_p"`, "映射后推理模型不得带 top_p：%s", upstreamBody)
			}
		})
	}
}

func TestGeminiForwardAsResponsesFiltersEmulatedWebSearchHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name       string
		body       string
		wantAnswer string
	}{
		{
			name: "native_ws_web_search_call",
			body: `{"model":"gemini-4-hydrogen","stream":false,"input":[` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]},` +
				`{"type":"web_search_call","id":"ws_native_1","status":"completed","action":{"type":"search","query":"q"}},` +
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer-native-keep"}]}` +
				`]}`,
			wantAnswer: "answer-native-keep",
		},
		{
			name: "legacy_emulated_server_tool_use",
			body: `{"model":"gemini-4-hydrogen","stream":false,"messages":[` +
				`{"role":"user","content":"search"},` +
				`{"role":"assistant","content":[` +
				`{"type":"server_tool_use","id":"srvtoolu_ws_emulated","name":"web_search","input":{"query":"q"}},` +
				`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ws_emulated","content":[]},` +
				`{"type":"text","text":"answer-legacy-keep"}` +
				`]}]}`,
			wantAnswer: "answer-legacy-keep",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := &geminiResponsesStateMemoryCache{}
			upstream := &gemini5MDFixUpstreamStub{
				respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
					body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}
				},
			}
			svc := newGemini5MDTestService(upstream, cache)
			account := newGemini5MDTestAccount()
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(tc.body))
			require.NoError(t, err)
			require.Len(t, upstream.capturedBody, 1)
			captured := string(upstream.capturedBody[0])
			require.NotContains(t, captured, "srvtoolu_ws_", "仿真搜索历史不得发往 Gemini 上游：%s", captured)
			require.NotContains(t, captured, "server_tool_use", "仿真 server_tool_use 块不得序列化进 Gemini 请求：%s", captured)
			require.NotContains(t, captured, "web_search_tool_result", "仿真 web_search_tool_result 块不得序列化进 Gemini 请求：%s", captured)
			require.Contains(t, captured, tc.wantAnswer, "剥离搜索块后答案文本必须保留：%s", captured)
		})
	}
}

func TestGeminiForwardAsResponsesKeepsGenuineWebSearchHistoryAsText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &geminiResponsesStateMemoryCache{}
	upstream := &gemini5MDFixUpstreamStub{
		respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
			body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
		},
	}
	svc := newGemini5MDTestService(upstream, cache)
	account := newGemini5MDTestAccount()
	body := `{"model":"gemini-4-hydrogen","stream":false,"messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_real_abc","name":"web_search","input":{"query":"q"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_real_abc","content":[]},` +
		`{"type":"text","text":"answer-real-keep"}` +
		`]}]}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.Len(t, upstream.capturedBody, 1)
	captured := string(upstream.capturedBody[0])
	require.Contains(t, captured, "answer-real-keep", "%s", captured)
	require.Contains(t, captured, "srvtoolu_real_abc", "真实非仿真搜索块按契约降级为文本保留：%s", captured)
	require.Contains(t, captured, "server_tool_use", "真实非仿真搜索块按契约降级为文本保留：%s", captured)
}

func TestGeminiChatCompletionsForwardFiltersEmulatedWebSearchHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &geminiResponsesStateMemoryCache{}
	upstream := &gemini5MDFixUpstreamStub{
		respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
			body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
		},
	}
	svc := newGemini5MDTestService(upstream, cache)
	account := newGemini5MDTestAccount()
	body := `{"model":"gemini-4-hydrogen","stream":false,"messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_ws_emulated","name":"web_search","input":{"query":"q"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ws_emulated","content":[]},` +
		`{"type":"text","text":"answer-chat-keep"}` +
		`]}]}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.Len(t, upstream.capturedBody, 1)
	captured := string(upstream.capturedBody[0])
	require.NotContains(t, captured, "srvtoolu_ws_", "%s", captured)
	require.NotContains(t, captured, "server_tool_use", "%s", captured)
	require.Contains(t, captured, "answer-chat-keep", "%s", captured)
}

func TestGeminiMessagesForwardFiltersEmulatedWebSearchHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &geminiResponsesStateMemoryCache{}
	upstream := &gemini5MDFixUpstreamStub{
		respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
			body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
		},
	}
	svc := newGemini5MDTestService(upstream, cache)
	account := newGemini5MDTestAccount()
	body := `{"model":"gemini-4-hydrogen","stream":false,"max_tokens":128,"messages":[` +
		`{"role":"user","content":"search"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srvtoolu_ws_emulated","name":"web_search","input":{"query":"q"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_ws_emulated","content":[]},` +
		`{"type":"text","text":"answer-messages-keep"}` +
		`]}]}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	_, err := svc.Forward(context.Background(), c, account, []byte(body))
	require.NoError(t, err)
	require.Len(t, upstream.capturedBody, 1)
	captured := string(upstream.capturedBody[0])
	require.NotContains(t, captured, "srvtoolu_ws_", "%s", captured)
	require.NotContains(t, captured, "server_tool_use", "%s", captured)
	require.Contains(t, captured, "answer-messages-keep", "%s", captured)
}
