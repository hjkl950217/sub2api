package apicompat

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
)

// ResponsesToAnthropicRequest converts a Responses API request into an
// Anthropic Messages request. This is the reverse of AnthropicToResponses and
// enables Anthropic platform groups to accept OpenAI Responses API requests
// by converting them to the native /v1/messages format before forwarding upstream.
func ResponsesToAnthropicRequest(req *ResponsesRequest) (*AnthropicRequest, error) {
	return ResponsesToAnthropicRequestWithOptions(req, ResponsesAnthropicOptions{})
}

// ResponsesAnthropicOptions describes capabilities of the actual upstream.
// Legacy/unknown compatible providers retain the original conversion policy.
type ResponsesAnthropicOptions struct {
	MidConversationSystem bool
	// FORK-ANCHOR: responses-anthropic-native-target（二开：原生 Anthropic 目标启用严格 effort 枚举与 thinking.enabled 采样参数清理）
	NativeAnthropicTarget bool
	// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：反向能力位——零值 = 上游支持
	// Files API（file_id 还原为 source.type=file，保持现状）；置 true 时 file_id 降级为 text 占位块。
	// 仅官方 Anthropic（api.anthropic.com）支持 Files API，第三方兼容上游不支持。）
	DisableFileSource bool
}

func ResponsesToAnthropicRequestWithOptions(req *ResponsesRequest, opts ResponsesAnthropicOptions) (*AnthropicRequest, error) {
	isOpus55 := claude.IsOpus55(req.Model)
	isSonnet55 := claude.IsSonnet55(req.Model)
	isHaiku55 := claude.IsHaiku55(req.Model)
	isFableOrMythos52 := claude.IsFable52(req.Model) || claude.IsMythos52(req.Model)
	isAdaptiveModel := claude.PreservesThinkingSignatures(req.Model)
	// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开：信封解码不再限定 5 个 adaptive 模型，带 anthropic-thinking-v1: 信封即还原签名 thinking 块）
	// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：能力位透传到输入转换）
	system, messages, err := convertResponsesInputToAnthropicWithSystem(req.Instructions, req.Input, true, opts.MidConversationSystem, opts.DisableFileSource, req.chatInputAudio)
	if err != nil {
		return nil, err
	}
	// FORK-ANCHOR: responses-anthropic-messages-invariants（二开：补齐 Anthropic「messages 非空且首条为 user」不变量）
	messages = ensureAnthropicMessagesInvariants(messages, opts.NativeAnthropicTarget)

	// FORK-ANCHOR: responses-anthropic-text-format-known-limitation（二开：已知限制文档化。
	// Responses 的 text.format 与 Chat 的 response_format（经 chatcompletions_to_responses.go
	// 写入 ResponsesText.Format）在 R→M / C→M 链路被丢弃：Anthropic Messages 没有
	// json_schema 结构化输出能力，无法等价承载。裁决：文档化、不返回 400，
	// 需要结构化输出的客户端应直连 OpenAI 平台。）
	out := &AnthropicRequest{
		Model:       req.Model,
		Messages:    messages,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      req.Stream,
	}

	if len(system) > 0 {
		out.System = system
	}

	// FORK-ANCHOR: anthropic-stop-sequences-responses-mapping（Responses 的
	// stop 是 string 或 []string；转成 Anthropic 的 stop_sequences，不再静默丢弃）
	if stopSeqs := responsesStopToAnthropicStopSeqs(req.Stop); len(stopSeqs) > 0 {
		out.StopSeqs = stopSeqs
	}

	// max_output_tokens → max_tokens
	// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
	// 在 8192 默认注入之前判定是否「客户端显式指定」，默认值不当作显式）
	explicitMaxTokens := req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0
	if explicitMaxTokens {
		out.MaxTokens = *req.MaxOutputTokens
	}
	if out.MaxTokens == 0 {
		// Anthropic requires max_tokens; default to a sensible value.
		out.MaxTokens = 8192
	}

	// Convert tools
	if len(req.Tools) > 0 {
		out.Tools = convertResponsesToAnthropicTools(req.Tools)
	}

	// Convert tool_choice (reverse of convertAnthropicToolChoiceToResponses)
	if len(req.ToolChoice) > 0 {
		tc, err := convertResponsesToAnthropicToolChoice(req.ToolChoice)
		if err != nil {
			return nil, fmt.Errorf("convert tool_choice: %w", err)
		}
		out.ToolChoice = tc
	}
	// FORK-ANCHOR: responses-to-anthropic-parallel-tool-calls（二开：parallel_tool_calls=false 写进 tool_choice.disable_parallel_tool_use）
	// FORK-ANCHOR: responses-to-anthropic-parallel-tool-calls-requires-tools（二开：无 tools 时不合成 tool_choice，避免严格上游 400）
	if req.ParallelToolCalls != nil && !*req.ParallelToolCalls && len(out.Tools) > 0 {
		merged, err := applyAnthropicDisableParallelToolUse(out.ToolChoice)
		if err != nil {
			return nil, fmt.Errorf("convert parallel_tool_calls: %w", err)
		}
		out.ToolChoice = merged
	}

	// Claude 5.5/5.6 and Fable/Mythos 5.2 reject manual thinking.
	// Fable/Mythos 5.2 and Opus/Sonnet 5.5/5.6 additionally reject
	// forced tool use; Haiku 5.5 accepts it (starts with the tool call, no thinking
	// block). Sonnet 5.5 supports between_tools to disable up-front thinking;
	// Haiku 5.5 uses disabled (at high effort or below) instead.
	// Resolve the upstream model before conversion: client aliases need not
	// identify a Claude model.
	if isAdaptiveModel {
		var choice struct {
			Type string `json:"type"`
		}
		if len(out.ToolChoice) > 0 {
			if err := json.Unmarshal(out.ToolChoice, &choice); err != nil {
				return nil, fmt.Errorf("invalid tool_choice: %w", err)
			}
		}
		if (choice.Type == "any" || choice.Type == "tool") && !isHaiku55 {
			return nil, fmt.Errorf("%s does not support forced tool_choice; use auto or none", req.Model)
		}
		effort := "medium"
		if isSonnet55 || isFableOrMythos52 {
			effort = "high"
		}
		if isSonnet55 {
			if req.Temperature != nil && *req.Temperature != 1 {
				return nil, fmt.Errorf("claude-sonnet-5-5 does not support non-default temperature")
			}
			if req.TopP != nil && (*req.TopP < 0.99 || *req.TopP > 1) {
				return nil, fmt.Errorf("claude-sonnet-5-5 does not support non-default top_p")
			}
		}
		// FORK-ANCHOR: opus55-adaptive-sampling-validation（二开：Opus 5.5 与 Fable/Mythos 5.2
		// 一样拒绝非默认 temperature/top_p；adaptive 分支提前 return 绕过了通用裁剪，这里补齐校验。
		// 吸收上游 0.2.32：并上 claude.Claude56ModelID，Opus/Sonnet 5.6 带任何采样参数即 400，比 Opus 5.5 更严）
		// 依据与边界：
		// 1) 默认路径 Anthropic 官方文档已回答：anthropic-version: 2026-10-21
		// 对所有模型拒绝 temperature/top_p/top_k（含默认值，返回 400）。sub2api
		// 默认 anthropic-version 即 2026-10-21（claude.DefaultAPIVersion，
		// internal/pkg/claude/constants.go）。当前规则放行显式默认值
		// （temperature=1/top_p=0.99），与上游行为不一致，但上游会拦，
		// 无交付非法请求风险。
		// 2) 上游 issue #8625（上游提交 75290a9f2）：opus-4-8 对 temperature: 1
		// 返回 400（出站 anthropic-version 为 2023-06-01），claude.RejectsTemperature
		// （internal/pkg/claude/sampling.go）据此归组；opus-5-5 进该组是上游按世系
		// 归组，未见单独 400 证据。
		// 3) 上游 5.6 先例（ecd938cde，0.2.32 落地为 claude.Claude56ModelID）：Opus/Sonnet 5.6
		// 带任何采样参数即 400（更严），已并入本条件。
		// 4) 待实测：legacy 路径（2023-06-01）Opus 5.5 的 top_p/top_k 仍无官方依据；
		// 显式默认值 temperature=1/top_p=0.99 与 top_p=1.0 在 legacy 路径的行为待实测。
		if isHaiku55 || isFableOrMythos52 || isOpus55 || claude.Claude56ModelID(req.Model) != "" {
			if req.Temperature != nil && *req.Temperature != 1 {
				return nil, fmt.Errorf("%s does not support non-default temperature", req.Model)
			}
			if req.TopP != nil && *req.TopP != 0.99 {
				return nil, fmt.Errorf("%s does not support non-default top_p", req.Model)
			}
			if req.Temperature != nil && req.TopP != nil {
				return nil, fmt.Errorf("%s does not allow temperature and top_p together; omit both", req.Model)
			}
		}
		if req.Reasoning != nil && req.Reasoning.Effort != "" {
			effort = req.Reasoning.Effort
		}
		if isSonnet55 && effort == "none" {
			// OpenAI's no-reasoning request maps to Sonnet 5.5's lowest
			// thinking mode. between_tools still preserves signed progress
			// blocks produced during tool use.
			out.Thinking = &AnthropicThinking{Type: "between_tools"}
			if out.OutputConfig == nil {
				out.OutputConfig = &AnthropicOutputConfig{}
			}
			out.OutputConfig.Effort = "low"
			return out, nil
		}
		if isHaiku55 && effort == "none" {
			// Haiku 5.5's lowest thinking mode is disabled (valid at high
			// effort or below); low keeps token spend minimal like Sonnet above.
			out.Thinking = &AnthropicThinking{Type: "disabled"}
			if out.OutputConfig == nil {
				out.OutputConfig = &AnthropicOutputConfig{}
			}
			out.OutputConfig.Effort = "low"
			return out, nil
		}
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
		default:
			return nil, fmt.Errorf("%s does not support reasoning effort %q; use low, medium, high, xhigh or max", req.Model, effort)
		}
		out.Thinking = &AnthropicThinking{Type: "adaptive"}
		out.OutputConfig = &AnthropicOutputConfig{Effort: effort}
		return out, nil
	}

	// reasoning.effort → output_config.effort + thinking
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		if opts.NativeAnthropicTarget {
			// FORK-ANCHOR: responses-anthropic-native-target（二开：原生 Anthropic 目标不得写出 none/minimal/xhigh 等非法 output_config.effort）
			switch req.Reasoning.Effort {
			case "none":
				// OpenAI 的关闭推理语义对应不写 output_config 与 thinking。
				return out, nil
			case "minimal":
				// OpenAI 的最低档位映射到 Anthropic 合法的最低档 low，且不开启 thinking。
				out.OutputConfig = &AnthropicOutputConfig{Effort: "low"}
				return out, nil
			}
			effort := mapResponsesEffortToAnthropic(req.Reasoning.Effort)
			switch effort {
			case "low", "medium", "high", "max":
			default:
				effort = "medium"
			}
			out.OutputConfig = &AnthropicOutputConfig{Effort: effort}
			if effort != "low" {
				if claude.RequiresAdaptiveThinking(req.Model) {
					out.Thinking = &AnthropicThinking{Type: "adaptive"}
				} else {
					out.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: defaultThinkingBudget(effort),
					}
				}
			}
		} else {
			// FORK-ANCHOR: responses-to-anthropic-effort-none（二开：none/minimal 是
			// OpenAI 语义里的关闭或最低推理，不能映射成开启 thinking 加 10240 预算；
			// 仍保留 output_config.effort，供 Gemini 兼容层识别最低思考档位）
			if req.Reasoning.Effort == "none" || req.Reasoning.Effort == "minimal" {
				out.OutputConfig = &AnthropicOutputConfig{Effort: req.Reasoning.Effort}
				return out, nil
			}
			effort := mapResponsesEffortToAnthropic(req.Reasoning.Effort)
			out.OutputConfig = &AnthropicOutputConfig{Effort: effort}
			// Enable thinking for non-low efforts. Adaptive-only models (Fable 5,
			// Opus 4.7+, Sonnet 5+) reject thinking.type="enabled" plus a manual
			// budget_tokens, so they must use adaptive mode with
			// output_config.effort controlling depth.
			if effort != "low" {
				if claude.RequiresAdaptiveThinking(req.Model) {
					out.Thinking = &AnthropicThinking{Type: "adaptive"}
				} else {
					out.Thinking = &AnthropicThinking{
						Type:         "enabled",
						BudgetTokens: defaultThinkingBudget(effort),
					}
				}
			}
		}
	}
	// FORK-ANCHOR: responses-anthropic-native-target-sampling（二开：thinking.type=enabled 时丢弃非默认 temperature/top_p）
	if opts.NativeAnthropicTarget && out.Thinking != nil && out.Thinking.Type == "enabled" {
		out.Temperature = nil
		out.TopP = nil
	}
	// FORK-ANCHOR: responses-anthropic-native-sampling-clamp（二开：原生 Anthropic 目标把 temperature/top_p 裁剪到 [0,1]，Responses 允许 0–2 越界会被上游 400）
	if opts.NativeAnthropicTarget {
		out.Temperature = clampAnthropicUnitInterval(out.Temperature)
		out.TopP = clampAnthropicUnitInterval(out.TopP)
	}
	// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式值低于 thinking
	// 预算返回 400 冲突，默认 8192 仍按现状抬高）
	if err := ensureMaxTokensAboveThinkingBudget(out, explicitMaxTokens); err != nil {
		return nil, err
	}

	return out, nil
}

