package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

var (
	openAILegacyMessagesFieldBytes = []byte(`"messages"`)
	openAILegacyPromptFieldBytes   = []byte(`"prompt"`)
	openAILegacyCommandsFieldBytes = []byte(`"commands"`)
)

// FORK-ANCHOR: legacy-messages-input-history-merge（二开：同步原生 input 与 legacy
// messages 并存时的合并语义注释）
// normalizeOpenAIResponsesLegacyIngress accepts the Chat Completions-shaped
// payloads that a few Responses clients still emit. When native Responses input
// and legacy messages coexist, both histories are merged with the legacy
// messages history first and the native input after it; only an input shape
// that cannot be merged keeps native input and drops the messages alias.
func normalizeOpenAIResponsesLegacyIngress(body []byte) ([]byte, bool, error) {
	return normalizeOpenAIResponsesLegacyIngressWithConfig(nil, body)
}

func normalizeOpenAIResponsesLegacyIngressWithConfig(cfg *config.Config, body []byte) ([]byte, bool, error) {
	return normalizeOpenAIResponsesLegacyIngressWithModel(cfg, "", body)
}

func normalizeOpenAIResponsesLegacyIngressValidated(cfg *config.Config, body []byte, validated bool) ([]byte, bool, error) {
	return normalizeOpenAIResponsesLegacyIngressValidatedWithModel(cfg, "", body, validated)
}

// FORK-ANCHOR: legacy-messages-handler-precheck-defer（二开：handler 预校验前识别 legacy
// messages 请求；这类请求的 previous_response_id 会在服务层归一化时删除，原生 input 中的
// function_call_output 也可能与 messages 历史配对，强校验要等归一化之后再做）
// FORK-ANCHOR: rr-low-prompt-branch-precheck（二开：prompt 字符串分支的归一化同样删除
// previous_response_id，识别口径覆盖到该形态，与 messages 分支一致）
func OpenAIResponsesLegacyMessagesRequest(body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	// FORK-ANCHOR: rr-low-prompt-branch-precheck（二开：prompt 为字符串别名时归一化必定删除
	// previous_response_id（openai_responses_ingress_compat.go 的 prompt 分支），与 messages
	// 无原生 input 分支同口径跳过归属强校验；prompt 为对象等其它形状时归一化保留该字段，
	// 不在此列）
	if prompt := gjson.GetBytes(body, "prompt"); prompt.Type == gjson.String {
		return true
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() || len(messages.Array()) == 0 {
		return false
	}
	// FORK-ANCHOR: legacy-messages-handler-precheck-defer（二开：只有归一化会删除 previous_response_id 的
	// 分支才跳过归属强校验——messages 与不可合并的原生 input（对象等）并存时归一化保留
	// previous_response_id，必须继续走归属校验，避免未校验的续接 ID 出站）
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || input.Type == gjson.Null {
		return true
	}
	return input.IsArray() || input.Type == gjson.String
}

// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：validated 快速路径同样透传映射后模型）
func normalizeOpenAIResponsesLegacyIngressValidatedWithModel(cfg *config.Config, mappedModel string, body []byte, validated bool) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	if validated {
		trimmed := bytes.TrimLeft(body, " \t\r\n")
		if len(trimmed) > 0 && trimmed[0] == '{' &&
			!bytes.Contains(body, openAILegacyMessagesFieldBytes) &&
			!bytes.Contains(body, openAILegacyPromptFieldBytes) &&
			!bytes.Contains(body, openAILegacyCommandsFieldBytes) &&
			!JSONMayEscapePlainASCII(body) {
			return body, false, nil
		}
		view := parseRawJSONView(body)
		if view.IsObject() {
			hasLegacyField := false
			view.ForEach(func(key, _ gjson.Result) bool {
				switch key.Str {
				case "messages", "prompt", "commands":
					hasLegacyField = true
				}
				return !hasLegacyField
			})
			if !hasLegacyField {
				return body, false, nil
			}
		}
	}
	return normalizeOpenAIResponsesLegacyIngressWithModel(cfg, mappedModel, body)
}

// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：归一化入口接收映射后的目标模型，
// 供采样参数门控与 thinking 密文分流使用；空值回退请求自身 model）
func normalizeOpenAIResponsesLegacyIngressWithModel(cfg *config.Config, mappedModel string, body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	mappedModel = strings.TrimSpace(mappedModel)
	// Native requests can contain large image data URLs. Decode the full object
	// only when a legacy top-level field needs compatibility handling.
	view := parseRawJSONView(body)
	if view.IsObject() && gjson.ValidBytes(body) {
		hasLegacyField := false
		view.ForEach(func(key, _ gjson.Result) bool {
			switch key.Str {
			case "messages", "prompt", "commands":
				hasLegacyField = true
			}
			return !hasLegacyField
		})
		if !hasLegacyField {
			return body, false, nil
		}
	}

	var request map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &request); err != nil {
		return body, false, fmt.Errorf("normalize legacy Responses ingress: %w", err)
	}

	// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：映射后模型仅在归一化门控内使用，
	// 不回写请求 model 字段；调用方未提供映射模型时回退请求自身 model）
	effectiveModel := mappedModel
	if effectiveModel == "" {
		if model, _ := request["model"].(string); strings.TrimSpace(model) != "" {
			effectiveModel = strings.TrimSpace(model)
		}
	}

	changed := false
	// FORK-ANCHOR: legacy-messages-chat-only-top-level-strip（二开：记录是否已通过 messages 分支回写顶层字段，
	// 决定后续是否仍需独立清理 Chat-only 顶层字段）
	topLevelApplied := false
	// FORK-ANCHOR: legacy-messages-non-messages-top-level-conversion（二开：仅 messages 键存在或 prompt
	// 为字符串别名时执行 Chat 顶层字段转换与清理，commands-only 不清洗原生字段）
	normalizeLegacyTopLevel := false
	messagesValue, hasMessages := request["messages"]
	if hasMessages {
		normalizeLegacyTopLevel = true
		messages, messagesAreArray := messagesValue.([]any)
		if messagesAreArray && len(messages) > 0 {
			legacy, err := convertLegacyResponsesMessages(cfg, body, effectiveModel)
			if err != nil {
				return body, false, err
			}

			input, hasInput := request["input"]
			hasNativeInput := hasInput && input != nil
			if !hasNativeInput {
				request["input"] = legacy.input
				applyLegacyResponsesTopLevelFields(request, legacy)
				// FORK-ANCHOR: legacy-messages-chat-only-top-level-strip（二开：无原生 input 分支已回写顶层字段）
				topLevelApplied = true
				delete(request, "previous_response_id")
			} else if merged, mergedOK := mergeLegacyResponsesInput(legacy.input, input); mergedOK {
				// FORK-ANCHOR: legacy-messages-input-history-merge（二开：input 与 messages 并存时
				// 两侧历史合并，messages 的历史在前、原生 input 在后，不再整段丢弃 messages）
				request["input"] = merged
				// FORK-ANCHOR: legacy-messages-merge-top-level-fields（二开：混合分支也转换 legacy 顶层
				// Chat 字段，并删除 previous_response_id，避免服务端历史与合并历史重复）
				applyLegacyResponsesTopLevelFields(request, legacy)
				// FORK-ANCHOR: legacy-messages-chat-only-top-level-strip（二开：混合分支已回写顶层字段）
				topLevelApplied = true
				delete(request, "previous_response_id")
			}
		}
		// messages is not a Responses field; only requests whose input shape cannot be
		// merged keep the old behavior of retaining native input and dropping the alias.
		delete(request, "messages")
		changed = true
	}

	if prompt, hasPrompt := request["prompt"]; hasPrompt {
		// Only the legacy string alias is unambiguously equivalent to Responses
		// input. Objects are native reusable prompt templates and must remain in
		// prompt; arrays and other shapes are left for upstream validation rather
		// than being relabeled as a structurally different input value.
		if promptText, isLegacyString := prompt.(string); isLegacyString {
			normalizeLegacyTopLevel = true
			if input, hasInput := request["input"]; !hasInput || input == nil {
				request["input"] = promptText
			} else {
				// FORK-ANCHOR: legacy-prompt-input-merge（二开：prompt 字符串与原生 input 并存时
				// 按 messages 分支同口径合并，不再静默丢弃 prompt；同时删除 previous_response_id）
				request["input"] = mergeLegacyPromptInput(promptText, input)
			}
			delete(request, "prompt")
			delete(request, "previous_response_id")
			changed = true
		}
	}
	if _, hasCommands := request["commands"]; hasCommands {
		delete(request, "commands")
		changed = true
	}

	// FORK-ANCHOR: legacy-messages-non-messages-top-level-conversion（二开：messages 为空/非数组、
	// prompt 字符串别名或 input 不可合并分支先转换为 Responses 顶层字段再清理 Chat-only 字段）
	if changed && !topLevelApplied && normalizeLegacyTopLevel {
		if err := applyLegacyResponsesNonMessagesTopLevelFields(cfg, effectiveModel, request); err != nil {
			return body, false, err
		}
		stripLegacyResponsesChatOnlyTopLevelFields(request, legacyResponsesSamplingAllowed(effectiveModel, request))
	}

	if !changed {
		return body, false, nil
	}
	normalized, err := marshalOpenAIUpstreamJSON(request)
	if err != nil {
		return body, false, fmt.Errorf("serialize legacy Responses ingress: %w", err)
	}
	return normalized, true, nil
}