// clampAnthropicUnitInterval 把采样参数裁剪到 Anthropic 的 [0,1] 区间；nil 原样返回。
func clampAnthropicUnitInterval(v *float64) *float64 {
	if v == nil {
		return nil
	}
	clamped := *v
	if clamped < 0 {
		clamped = 0
	} else if clamped > 1 {
		clamped = 1
	}
	return &clamped
}

// thinkingBudgetMaxTokensPadding is the room left above budget_tokens when
// max_tokens has to be raised; same value as antigravity.MaxTokensBudgetPadding.
const thinkingBudgetMaxTokensPadding = 1000

// AnthropicRequestConflict 表示客户端显式参数与转换目标能力冲突，调用方应回 400
// 而不是 failover 换号（换号不会改变参数冲突）。
// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：新增冲突错误类型）
type AnthropicRequestConflict struct {
	Message string
}

func (e *AnthropicRequestConflict) Error() string { return e.Message }

// ensureMaxTokensAboveThinkingBudget keeps an enabled thinking budget valid.
// Anthropic requires max_tokens > thinking.budget_tokens, but the effort-derived
// budget (high 10240, max 32768) is larger than the 8192 default used when the
// Responses request carries no max_output_tokens, and Codex never sends one,
// so every effort above medium was rejected with a 400. Raise max_tokens the
// same way the Antigravity transformer does (ensureMaxTokensGreaterThanBudget).
//
// explicit 区分两种来源：默认 8192（Codex 等客户端从不发送 max_output_tokens）
// 按现状抬高；客户端显式指定的值低于或等于预算时返回 *AnthropicRequestConflict
// （等于预算也不满足 Anthropic「max_tokens > budget_tokens」硬约束，同样拒绝），
// 由调用方回 400 说明冲突，不静默改写客户端意图。
// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式值低于预算返回冲突错误）
func ensureMaxTokensAboveThinkingBudget(out *AnthropicRequest, explicit bool) error {
	if out == nil || out.Thinking == nil || out.Thinking.Type != "enabled" {
		return nil
	}
	if budget := out.Thinking.BudgetTokens; budget > 0 && out.MaxTokens <= budget {
		if explicit {
			return &AnthropicRequestConflict{
				Message: fmt.Sprintf("max_output_tokens (%d) must be greater than thinking budget_tokens (%d); increase max_output_tokens or lower the reasoning effort", out.MaxTokens, budget),
			}
		}
		out.MaxTokens = budget + thinkingBudgetMaxTokensPadding
	}
	return nil
}

// defaultThinkingBudget returns a sensible thinking budget based on effort level.
func defaultThinkingBudget(effort string) int {
	switch effort {
	case "low":
		return 1024
	case "medium":
		return 4096
	case "high":
		return 10240
	case "max":
		return 32768
	default:
		return 10240
	}
}

// mapResponsesEffortToAnthropic converts OpenAI Responses reasoning effort to
// Anthropic effort levels. Reverse of mapAnthropicEffortToResponses.
//
//	low    → low
//	medium → medium
//	high   → high
//	xhigh  → max
//
// responsesStopToAnthropicStopSeqs 把 Responses 的 stop（string 或 []string）
// 转成 Anthropic stop_sequences。空值与非法形态返回 nil。
// anthropicMaxStopSequences 是 Anthropic stop_sequences 的上限；超过会被上游 400。
const anthropicMaxStopSequences = 4

func responsesStopToAnthropicStopSeqs(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single = strings.TrimSpace(single); single != "" {
			return []string{single}
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		// FORK-ANCHOR: anthropic-stop-sequences-trim-dedup-cap（二开：列表分支统一 trim、去重并截断到 Anthropic 上限 4 条，避免带空白序列匹配不到与超限 400）
		out := make([]string, 0, len(list))
		seen := make(map[string]struct{}, len(list))
		for _, s := range list {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
			if len(out) >= anthropicMaxStopSequences {
				break
			}
		}
		return out
	}
	return nil
}

func mapResponsesEffortToAnthropic(effort string) string {
	if effort == "xhigh" {
		return "max"
	}
	return effort // low→low, medium→medium, high→high, unknown→passthrough
}

// convertResponsesInputToAnthropic extracts system prompt and messages from
// a Responses API instructions + input array. Returns the system as raw JSON
// (for Anthropic's polymorphic system field) and a list of Anthropic messages.
func convertResponsesInputToAnthropic(instructions string, inputRaw json.RawMessage, preserveThinking bool, audioInputs ...map[int]map[int]string) (json.RawMessage, []AnthropicMessage, error) {
	return convertResponsesInputToAnthropicWithSystem(instructions, inputRaw, preserveThinking, false, false, audioInputs...)
}

// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：disableFileSource 透传到
// user 消息分片转换；false = 上游支持 Files API，file_id 仍还原为 source.type=file）
func convertResponsesInputToAnthropicWithSystem(instructions string, inputRaw json.RawMessage, preserveThinking, inlineSystem, disableFileSource bool, audioInputs ...map[int]map[int]string) (json.RawMessage, []AnthropicMessage, error) {
	var systemParts []string
	if strings.TrimSpace(instructions) != "" {
		systemParts = append(systemParts, strings.TrimSpace(instructions))
	}

	// Try as plain string input.
	var inputStr string
	if err := json.Unmarshal(inputRaw, &inputStr); err == nil {
		content, _ := json.Marshal(inputStr)
		var system json.RawMessage
		if len(systemParts) > 0 {
			system, _ = json.Marshal(strings.Join(systemParts, "\n\n"))
		}
		return system, []AnthropicMessage{{Role: "user", Content: content}}, nil
	}

	var items []ResponsesInputItem
	if err := json.Unmarshal(inputRaw, &items); err != nil {
		return nil, nil, fmt.Errorf("parse responses input: %w", err)
	}

	var messages []AnthropicMessage
	// System/developer items after the first model output item are kept in
	// place as user <system-reminder> messages instead of being joined into the
	// top-level system, so system stays stable across turns and the previous
	// turn's messages remain a prefix of the next one (prompt caching).
	seenModelOutput := false

	// FORK-ANCHOR: web-search-call-legacy-id-convention（二开：保留输入项下标，用于空 ID 的确定性回退）
	// FORK-ANCHOR: responses-anthropic-empty-call-id-fallback（二开：空 call_id 按输入项下标生成确定性唯一 ID，并按顺序配对）
	var pendingEmptyCallIDs []string
	for itemIndex, item := range items {
		var audioParts map[int]string
		if len(audioInputs) > 0 {
			audioParts = audioInputs[0][itemIndex]
		}
		if item.Role == "assistant" || item.Type == "function_call" || item.Type == "reasoning" {
			seenModelOutput = true
		}
		switch {
		case item.Role == "system" || item.Role == "developer":
			text := extractTextFromContent(item.Content)
			if text == "" {
				continue
			}
			if inlineSystem && len(messages) > 0 {
				messages = append(messages, anthropicMessageFromBlocks("system", []AnthropicContentBlock{{Type: "text", Text: text}}))
				continue
			}
			if inlineSystem {
				// 二开：会话中系统启用但尚无可安置消息时，保持原行为并入顶层 system
				systemParts = append(systemParts, text)
				continue
			}
			if !seenModelOutput {
				systemParts = append(systemParts, text)
				continue
			}
			content, _ := json.Marshal("<system-reminder>\n" + text + "\n</system-reminder>")
			messages = append(messages, AnthropicMessage{
				Role:    "user",
				Content: content,
			})

		case item.Type == "function_call":
			// function_call → assistant message with tool_use block
			input := responsesFunctionArgumentsToAnthropicInput(item.Arguments)
			// FORK-ANCHOR: responses-anthropic-empty-call-id-fallback（二开：空 call_id 生成非空唯一 ID 并入队等待配对）
			toolUseID := fromResponsesCallIDToAnthropic(item.CallID)
			if strings.TrimSpace(item.CallID) == "" {
				toolUseID = fmt.Sprintf("toolu_responses_index_%d", itemIndex)
				pendingEmptyCallIDs = append(pendingEmptyCallIDs, toolUseID)
			}
			block := AnthropicContentBlock{
				Type:  "tool_use",
				ID:    toolUseID,
				Name:  item.Name,
				Input: input,
			}
			blockJSON, _ := json.Marshal([]AnthropicContentBlock{block})
			messages = append(messages, AnthropicMessage{
				Role:    "assistant",
				Content: blockJSON,
			})

		case item.Type == "function_call_output":
			// function_call_output → user message with tool_result block
			// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：file_id 能力位透传到工具结果）
			contentJSON := responsesFunctionOutputToAnthropicContent(item, disableFileSource)
			// FORK-ANCHOR: responses-anthropic-empty-call-id-fallback（二开：空 call_id 的输出按序领取此前空 call_id 调用生成的 ID）
			toolUseID := fromResponsesCallIDToAnthropic(item.CallID)
			if strings.TrimSpace(item.CallID) == "" && len(pendingEmptyCallIDs) > 0 {
				toolUseID = pendingEmptyCallIDs[0]
				pendingEmptyCallIDs = pendingEmptyCallIDs[1:]
			}
			block := AnthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: toolUseID,
				Content:   contentJSON,
			}
			blockJSON, _ := json.Marshal([]AnthropicContentBlock{block})
			messages = append(messages, AnthropicMessage{
				Role:    "user",
				Content: blockJSON,
			})

		case item.Type == "reasoning":
			// Only decode marked Anthropic bridge envelopes, not arbitrary
			// OpenAI ciphertext. The upstream remains responsible for signature validation.
			if preserveThinking && strings.HasPrefix(item.EncryptedContent, anthropicThinkingEnvelopePrefix) {
				block, err := decodeAnthropicThinking(item.EncryptedContent)
				if err != nil {
					return nil, nil, err
				}
				// FORK-ANCHOR: rm-low-synthetic-signature-envelope-drop（二开：合成 thinking 签名
				// sub2api-native-thought-v1 不是可回放密文，解信封时丢弃整个 thinking 块，与
				// Chat→Responses 入口（chatcompletions_to_responses.go 的同名规则）对称）
				if block.Signature == responsesBridgeSyntheticThinkingSignature {
					continue
				}
				content, err := json.Marshal([]AnthropicContentBlock{block})
				if err != nil {
					return nil, nil, err
				}
				messages = append(messages, AnthropicMessage{Role: "assistant", Content: content})
			}

		// FORK-ANCHOR: responses-to-anthropic-web-search-call-input（二开：Responses 历史里的
		// web_search_call 输入项还原成 Anthropic server_tool_use + web_search_tool_result 块）
		case item.Type == "web_search_call":
			if item.Status != "completed" {
				continue
			}
			// FORK-ANCHOR: web-search-call-legacy-id-convention（二开：legacy ws_legacy_ 前缀还原
			// 原始 srvtoolu_ ID；native 沿用 srvtoolu_+item.ID 约定，空 ID 用确定性非空回退）
			toolUseID := restoreWebSearchCallToolUseID(item.ID, itemIndex)
			query := ""
			if item.Action != nil {
				query = item.Action.Query
			}
			inputJSON, _ := json.Marshal(map[string]string{"query": query})
			blocks := []AnthropicContentBlock{
				{Type: "server_tool_use", ID: toolUseID, Name: "web_search", Input: inputJSON},
				{Type: "web_search_tool_result", ToolUseID: toolUseID, Content: webSearchCallResults(&ResponsesOutput{Action: item.Action})},
			}
			content, err := json.Marshal(blocks)
			if err != nil {
				return nil, nil, err
			}
			messages = append(messages, AnthropicMessage{Role: "assistant", Content: content})

		case item.Role == "user":
			// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：file_id 能力位透传）
			content, err := convertResponsesUserToAnthropicContent(item.Content, disableFileSource, audioParts)
			if err != nil {
				return nil, nil, err
			}
			// 内容里只有网关不认识的分片时，sanitize 会得到空串。Anthropic 拒收
			// 空内容消息（"all messages must have non-empty content"），整条丢掉
			// 比发一条必然 400 的消息更可用。
			if anthropicContentIsEmpty(content) {
				continue
			}
			messages = append(messages, AnthropicMessage{
				Role:    "user",
				Content: content,
			})

		case item.Role == "assistant":
			content, err := convertResponsesAssistantToAnthropicContent(item.Content)
			if err != nil {
				return nil, nil, err
			}
			// 同上：分片全不认识时会退化成单个空 text 块，而 Anthropic 拒收
			// 空文本块（"text content blocks must contain non-whitespace text"）。
			if anthropicContentIsEmpty(content) || anthropicContentIsOnlyBlankText(content) {
				continue
			}
			messages = append(messages, AnthropicMessage{
				Role:    "assistant",
				Content: content,
			})

		default:
			// 未知 role/type —— 尽量当作 user 消息保留其中的文本/图片。
			// 必须走与真实 user 消息同一套白名单转换：直接透传 item.Content 会把
			// Responses 专有的分片类型（reasoning_text、web_search_call 的载荷等）
			// 原样发给 Anthropic，上游只会回 400 把整轮打挂。
			if item.Content == nil {
				continue
			}
			// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：file_id 能力位透传）
			content, err := convertResponsesUserToAnthropicContent(item.Content, disableFileSource)
			if err != nil {
				return nil, nil, err
			}
			if anthropicContentIsEmpty(content) {
				continue
			}
			messages = append(messages, AnthropicMessage{
				Role:    "user",
				Content: content,
			})
		}
	}

	// Repair tool_use/tool_result pairing, then merge consecutive same-role
	// messages (Anthropic requires alternating roles). The first merge groups
	// parallel calls (and their results) so the pairing pass sees them together;
	// the pairing pass may re-split a user turn (e.g. when an injected message
	// sat between a call and its output), so a second merge restores alternation.
	messages = mergeConsecutiveMessages(messages)
	messages = normalizeAnthropicToolPairing(messages)
	if inlineSystem {
		var err error
		messages, err = placeAnthropicSystemMessages(messages)
		if err != nil {
			return nil, nil, err
		}
	}
	messages = mergeConsecutiveMessages(messages)

	var system json.RawMessage
	if len(systemParts) > 0 {
		system, _ = json.Marshal(strings.Join(systemParts, "\n\n"))
	}

	return system, messages, nil
}