// normalizeOpenAIResponsesLegacyIngressForUpstream also applies the history
// rules of the mapped upstream model to legacy messages. Callers that do not
// know the upstream model pass an empty string and keep history as sent.
// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：上游调用点包装，委托 WithModel，参数顺序按上游）
func normalizeOpenAIResponsesLegacyIngressForUpstream(cfg *config.Config, body []byte, upstreamModel string) ([]byte, bool, error) {
	return normalizeOpenAIResponsesLegacyIngressWithModel(cfg, upstreamModel, body)
}

type convertedLegacyResponsesMessages struct {
	input               any
	instructions        string
	maxOutputTokens     *int
	temperature         *float64
	topP                *float64
	tools               any
	textFormat          json.RawMessage
	reasoningEffort     string
	toolChoice          any
	serviceTier         string
	hasChatTools        bool
	hasChatToolChoice   bool
	hasWebSearchOptions bool
	// FORK-ANCHOR: legacy-messages-reasoning-strip-sampling（二开：记录当前模型是否允许 temperature/top_p）
	samplingAllowed bool
}

// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：messages 分支转换前使用映射后的目标模型，
// 供采样门控与 gAAAA thinking 密文分流使用，不改写请求自身 model）
func convertLegacyResponsesMessages(cfg *config.Config, body []byte, upstreamModel string) (convertedLegacyResponsesMessages, error) {
	var converted convertedLegacyResponsesMessages
	var rawRequest map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &rawRequest); err != nil {
		return converted, fmt.Errorf("normalize legacy Responses messages: %w", err)
	}
	// FORK-ANCHOR: legacy-messages-anthropic-blocks（二开：legacy messages 可能混用
	// Anthropic 风格的 tool_use / tool_result / image 内容块，Chat 解析会静默丢弃，
	// 先改写成 Chat 等价形态再交给 ChatCompletionsToResponses）
	if messages, ok := rawRequest["messages"].([]any); ok {
		if rewritten, blocksChanged := rewriteLegacyResponsesMessageBlocks(messages); blocksChanged {
			rawRequest["messages"] = rewritten
		}
	}
	chatBody, err := marshalOpenAIUpstreamJSON(rawRequest)
	if err != nil {
		return converted, fmt.Errorf("normalize legacy Responses messages: %w", err)
	}
	var chatRequest apicompat.ChatCompletionsRequest
	if err := json.Unmarshal(chatBody, &chatRequest); err != nil {
		return converted, fmt.Errorf("normalize legacy Responses messages: %w", err)
	}
	// FORK-ANCHOR: legacy-messages-normalize-mapped-model（二开：本地 chatRequest 使用映射后模型参与转换判定，
	// 不回写 rawRequest 的 model 字段）
	if model := strings.TrimSpace(upstreamModel); model != "" {
		chatRequest.Model = model
	}
	if rejectsVisibleHistoryReasoning(upstreamModel) {
		dropChatHistoryReasoning(chatRequest.Messages)
	}
	responsesRequest, err := chatCompletionsToResponses(cfg, &chatRequest)
	if err != nil {
		return converted, fmt.Errorf("normalize legacy Responses messages: %w", err)
	}
	// FORK-ANCHOR: legacy-messages-store-include-not-rewritten（二开：responsesRequest.Store 与
	// responsesRequest.Include 有意不取——C→R 转换固定产出 store=false 与
	// include:["reasoning.encrypted_content"]，legacy 入口不回写这两个字段，见
	// applyLegacyResponsesTopLevelFields 上方说明。）
	// FORK-ANCHOR: legacy-ingress-empty-input-check（二开：Input 是 json.Marshal 产物，nil 切片序列化为
	// "null" 而非空串，判空需同时识别 "null"）
	if trimmedInput := bytes.TrimSpace(responsesRequest.Input); len(trimmedInput) == 0 || string(trimmedInput) == "null" {
		return converted, fmt.Errorf("normalize legacy Responses messages: empty input")
	}
	if err := json.Unmarshal(responsesRequest.Input, &converted.input); err != nil {
		return converted, fmt.Errorf("decode normalized legacy Responses input: %w", err)
	}

	converted.instructions = strings.TrimSpace(responsesRequest.Instructions)
	converted.maxOutputTokens = responsesRequest.MaxOutputTokens
	converted.temperature = responsesRequest.Temperature
	converted.topP = responsesRequest.TopP
	converted.serviceTier = strings.TrimSpace(responsesRequest.ServiceTier)
	// FORK-ANCHOR: legacy-messages-reasoning-strip-sampling（二开：复用 ChatCompletionsToResponses
	// 的推理模型判定，推理模型在顶层字段清理阶段剥离 temperature/top_p；Chat reasoning_effort
	// 为空时回退读取原生 reasoning.effort，与非 messages 分支一致）
	converted.reasoningEffort = strings.TrimSpace(chatRequest.ReasoningEffort)
	legacyReasoningEffort := legacyResponsesReasoningEffort(rawRequest)
	converted.samplingAllowed = apicompat.ChatSamplingParamsAllowed(chatRequest.Model, legacyReasoningEffort)
	// FORK-ANCHOR: legacy-messages-response-format-websearch（二开：legacy messages
	// 归一化回写 ChatCompletionsToResponses 已产出的 text.format 与 web_search 工具，
	// 并在顶层字段清理时删除 response_format / web_search_options）
	if responsesRequest.Text != nil && len(responsesRequest.Text.Format) > 0 {
		converted.textFormat = append(json.RawMessage(nil), responsesRequest.Text.Format...)
	}
	converted.hasWebSearchOptions = legacyWebSearchOptionsPresent(rawRequest["web_search_options"])

	// FORK-ANCHOR: rr-low-mixed-tools-per-item（二开：混合 tools 按项合并——Chat 形状项原位
	// 替换为转换结果，原生 custom/namespace/file_search 等项原位保留，不再整段替换）
	if merged, mergedOK := apicompat.ConvertChatToolsToResponsesMerged(rawRequest["tools"], chatRequest.Functions); mergedOK {
		converted.tools = merged
		converted.hasChatTools = true
	}
	converted.hasChatToolChoice = hasChatStyleToolChoice(rawRequest) || rawRequest["function_call"] != nil
	if converted.hasChatToolChoice && len(responsesRequest.ToolChoice) > 0 {
		choice, err := normalizeLegacyResponsesToolChoice(responsesRequest.ToolChoice)
		if err != nil {
			return converted, err
		}
		converted.toolChoice = choice
	}
	return converted, nil
}