// FORK-ANCHOR: web-search-call-legacy-id-convention（二开：web_search_call.id 还原为
// Anthropic server_tool_use.id；legacy ws_legacy_ 前缀取回原始 ID，native 沿用
// srvtoolu_+item.ID 约定，空 ID 用确定性非空回退，绝不输出裸 srvtoolu_）
func restoreWebSearchCallToolUseID(id string, index int) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Sprintf("srvtoolu_ws_index_%d", index)
	}
	if legacyID, ok := strings.CutPrefix(id, "ws_legacy_"); ok {
		legacyID = strings.TrimSpace(legacyID)
		if legacyID == "" {
			return fmt.Sprintf("srvtoolu_legacy_index_%d", index)
		}
		if strings.HasPrefix(legacyID, "srvtoolu_") {
			return legacyID
		}
		return "srvtoolu_" + legacyID
	}
	return "srvtoolu_" + id
}

// responsesFunctionArgumentsToAnthropicInput 把 Responses 历史里的
// function_call arguments 转成 Anthropic tool_use.input。
//
// 规则：先交给 chatToolArguments 处理（空串→{}，合法 JSON 字节不变，截断
// 结构保守修复，不可修复的文本包成 {"input":"<原文>"}）。chatToolArguments
// 的字节不变约定允许合法标量或数组（如 123、true、[1,2]、"text"）原样返回，
// 但 Anthropic 要求 tool_use.input 必须是 JSON 对象。因此跳过前导空白后
// 首字符不是 '{' 时，把该结果整体包成 {"input":"<结果>"}，保证原文可见且
// 请求不会因 input 形态不合法被 400 拒绝。
func responsesFunctionArgumentsToAnthropicInput(arguments string) json.RawMessage {
	fixed := chatToolArguments(arguments)
	if strings.HasPrefix(strings.TrimSpace(fixed), "{") {
		return json.RawMessage(fixed)
	}
	wrapped, err := json.Marshal(struct {
		Input string `json:"input"`
	}{Input: fixed})
	if err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(wrapped)
}

// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：disableFileSource=true 时
// 工具结果里的 file_id 引用同样不下发 source.type=file，降级为 text 占位块）
func responsesFunctionOutputToAnthropicContent(item ResponsesInputItem, disableFileSource bool) json.RawMessage {
	if len(item.outputRaw) == 0 {
		output := item.Output
		if output == "" {
			output = "(empty)"
		}
		content, _ := json.Marshal(output)
		return content
	}

	var parts []ResponsesContentPart
	if err := json.Unmarshal(item.outputRaw, &parts); err == nil {
		blocks := make([]AnthropicContentBlock, 0, len(parts))
		for _, part := range parts {
			switch part.Type {
			case "input_text", "output_text", "text":
				if part.Text != "" {
					blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: part.Text})
				}
			case "input_image":
				// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：工具结果里的 input_image 同样保留 file_id 引用；
				// 图片源吸收上游 0.2.32 responsesImageSource，http(s) 保留为 url 引用且校验更严）
				if source := responsesImageSource(part.ImageURL); source != nil {
					blocks = append(blocks, AnthropicContentBlock{Type: "image", Source: source})
				} else if source := fileIDAnthropicSource(part.FileID); source != nil {
					if disableFileSource {
						blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: "[file_id 引用，上游不支持 Files API: " + source.FileID + "]"})
					} else {
						blocks = append(blocks, AnthropicContentBlock{Type: "image", Source: source})
					}
				}
			case "input_file":
				// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：工具结果里的 input_file 保留 data URI 或 file_id 引用，不再静默丢弃）
				if source := dataURIToAnthropicFileSource(part.FileData); source != nil {
					// FORK-ANCHOR: responses-to-anthropic-input-file-datauri-title（二开：data URI 路径同样用 filename 写 document.title）
					blocks = append(blocks, AnthropicContentBlock{Type: "document", Title: strings.TrimSpace(part.Filename), Source: source})
				} else if source := fileIDAnthropicSource(part.FileID); source != nil {
					if disableFileSource {
						blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: "[file_id 引用，上游不支持 Files API: " + source.FileID + "]"})
					} else {
						blocks = append(blocks, AnthropicContentBlock{Type: "document", Title: strings.TrimSpace(part.Filename), Source: source})
					}
				}
			}
		}
		if len(blocks) > 0 {
			content, _ := json.Marshal(blocks)
			return content
		}
		if len(parts) == 0 {
			content, _ := json.Marshal("(empty)")
			return content
		}
	}

	content, _ := json.Marshal(item.Output)
	return content
}

// normalizeAnthropicToolPairing rebuilds the message sequence so it satisfies
// Anthropic's tool_use/tool_result invariants, which the naive item-by-item
// conversion violates whenever the Responses history interleaves anything
// between a function_call and its function_call_output:
//
//   - every tool_result block must have a matching tool_use in the immediately
//     preceding assistant message ("tool_result ... must have a corresponding
//     tool_use block in the previous message");
//   - every tool_use block must be answered by a tool_result in the immediately
//     following user message (Anthropic rejects unanswered tool_use ids);
//   - user/assistant turns must alternate.
//
// codex (Responses, store:false) re-sends the whole history each turn and
// frequently injects items between a call and its output — a developer/approval
// notice, or a sibling parallel call whose output never arrived. The unrepaired
// converter emits each function_call as its own assistant message and each
// output as its own user message, so any such interleaving breaks
// tool_use↔tool_result adjacency and yields an upstream 400.
//
// The repair indexes every tool_result by its tool_use id, then for each
// assistant message carrying tool_use blocks keeps only the answered ones
// (dropping unanswered/dangling calls — and the assistant message entirely if it
// has no other content) and emits the matching tool_result blocks, in call
// order, as the very next user message. Standalone tool_result blocks are
// dropped from their original position (re-emitted adjacent to their call);
// orphan tool_results with no announcing tool_use are dropped. Non-tool content
// passes through in place. This mirrors normalizeChatMessages on the
// Responses→Chat path.
func normalizeAnthropicToolPairing(messages []AnthropicMessage) []AnthropicMessage {
	// Index every tool_result block by its tool_use id (last wins on dup).
	results := make(map[string]AnthropicContentBlock)
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		for _, b := range parseContentBlocks(m.Content) {
			if b.Type == "tool_result" && b.ToolUseID != "" {
				results[b.ToolUseID] = b
			}
		}
	}

	out := make([]AnthropicMessage, 0, len(messages))
	for _, m := range messages {
		blocks := parseContentBlocks(m.Content)
		switch m.Role {
		case "assistant":
			var toolUses, others []AnthropicContentBlock
			for _, b := range blocks {
				if b.Type == "tool_use" {
					toolUses = append(toolUses, b)
				} else {
					others = append(others, b)
				}
			}
			if len(toolUses) == 0 {
				out = append(out, m)
				continue
			}
			kept := make([]AnthropicContentBlock, 0, len(toolUses))
			for _, tu := range toolUses {
				if _, ok := results[tu.ID]; ok {
					kept = append(kept, tu)
				}
			}
			if len(kept) == 0 {
				// No answered calls: keep any non-tool content, else drop.
				if len(others) > 0 {
					out = append(out, anthropicMessageFromBlocks("assistant", others))
				}
				continue
			}
			asstBlocks := make([]AnthropicContentBlock, 0, len(others)+len(kept))
			asstBlocks = append(asstBlocks, others...)
			asstBlocks = append(asstBlocks, kept...)
			out = append(out, anthropicMessageFromBlocks("assistant", asstBlocks))

			resBlocks := make([]AnthropicContentBlock, 0, len(kept))
			for _, tu := range kept {
				resBlocks = append(resBlocks, results[tu.ID])
			}
			out = append(out, anthropicMessageFromBlocks("user", resBlocks))

		case "user":
			var nonResult []AnthropicContentBlock
			hasResult := false
			for _, b := range blocks {
				if b.Type == "tool_result" {
					hasResult = true
					continue
				}
				nonResult = append(nonResult, b)
			}
			if !hasResult {
				out = append(out, m)
				continue
			}
			// The tool_result blocks are re-emitted next to their call; keep any
			// other content of this user turn in place, drop it if there is none.
			if len(nonResult) > 0 {
				out = append(out, anthropicMessageFromBlocks("user", nonResult))
			}

		default:
			out = append(out, m)
		}
	}
	return out
}