// mergeLegacyResponsesInput 把 legacy messages 转换出的历史项与原生 input 合并：
// messages 视为较早的历史放在前面，原生 input 追加在后；字符串 input 按 Responses
// 的字符串简写当作一条 user 消息。无法识别的 input 形状返回 false，调用方保持
// 原有行为。
// FORK-ANCHOR: legacy-messages-input-history-merge（二开：input 与 messages 并存时
// 合并两侧历史，messages 历史在前、原生 input 在后）
func mergeLegacyResponsesInput(legacyInput any, nativeInput any) ([]any, bool) {
	legacyItems, ok := legacyInput.([]any)
	if !ok || len(legacyItems) == 0 {
		return nil, false
	}
	switch native := nativeInput.(type) {
	case []any:
		merged := make([]any, 0, len(legacyItems)+len(native))
		merged = append(merged, legacyItems...)
		merged = append(merged, native...)
		return merged, true
	case string:
		merged := make([]any, 0, len(legacyItems)+1)
		merged = append(merged, legacyItems...)
		merged = append(merged, map[string]any{
			"type":    "message",
			"role":    "user",
			"content": native,
		})
		return merged, true
	default:
		return nil, false
	}
}

// FORK-ANCHOR: legacy-prompt-input-merge（二开：prompt 字符串与原生 input 并存时合并为
// 一条 user 消息在前、原生 input 在后的数组；无法识别的 input 形状保持原样）
func mergeLegacyPromptInput(promptText string, nativeInput any) any {
	promptItem := map[string]any{
		"type":    "message",
		"role":    "user",
		"content": promptText,
	}
	switch native := nativeInput.(type) {
	case []any:
		merged := make([]any, 0, len(native)+1)
		merged = append(merged, promptItem)
		merged = append(merged, native...)
		return merged
	case string:
		return []any{promptItem, map[string]any{
			"type":    "message",
			"role":    "user",
			"content": native,
		}}
	default:
		return nativeInput
	}
}