// anthropicMessageFromBlocks builds an AnthropicMessage whose content is the
// marshaled block array.
func anthropicMessageFromBlocks(role string, blocks []AnthropicContentBlock) AnthropicMessage {
	content, _ := json.Marshal(blocks)
	return AnthropicMessage{Role: role, Content: content}
}

// anthropicPlaceholderUserMessage 构造一条最小合法 user 占位消息，用于补齐
// Anthropic「messages 非空且首条为 user」不变量。
func anthropicPlaceholderUserMessage() AnthropicMessage {
	content, _ := json.Marshal("(empty)")
	return AnthropicMessage{Role: "user", Content: content}
}

// ensureAnthropicMessagesInvariants 在 messages 归一化（merge / pairing / system
// 重排）之后修复 Anthropic 的两条对话不变量：首条消息必须是 user；messages 不能为空。
//
// 首条为 assistant/function_call（历史被裁剪）时前置一条 user 占位消息——tool 配对
// 已经完成，前置的 user 不会拆散 tool_use↔tool_result 相邻配对。
//
// 两条兜底都只对原生 Anthropic 上游（NativeAnthropicTarget）生效：Gemini/Antigravity
// 兼容路径不需要 Anthropic 的首条 user 规则，也不该被塞进一条 "(empty)" 轮次——那会
// 改变 Gemini 请求的 contents 结构。默认路径保留「丢弃不可识别分片得到空 messages」
// 与「首条 assistant 原样下发」的既有行为。
// FORK-ANCHOR: responses-anthropic-messages-invariants（二开：NativeAnthropicTarget 下首条 assistant 前置 user 占位、空 messages 合成 user 占位）
func ensureAnthropicMessagesInvariants(messages []AnthropicMessage, nativeAnthropicTarget bool) []AnthropicMessage {
	if !nativeAnthropicTarget {
		return messages
	}
	if len(messages) == 0 {
		return []AnthropicMessage{anthropicPlaceholderUserMessage()}
	}
	if messages[0].Role != "user" {
		placeholder := anthropicPlaceholderUserMessage()
		prefixed := make([]AnthropicMessage, 0, len(messages)+1)
		prefixed = append(prefixed, placeholder)
		prefixed = append(prefixed, messages...)
		return prefixed
	}
	return messages
}

// extractTextFromContent extracts text from a content field that may be a
// plain string or an array of content parts.
func extractTextFromContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []ResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var texts []string
		for _, p := range parts {
			if (p.Type == "input_text" || p.Type == "output_text" || p.Type == "text") && p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		return strings.Join(texts, "\n\n")
	}
	return ""
}

// convertResponsesUserToAnthropicContent converts a Responses user message
// content field into Anthropic content blocks JSON.
// anthropicContentIsEmpty 判断转换结果是否为"空内容"。
// convertResponsesUserToAnthropicContent 在没有任何可识别分片时返回 JSON 空串，
// 而 Anthropic 拒收空内容消息。
func anthropicContentIsEmpty(content json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(content))
	switch trimmed {
	case "", "null", `""`, "[]":
		return true
	}
	// FORK-ANCHOR: responses-anthropic-user-blank-string-content（二开：字符串形态的纯空白 content
	// 与数组形态口径一致，按空内容处理）
	var s string
	if err := json.Unmarshal(content, &s); err == nil && strings.TrimSpace(s) == "" {
		return true
	}
	return false
}

// anthropicContentIsOnlyBlankText 判断内容是否只由空白 text 块组成。
func anthropicContentIsOnlyBlankText(content json.RawMessage) bool {
	blocks := parseContentBlocks(content)
	if len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		if b.Type != "text" || strings.TrimSpace(b.Text) != "" {
			return false
		}
	}
	return true
}

// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：disableFileSource=true 时
// file_id 引用不再下发 source.type=file，降级为 text 占位块）
func convertResponsesUserToAnthropicContent(raw json.RawMessage, disableFileSource bool, audioParts ...map[int]string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.Marshal("") // empty string content
	}

	// Try plain string.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return json.Marshal(s)
	}

	// Array of content parts → Anthropic content blocks.
	var parts []ResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		// 既不是 JSON 字符串也不是 parts 数组（对象、数字、布尔等）。原样透传
		// 会让 Anthropic 拒收 content；降级成字符串，形态合法且原文对模型可见。
		return json.Marshal(string(raw))
	}

	var blocks []AnthropicContentBlock
	for partIndex, p := range parts {
		switch p.Type {
		case "input_text", "text":
			// FORK-ANCHOR: responses-anthropic-user-blank-text-drop（二开：user 侧纯空白文本块与 assistant 分支一致地丢弃，Anthropic 拒收 "text content blocks must contain non-whitespace text"）
			if strings.TrimSpace(p.Text) != "" {
				blocks = append(blocks, AnthropicContentBlock{
					Type: "text",
					Text: p.Text,
				})
			}
		case "input_image":
			// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：只带 file_id 的 input_image 还原为 Anthropic file source，不再整块丢弃；
			// 图片源吸收上游 0.2.32 responsesImageSource）
			src := responsesImageSource(p.ImageURL)
			if src != nil {
				blocks = append(blocks, AnthropicContentBlock{
					Type:   "image",
					Source: src,
				})
			} else if src := fileIDAnthropicSource(p.FileID); src != nil {
				// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：上游不支持 Files API 时
				// file_id 不下发 source.type=file，降级为 text 占位块，引用原文对模型可见）
				if disableFileSource {
					blocks = append(blocks, AnthropicContentBlock{
						Type: "text",
						Text: "[file_id 引用，上游不支持 Files API: " + src.FileID + "]",
					})
				} else {
					blocks = append(blocks, AnthropicContentBlock{
						Type:   "image",
						Source: src,
					})
				}
			}
		case "input_file":
			// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：只带 file_id 的 input_file 还原为 Anthropic document file source，filename 保留为 title）
			if src := dataURIToAnthropicFileSource(p.FileData); src != nil {
				blockType := "document"
				if len(audioParts) > 0 && audioParts[0][partIndex] != "" && audioParts[0][partIndex] == p.FileData {
					blockType = "image"
				}
				// FORK-ANCHOR: responses-to-anthropic-input-file-datauri-title（二开：data URI 路径同样用 filename 写 document.title，与 file_id 路径一致）
				blocks = append(blocks, AnthropicContentBlock{
					Type:   blockType,
					Title:  strings.TrimSpace(p.Filename),
					Source: src,
				})
			} else if src := fileIDAnthropicSource(p.FileID); src != nil {
				// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：上游不支持 Files API 时
				// file_id 不下发 source.type=file，降级为 text 占位块，引用原文对模型可见）
				if disableFileSource {
					blocks = append(blocks, AnthropicContentBlock{
						Type: "text",
						Text: "[file_id 引用，上游不支持 Files API: " + src.FileID + "]",
					})
				} else {
					blocks = append(blocks, AnthropicContentBlock{
						Type:   "document",
						Title:  strings.TrimSpace(p.Filename),
						Source: src,
					})
				}
			}
		}
	}

	if len(blocks) == 0 {
		return json.Marshal("")
	}
	return json.Marshal(blocks)
}