func hasChatStyleToolChoice(request map[string]any) bool {
	choice, _ := request["tool_choice"].(map[string]any)
	_, ok := choice["function"].(map[string]any)
	return ok
}

func normalizeLegacyResponsesToolChoice(raw json.RawMessage) (any, error) {
	var choice any
	if err := json.Unmarshal(raw, &choice); err != nil {
		return nil, fmt.Errorf("normalize legacy Responses tool_choice: %w", err)
	}
	object, ok := choice.(map[string]any)
	if !ok || strings.TrimSpace(firstNonEmptyString(object["type"])) != "function" {
		return choice, nil
	}
	function, ok := object["function"].(map[string]any)
	if !ok {
		return choice, nil
	}
	name := strings.TrimSpace(firstNonEmptyString(function["name"]))
	if name == "" {
		return choice, nil
	}
	return map[string]any{"type": "function", "name": name}, nil
}

// FORK-ANCHOR: legacy-messages-non-messages-top-level-conversion（二开：非 messages 分支复用
// apicompat 共享顶层字段转换，max_tokens/max_completion_tokens、response_format、Chat 形状
// tools/functions/tool_choice/function_call 与 web_search_options 转为 Responses 形状而非直接删除）
func applyLegacyResponsesNonMessagesTopLevelFields(cfg *config.Config, model string, request map[string]any) error {
	projected := make(map[string]any, 8)
	for _, key := range []string{
		"max_tokens", "max_completion_tokens", "response_format",
		"tools", "functions", "tool_choice", "function_call", "web_search_options",
	} {
		if value, ok := request[key]; ok {
			projected[key] = value
		}
	}
	raw, err := marshalOpenAIUpstreamJSON(projected)
	if err != nil {
		return fmt.Errorf("normalize legacy Responses top-level fields: %w", err)
	}
	var chatRequest apicompat.ChatCompletionsRequest
	if err := json.Unmarshal(raw, &chatRequest); err != nil {
		return fmt.Errorf("normalize legacy Responses top-level fields: %w", err)
	}
	// FORK-ANCHOR: legacy-ingress-non-messages-effort-validation（二开：非 messages 分支补
	// GPT-6.x reasoning_effort 校验，与 messages 分支口径一致）
	chatRequest.ReasoningEffort = legacyResponsesReasoningEffort(request)
	if err := openai.ValidateGPT61ReasoningEffort(model, chatRequest.ReasoningEffort); err != nil {
		return err
	}
	converted, err := apicompat.ConvertChatTopLevelFieldsToResponses(&chatRequest, configuredMinOutputTokens(cfg))
	if err != nil {
		return err
	}
	if converted.MaxOutputTokens != nil {
		request["max_output_tokens"] = *converted.MaxOutputTokens
	}
	if converted.Text != nil && len(converted.Text.Format) > 0 {
		textObject, _ := request["text"].(map[string]any)
		if textObject == nil {
			textObject = map[string]any{}
		}
		textObject["format"] = converted.Text.Format
		request["text"] = textObject
	}
	// FORK-ANCHOR: rr-low-mixed-tools-per-item（二开：非 messages 分支同样按项合并混合 tools，
	// 原生工具项不再被 Chat 转换结果整段覆盖）
	if merged, mergedOK := apicompat.ConvertChatToolsToResponsesMerged(request["tools"], chatRequest.Functions); mergedOK {
		request["tools"] = merged
	}
	if legacyWebSearchOptionsPresent(request["web_search_options"]) {
		request["tools"] = appendLegacyWebSearchTool(request["tools"])
	}
	if hasChatStyleToolChoice(request) || request["function_call"] != nil {
		if len(converted.ToolChoice) > 0 {
			choice, err := normalizeLegacyResponsesToolChoice(converted.ToolChoice)
			if err != nil {
				return err
			}
			request["tool_choice"] = choice
		}
	}
	return nil
}