// convertResponsesAssistantToAnthropicContent converts a Responses assistant
// message content field into Anthropic content blocks JSON.
func convertResponsesAssistantToAnthropicContent(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.Marshal([]AnthropicContentBlock{{Type: "text", Text: ""}})
	}

	// Try plain string.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return json.Marshal([]AnthropicContentBlock{{Type: "text", Text: s}})
	}

	// Array of content parts → Anthropic content blocks.
	var parts []ResponsesContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		// 既不是 JSON 字符串也不是 parts 数组（对象、数字、布尔等）时降级成
		// 字符串，避免把 Anthropic 不接受的 content 形态原样发出。
		return json.Marshal(string(raw))
	}

	var blocks []AnthropicContentBlock
	for _, p := range parts {
		switch p.Type {
		case "output_text", "text":
			if p.Text != "" {
				blocks = append(blocks, AnthropicContentBlock{
					Type: "text",
					Text: p.Text,
				})
			}
		case "refusal":
			// FORK-ANCHOR: responses-anthropic-assistant-refusal-history（二开：assistant 历史里的
			// refusal 分片不再被丢弃，按 M→R 的 visibleOpenAIRefusal 口径降级为文本块）
			if text := visibleOpenAIRefusal(p.Refusal); text != "" {
				blocks = append(blocks, AnthropicContentBlock{
					Type: "text",
					Text: text,
				})
			}
		}
	}

	if len(blocks) == 0 {
		blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: ""})
	}
	return json.Marshal(blocks)
}

// FORK-ANCHOR: anthropic-refusal-visible-prefix（二开：M→C 直桥与 R→M 请求历史把
// 结构化 refusal 降级成可见文本时加 "Refusal: " 前缀，与正常正文区分；响应侧的
// Responses→Anthropic 转换按上游 0.2.33 语义保留原文，不再加前缀）
func visibleOpenAIRefusal(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "Refusal: " + text
}

// fromResponsesCallIDToAnthropic converts an OpenAI function call ID back to
// Anthropic format. Reverses toResponsesCallID.
func fromResponsesCallIDToAnthropic(id string) string {
	// If it has our "fc_" prefix wrapping a known Anthropic prefix, strip it
	if after, ok := strings.CutPrefix(id, "fc_"); ok {
		if strings.HasPrefix(after, "toolu_") || strings.HasPrefix(after, "call_") {
			return after
		}
	}
	// Generate a synthetic Anthropic tool ID
	if !strings.HasPrefix(id, "toolu_") && !strings.HasPrefix(id, "call_") {
		// FORK-ANCHOR: responses-anthropic-empty-call-id-fallback（二开：空 ID 不再退化成裸 "toolu_"）
		if strings.TrimSpace(id) == "" {
			return ""
		}
		return "toolu_" + id
	}
	return id
}

// responsesImageSource preserves remote images as references. The gateway
// never downloads them. Document parts still use the data-only converter.
func responsesImageSource(raw string) *AnthropicImageSource {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "data:") {
		return dataURIToAnthropicImageSource(raw)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return nil
	}
	return &AnthropicImageSource{Type: "url", URL: raw}
}

// dataURIToAnthropicImageSource parses a data URI or http(s) URL into an
// AnthropicImageSource.
func dataURIToAnthropicImageSource(dataURI string) *AnthropicImageSource {
	// FORK-ANCHOR: responses-to-anthropic-image-url（二开：Anthropic 图片源支持
	// url 类型，Chat→Responses 保留下来的 http(s) 图片地址不再被丢弃）
	if strings.HasPrefix(dataURI, "https://") || strings.HasPrefix(dataURI, "http://") {
		return &AnthropicImageSource{Type: "url", URL: dataURI}
	}
	mediaType, data, ok := parseAnthropicDataURI(dataURI)
	if !ok {
		return nil
	}
	// FORK-ANCHOR: responses-to-anthropic-image-mime-whitelist（二开：Anthropic image 块只接受图片 MIME，audio/* 等输入被丢弃）
	if !isAnthropicImageMediaType(mediaType) {
		return nil
	}
	return &AnthropicImageSource{
		Type:      "base64",
		MediaType: mediaType,
		Data:      data,
	}
}

// parseAnthropicDataURI parses data:<media_type>[;params...];base64,<data>.
// media_type 统一小写、去空白；无 MIME 类型或非 base64 载荷返回 false。
func parseAnthropicDataURI(dataURI string) (string, string, bool) {
	if !strings.HasPrefix(dataURI, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(dataURI, "data:")
	commaIdx := strings.Index(rest, ",")
	if commaIdx < 0 {
		return "", "", false
	}
	meta := rest[:commaIdx]
	data := rest[commaIdx+1:]
	parts := strings.Split(meta, ";")
	mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
	if mediaType == "" {
		return "", "", false
	}
	isBase64 := false
	for _, param := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(param), "base64") {
			isBase64 = true
		}
	}
	if !isBase64 {
		return "", "", false
	}
	return mediaType, data, true
}

// isAnthropicImageMediaType 仅允许 Anthropic image 块的四个 media_type。
func isAnthropicImageMediaType(mediaType string) bool {
	switch mediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：file_id 形态由 fileIDAnthropicSource 单独处理）
// dataURIToAnthropicFileSource parses a data URI into a document source.
// file_id-only parts are handled separately by fileIDAnthropicSource.
func dataURIToAnthropicFileSource(fileData string) *AnthropicImageSource {
	if !strings.HasPrefix(fileData, "data:") {
		return nil
	}
	// FORK-ANCHOR: responses-to-anthropic-image-mime-whitelist（二开：document 源不复用图片白名单，接受 pdf/text 等；
	// 上游 0.2.33 chat input audio 需 audio/* 通过 input_file 转 image 块，不再拒绝 audio/*）
	mediaType, data, ok := parseAnthropicDataURI(fileData)
	if !ok {
		return nil
	}
	// FORK-ANCHOR: responses-anthropic-document-text-source（二开：text/* 文档按 Anthropic 规范改用 source.type=text，不再被包成 base64）
	// FORK-ANCHOR: responses-anthropic-document-text-decode（二开：source.type=text 的 data 必须是明文，
	// data URI 载荷是 base64，需先解码；解码失败退回 base64 源避免丢内容）
	if strings.HasPrefix(mediaType, "text/") {
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(data)
		}
		if err != nil {
			return &AnthropicImageSource{
				Type:      "base64",
				MediaType: mediaType,
				Data:      data,
			}
		}
		return &AnthropicImageSource{
			Type:      "text",
			MediaType: mediaType,
			Data:      string(decoded),
		}
	}
	return &AnthropicImageSource{
		Type:      "base64",
		MediaType: mediaType,
		Data:      data,
	}
}