// FORK-ANCHOR: legacy-messages-store-include-not-rewritten（二开：legacy 入口不回写 store/include。
// C→R 转换（ChatCompletionsToResponses）固定产出 store=false 与 include:["reasoning.encrypted_content"]，
// 但 convertedLegacyResponsesMessages 有意不携带这两个字段：legacy messages 客户端没有这两个
// Chat 字段可转换，主动补写会改变请求语义（store 影响服务端历史、include 影响响应体积与
// 上游能力要求）。裁决：保持现状不回写，差异文档化，留待实测后再定。）
func applyLegacyResponsesTopLevelFields(request map[string]any, legacy convertedLegacyResponsesMessages) {
	if legacy.instructions != "" && strings.TrimSpace(firstNonEmptyString(request["instructions"])) == "" {
		request["instructions"] = legacy.instructions
	}
	if legacy.maxOutputTokens != nil {
		request["max_output_tokens"] = *legacy.maxOutputTokens
	}
	if legacy.temperature != nil {
		request["temperature"] = *legacy.temperature
	}
	if legacy.topP != nil {
		request["top_p"] = *legacy.topP
	}
	// FORK-ANCHOR: legacy-messages-response-format-websearch（二开：回写 response_format 生成的 text.format）
	if len(legacy.textFormat) > 0 {
		textObject, _ := request["text"].(map[string]any)
		if textObject == nil {
			textObject = map[string]any{}
		}
		textObject["format"] = legacy.textFormat
		request["text"] = textObject
	}
	if legacy.hasChatTools && legacy.tools != nil {
		request["tools"] = legacy.tools
	}
	// FORK-ANCHOR: legacy-messages-websearch-tool-append（二开：web_search_options 生成的
	// web_search 工具追加到 tools；按项合并后转换结果不再自带 web_search，这里统一补齐，
	// appendLegacyWebSearchTool 对已存在的 web_search 类工具不重复追加）
	if legacy.hasWebSearchOptions {
		request["tools"] = appendLegacyWebSearchTool(request["tools"])
	}
	// FORK-ANCHOR: legacy-messages-reasoning-effort-precedence（二开：messages 与非 messages 分支共用
	// reasoning_effort 覆盖规则，保留原生 reasoning 其它字段）
	applyLegacyResponsesReasoningEffort(request, legacy.reasoningEffort)
	if legacy.hasChatToolChoice && legacy.toolChoice != nil {
		request["tool_choice"] = legacy.toolChoice
	}
	if legacy.serviceTier != "" {
		request["service_tier"] = legacy.serviceTier
	}
	// FORK-ANCHOR: legacy-messages-chat-only-top-level-strip（二开：删除已转换或 Responses
	// 协议不接受的 Chat-only 顶层字段，避免带到 Responses 上游）
	stripLegacyResponsesChatOnlyTopLevelFields(request, legacy.samplingAllowed)
}

// FORK-ANCHOR: legacy-messages-reasoning-strip-sampling（二开：推理模型不接受 temperature/top_p，剥离顶层采样参数）
// FORK-ANCHOR: legacy-messages-chat-only-top-level-strip（二开：删除已转换或 Responses
// 协议不接受的 Chat-only 顶层字段，避免带到 Responses 上游）
func stripLegacyResponsesChatOnlyTopLevelFields(request map[string]any, samplingAllowed bool) {
	// FORK-ANCHOR: legacy-messages-reasoning-effort-to-reasoning（二开：顶层 reasoning_effort
	// 转成 Responses 的 reasoning.effort，避免非 messages 分支直接删除导致推理档位丢失；
	// 与非 messages 分支共享同一覆盖与保留规则）
	if effort, ok := request["reasoning_effort"].(string); ok {
		applyLegacyResponsesReasoningEffort(request, effort)
	}
	if !samplingAllowed {
		delete(request, "temperature")
		delete(request, "top_p")
	}
	for _, key := range []string{
		"max_tokens", "max_completion_tokens", "reasoning_effort",
		"functions", "function_call", "response_format", "web_search_options",
		"frequency_penalty", "presence_penalty", "logprobs", "seed", "stream_options",
		"logit_bias", "n",
	} {
		delete(request, key)
	}
}