// FORK-ANCHOR: responses-to-anthropic-file-id-source（二开：file_id 形态还原为
// Anthropic source.type=file，保留已上传文件的引用）
func fileIDAnthropicSource(fileID string) *AnthropicImageSource {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil
	}
	return &AnthropicImageSource{Type: "file", FileID: fileID}
}

// mergeConsecutiveMessages merges consecutive messages with the same role
// because Anthropic requires alternating user/assistant turns.
func mergeConsecutiveMessages(messages []AnthropicMessage) []AnthropicMessage {
	if len(messages) <= 1 {
		return messages
	}

	var merged []AnthropicMessage
	for _, msg := range messages {
		if len(merged) == 0 || merged[len(merged)-1].Role != msg.Role {
			merged = append(merged, msg)
			continue
		}

		// Same role — merge content arrays
		last := &merged[len(merged)-1]
		lastBlocks := parseContentBlocks(last.Content)
		newBlocks := parseContentBlocks(msg.Content)
		combined := append(lastBlocks, newBlocks...)
		last.Content, _ = json.Marshal(combined)
	}
	return merged
}

// parseContentBlocks attempts to parse content as []AnthropicContentBlock.
// If it's a string, wraps it in a text block.
func parseContentBlocks(raw json.RawMessage) []AnthropicContentBlock {
	var blocks []AnthropicContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []AnthropicContentBlock{{Type: "text", Text: s}}
	}
	return nil
}

// convertResponsesToAnthropicTools maps Responses API tools to Anthropic format.
// Reverse of convertAnthropicToolsToResponses.
func convertResponsesToAnthropicTools(tools []ResponsesTool) []AnthropicTool {
	var out []AnthropicTool
	for _, t := range tools {
		switch {
		case strings.HasPrefix(t.Type, "web_search"), t.Type == "google_search":
			out = append(out, AnthropicTool{
				Type: "web_search_20250305",
				Name: "web_search",
			})
		case t.Type == "function":
			out = append(out, AnthropicTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: normalizeAnthropicInputSchema(t.Parameters),
			})
		case t.Type == "custom":
			out = append(out, AnthropicTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: normalizeAnthropicInputSchema(t.Parameters),
			})
		default:
			// Pass through unknown tool types
			out = append(out, AnthropicTool{
				Type:        t.Type,
				Name:        t.Name,
				Description: t.Description,
				InputSchema: normalizeAnthropicInputSchema(t.Parameters),
			})
		}
	}
	return out
}

// normalizeAnthropicInputSchema ensures input_schema is a valid object schema.
// Codex 会把部分内置工具（例如 codex_app 的 automation_update）的 parameters
// 根节点声明成对象分支的 oneOf/anyOf，Anthropic 只接受 object 根节点，这里把
// 顶层联合摊平成单个 object schema。
func normalizeAnthropicInputSchema(schema json.RawMessage) json.RawMessage {
	const emptyObjectSchema = `{"type":"object","properties":{}}`

	trimmed := strings.TrimSpace(string(schema))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(emptyObjectSchema)
	}

	var m map[string]json.RawMessage
	if err := json.Unmarshal(schema, &m); err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}

	flattenAnthropicRootUnions(m)

	typeRaw, ok := m["type"]
	if !ok || strings.TrimSpace(string(typeRaw)) == "" || string(typeRaw) == "null" {
		m["type"] = json.RawMessage(`"object"`)
	} else {
		var typ string
		if err := json.Unmarshal(typeRaw, &typ); err != nil || typ != "object" {
			return json.RawMessage(emptyObjectSchema)
		}
	}

	if _, ok := m["properties"]; !ok {
		m["properties"] = json.RawMessage(`{}`)
	}

	out, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(emptyObjectSchema)
	}
	return out
}

// convertResponsesToAnthropicToolChoice maps Responses tool_choice to Anthropic format.
// Reverse of convertAnthropicToolChoiceToResponses.
//
//	"auto"                                     → {"type":"auto"}
//	"required"                                 → {"type":"any"}
//	"none"                                     → {"type":"none"}
//	{"type":"function","name":"X"}                 → {"type":"tool","name":"X"}
//	{"type":"function","function":{"name":"X"}}     → {"type":"tool","name":"X"} // legacy
func convertResponsesToAnthropicToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	// Try as string first
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto":
			return json.Marshal(map[string]string{"type": "auto"})
		case "required":
			return json.Marshal(map[string]string{"type": "any"})
		case "none":
			return json.Marshal(map[string]string{"type": "none"})
		default:
			// Anthropic 只接受对象形态，未知字符串原样发出会被 400 拒绝。
			return json.Marshal(map[string]string{"type": "auto"})
		}
	}

	// Try as object with type=function
	var tc struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &tc); err == nil && tc.Type == "function" {
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			name = strings.TrimSpace(tc.Function.Name)
		}
		if name != "" {
			return json.Marshal(map[string]string{
				"type": "tool",
				"name": name,
			})
		}
	}

	// 已经是 Anthropic 合法的 tool_choice 对象形态时保留。
	var existing struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &existing); err == nil {
		switch existing.Type {
		case "auto", "none", "any":
			return raw, nil
		case "tool":
			if strings.TrimSpace(existing.Name) != "" {
				return raw, nil
			}
		}
	}

	// 其余形态（未知 type、function 缺 name、null 等）都会被 Anthropic 拒绝，
	// 降级为 auto。
	return json.Marshal(map[string]string{"type": "auto"})
}

// FORK-ANCHOR: responses-to-anthropic-parallel-tool-calls（二开：将 parallel_tool_calls=false 合并为 disable_parallel_tool_use=true）
func applyAnthropicDisableParallelToolUse(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.Marshal(map[string]any{"type": "auto", "disable_parallel_tool_use": true})
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw, nil
	}
	var choiceType string
	_ = json.Unmarshal(obj["type"], &choiceType)
	if choiceType == "none" {
		return raw, nil
	}
	if existing, ok := obj["disable_parallel_tool_use"]; ok {
		var flag bool
		if err := json.Unmarshal(existing, &flag); err == nil && flag {
			return raw, nil
		}
	}
	obj["disable_parallel_tool_use"] = json.RawMessage(`true`)
	return json.Marshal(obj)
}