// FORK-ANCHOR: legacy-messages-reasoning-strip-sampling（二开：非 messages 分支按映射后目标模型
// 与统一的 effort 优先级判定是否保留 temperature/top_p）
// legacyResponsesSamplingAllowed 在没有经过 convertLegacyResponsesMessages 的分支里，
// 优先使用映射后的目标模型，从请求本身读取推理档位，判断是否应保留 temperature/top_p。
func legacyResponsesSamplingAllowed(mappedModel string, request map[string]any) bool {
	model := strings.TrimSpace(mappedModel)
	if model == "" {
		model, _ = request["model"].(string)
		model = strings.TrimSpace(model)
	}
	return apicompat.ChatSamplingParamsAllowed(model, legacyResponsesReasoningEffort(request))
}

// FORK-ANCHOR: legacy-messages-reasoning-effort-precedence（二开：抽取共享 effort 解析，
// 顶层 reasoning_effort 优先于原生 reasoning.effort，messages 与非 messages 分支共用）
func legacyResponsesReasoningEffort(request map[string]any) string {
	if effort, ok := request["reasoning_effort"].(string); ok {
		if trimmed := strings.TrimSpace(effort); trimmed != "" {
			return trimmed
		}
	}
	if reasoning, ok := request["reasoning"].(map[string]any); ok {
		effort, _ := reasoning["effort"].(string)
		return strings.TrimSpace(effort)
	}
	return ""
}

// FORK-ANCHOR: legacy-messages-reasoning-effort-precedence（二开：顶层 reasoning_effort 强制覆盖
// 原生 reasoning.effort，无原生 summary 时补 summary="auto"，保留其它原生 reasoning 字段）
// FORK-ANCHOR: rr-low-effort-lowercase-on-write（二开：effort 写出前统一小写去空白，
// 与 EqualFold 校验口径一致，避免客户端传 "None"/"HIGH" 时原样进上游 reasoning.effort）
func applyLegacyResponsesReasoningEffort(request map[string]any, effort string) {
	trimmed := strings.ToLower(strings.TrimSpace(effort))
	if trimmed == "" {
		return
	}
	switch reasoning := request["reasoning"].(type) {
	case nil:
		request["reasoning"] = map[string]any{"effort": trimmed, "summary": "auto"}
	case map[string]any:
		reasoning["effort"] = trimmed
		if summary, _ := reasoning["summary"].(string); strings.TrimSpace(summary) == "" {
			reasoning["summary"] = "auto"
		}
	}
}

// FORK-ANCHOR: legacy-messages-websearch-options-present（二开：判断 legacy 请求是否带 web_search_options 对象）
// legacyWebSearchOptionsPresent 判断 legacy 请求是否带了 web_search_options 对象。
func legacyWebSearchOptionsPresent(value any) bool {
	options, ok := value.(map[string]any)
	return ok && options != nil
}

// FORK-ANCHOR: legacy-messages-websearch-tool-append（二开：在已有工具列表里补充 web_search 工具）
// appendLegacyWebSearchTool 在已有工具列表里补充 web_search 工具；已有 web_search
// 类工具时不重复追加。
func appendLegacyWebSearchTool(existing any) []any {
	tools, _ := existing.([]any)
	for _, rawTool := range tools {
		tool, _ := rawTool.(map[string]any)
		toolType, _ := tool["type"].(string)
		toolType = strings.ToLower(strings.TrimSpace(toolType))
		if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" {
			return tools
		}
	}
	updated := make([]any, 0, len(tools)+1)
	updated = append(updated, tools...)
	updated = append(updated, map[string]any{"type": "web_search"})
	return updated
}
