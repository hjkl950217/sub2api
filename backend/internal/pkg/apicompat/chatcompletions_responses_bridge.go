package apicompat

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	toolOutputMediaMarker      = "[Tool output media moved to the following user message]"
	toolOutputMediaAttribution = "[Tool output media for call %s]"
)

type toolOutputMediaByCallID map[string][]ChatContentPart

// ResponsesToChatOptions carries optional hooks for
// ResponsesToChatCompletionsRequestWithOptions. All fields are optional; a nil
// *ResponsesToChatOptions behaves exactly like ResponsesToChatCompletionsRequest.
type ResponsesToChatOptions struct {
	// ReasoningContentByID looks up the cached reasoning text for a reasoning
	// item id. Codex histories may carry reasoning items with no plaintext
	// summary (empty summary + opaque encrypted_content, e.g. after remote
	// compaction); DeepSeek's thinking mode rejects such histories with 400
	// "The `reasoning_content` in the thinking mode must be passed back to the
	// API". The gateway caches the reasoning text it streamed under the item
	// id, so the lookup restores the reasoning_content the client can no
	// longer provide. Return "" on a miss. A nil lookup keeps the original
	// behavior.
	ReasoningContentByID func(itemID string) string
}

// ResponsesToChatCompletionsRequest converts a Responses API request into a
// Chat Completions request for upstreams that only implement
// /v1/chat/completions.
func ResponsesToChatCompletionsRequest(req *ResponsesRequest) (*ChatCompletionsRequest, error) {
	return ResponsesToChatCompletionsRequestWithOptions(req, nil)
}

// ResponsesToChatCompletionsRequestWithOptions is ResponsesToChatCompletionsRequest
// with optional hooks (see ResponsesToChatOptions).
func ResponsesToChatCompletionsRequestWithOptions(req *ResponsesRequest, opts *ResponsesToChatOptions) (*ChatCompletionsRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("responses request is nil")
	}

	messages, err := responsesInputToChatMessagesWithOptions(req.Instructions, req.Input, opts)
	if err != nil {
		return nil, err
	}

	out := &ChatCompletionsRequest{
		Model:               req.Model,
		Messages:            messages,
		MaxCompletionTokens: req.MaxOutputTokens,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		Stream:              req.Stream,
		ServiceTier:         req.ServiceTier,
		ParallelToolCalls:   req.ParallelToolCalls,
		Stop:                req.Stop,
		// FORK-ANCHOR: rc11-prompt-cache-options-copy（二开：复制 prompt_cache_options，与 C→R 对偶一致）
		PromptCacheOptions: req.PromptCacheOptions,
		// FORK-ANCHOR: rc11-prompt-cache-key-dropped
		// prompt_cache_key 显式丢弃：Chat Completions 协议没有对应字段，无处安放。
	}
	if req.Reasoning != nil {
		out.ReasoningEffort = req.Reasoning.Effort
	}
	effectiveTools, err := EffectiveResponsesTools(req)
	if err != nil {
		return nil, err
	}
	if len(effectiveTools) > 0 {
		tools, err := responsesToolsToChatTools(effectiveTools)
		if err != nil {
			return nil, err
		}
		out.Tools = tools
	}
	// tools 全部被丢弃（如仅含 web_search/image_generation 等服务端工具）时不再转发
	// tool_choice：上游会拒绝 "'tool_choice' is only allowed when 'tools' are specified"。
	// 指向被丢弃工具的选择项同理（见 responsesToolChoiceToChatToolChoice）。
	if len(out.Tools) > 0 && len(req.ToolChoice) > 0 {
		declared := make(map[string]bool, len(out.Tools))
		for _, tool := range out.Tools {
			if tool.Function != nil {
				declared[tool.Function.Name] = true
			}
			if strings.EqualFold(strings.TrimSpace(tool.Type), "x_search") {
				declared["x_search"] = true
			}
		}
		if tc := responsesToolChoiceToChatToolChoice(req.ToolChoice, declared); len(tc) > 0 {
			out.ToolChoice = tc
		}
	}
	if req.Text != nil {
		out.ResponseFormat = responsesTextFormatToChatResponseFormat(req.Text.Format)
	}

	return out, nil
}

// EffectiveResponsesTools returns every client-executable tool declared by a
// Responses request. Newer Codex clients place their runtime tools in an
// input item shaped as {"type":"additional_tools","tools":[...]} instead of
// the top-level tools field. Chat-only upstreams must receive both forms.
func EffectiveResponsesTools(req *ResponsesRequest) ([]ResponsesTool, error) {
	if req == nil {
		return nil, nil
	}

	tools := append([]ResponsesTool(nil), req.Tools...)
	inputRaw := bytesTrimSpace(req.Input)
	if len(inputRaw) == 0 || string(inputRaw) == "null" || inputRaw[0] != '[' {
		return tools, nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(inputRaw, &items); err != nil {
		return nil, fmt.Errorf("parse responses input for additional tools: %w", err)
	}
	for _, raw := range items {
		raw = bytesTrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var discriminator struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &discriminator); err != nil {
			return nil, fmt.Errorf("parse responses additional tools item: %w", err)
		}
		if discriminator.Type != "additional_tools" {
			continue
		}
		var item struct {
			Tools []ResponsesTool `json:"tools"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("parse responses additional tools item: %w", err)
		}
		tools = append(tools, item.Tools...)
	}

	// A completed client tool search can introduce tools for the remainder of
	// the turn. Promote them before lowering to ChatCompletions, using the same
	// dedupe, conflict, namespace, and custom-tool rules as the native adapter.
	toolsRaw, err := json.Marshal(tools)
	if err != nil {
		return nil, fmt.Errorf("encode responses tools for discovery promotion: %w", err)
	}
	var rawTools, rawInput []any
	if err := json.Unmarshal(toolsRaw, &rawTools); err != nil {
		return nil, fmt.Errorf("decode responses tools for discovery promotion: %w", err)
	}
	if err := json.Unmarshal(inputRaw, &rawInput); err != nil {
		return nil, fmt.Errorf("parse responses input for discovery promotion: %w", err)
	}
	promoted, err := promotedResponsesToolSearchDiscoveries(rawTools, rawInput)
	if err != nil {
		return nil, err
	}
	if len(promoted) > 0 {
		promotedRaw, err := json.Marshal(promoted)
		if err != nil {
			return nil, fmt.Errorf("encode promoted responses tools: %w", err)
		}
		var discovered []ResponsesTool
		if err := json.Unmarshal(promotedRaw, &discovered); err != nil {
			return nil, fmt.Errorf("decode promoted responses tools: %w", err)
		}
		tools = append(tools, discovered...)
	}
	return tools, nil
}

// CustomToolNames 收集 Responses 请求中 custom/freeform 工具的名字。chat 桥回程时
// 需要据此把模型对这些工具的调用还原为 custom_tool_call 项（codex 只按该类型路由）。
func CustomToolNames(tools []ResponsesTool) map[string]bool {
	var out map[string]bool
	for _, tool := range tools {
		if tool.Type == "custom" && tool.Name != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[tool.Name] = true
		}
	}
	return out
}

// FunctionToolNames collects explicitly declared top-level function tools.
func FunctionToolNames(tools []ResponsesTool) map[string]bool {
	var out map[string]bool
	for _, tool := range tools {
		if tool.Type == "function" && tool.Name != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[tool.Name] = true
		}
	}
	return out
}

// NamespacedToolName 记录 namespace 子工具的原始归属（命名空间 + 裸子工具名）。
type NamespacedToolName struct {
	Namespace string
	Name      string
	// Custom preserves a namespace child's Responses tool type across the Chat bridge.
	Custom bool
}

// NamespaceToolNames 收集 Responses 请求中 namespace 子工具的摊平名 →（namespace,
// 子工具名）映射。chat 桥回程时需据此把模型对摊平工具的调用还原为带 namespace 字段
// 的 function_call 或 custom_tool_call 项：codex 按 namespace+name 路由，平铺名会被判为 unsupported
// call；摊平名超长时带截断哈希（见 flattenNamespaceToolName），无法按字符串切分还原。
// 摊平名撞名的请求已在转换阶段被显式拒绝（见 namespaceChildrenToChatTools），
// 此处映射不存在歧义。
func NamespaceToolNames(tools []ResponsesTool) map[string]NamespacedToolName {
	var out map[string]NamespacedToolName
	for _, tool := range tools {
		if tool.Type != "namespace" || tool.Name == "" {
			continue
		}
		children := tool.Tools
		if len(children) == 0 {
			children = tool.Children
		}
		for _, child := range children {
			if (child.Type != "function" && child.Type != "custom") || child.Name == "" {
				continue
			}
			if out == nil {
				out = make(map[string]NamespacedToolName)
			}
			out[flattenNamespaceToolName(tool.Name, child.Name)] = NamespacedToolName{
				Namespace: tool.Name,
				Name:      child.Name,
				Custom:    child.Type == "custom",
			}
		}
	}
	return out
}

// customToolCallName restores both the exact downgraded custom-tool name and
// namespace-prefixed aliases that chat models sometimes infer from neighboring
// flattened namespace tools (for example functions__exec beside
// functions__wait). A real declared namespace child always owns its flattened
// name, and ambiguous aliases are left as ordinary function calls.
func customToolCallName(name string, customTools, functionTools map[string]bool, namespaceTools map[string]NamespacedToolName) (string, bool) {
	if functionTools[name] {
		return "", false
	}
	if customTools[name] {
		return name, true
	}
	if namespaced, ok := namespaceTools[name]; ok {
		return namespaced.Name, namespaced.Custom
	}
	match := ""
	for customName := range customTools {
		for _, namespaceTool := range namespaceTools {
			if flattenNamespaceToolName(namespaceTool.Namespace, customName) != name {
				continue
			}
			if match != "" && match != customName {
				return "", false
			}
			match = customName
		}
	}
	return match, match != ""
}

func customNameForStreamTool(state *ChatCompletionsToResponsesStreamState, name string) string {
	if customName, ok := customToolCallName(name, state.CustomTools, state.FunctionTools, state.NamespaceTools); ok {
		return customName
	}
	return name
}

// HasToolSearchTool 判断 Responses 请求是否声明了 tool_search 服务端工具。chat 桥
// 回程时需据此把模型对代理工具的调用还原为 tool_search_call 项：codex 只在该项类型
// 且 execution=client 时执行 tool search，同名 function_call 会因 payload 不匹配
// 触发 fatal 中止整个 turn。
func HasToolSearchTool(tools []ResponsesTool) bool {
	for _, tool := range tools {
		if tool.Type == "tool_search" {
			return true
		}
	}
	return false
}

// responsesInputToChatMessages converts a Responses request's instructions +
// input[] into Chat Completions messages. It is a three-stage pipeline:
//
//	parse   — instructions become a system message; input[] is split into items
//	build   — buildChatMessagesFromItems walks items, attaching reasoning to the
//	          assistant message that produced a tool call, merging parallel tool
//	          calls into one assistant message, and skipping item types that have
//	          no Chat equivalent
//	normalize — normalizeChatMessages enforces the invariants DeepSeek requires
//
// The build + normalize split keeps every protocol rule in one place rather than
// scattered across per-item cases, and makes unknown future codex item types
// fail safe instead of leaking into the upstream request.
func responsesInputToChatMessages(instructions string, inputRaw json.RawMessage) ([]ChatMessage, error) {
	return responsesInputToChatMessagesWithOptions(instructions, inputRaw, nil)
}

// responsesInputToChatMessagesWithOptions is responsesInputToChatMessages with
// optional hooks (see ResponsesToChatOptions).
func responsesInputToChatMessagesWithOptions(instructions string, inputRaw json.RawMessage, opts *ResponsesToChatOptions) ([]ChatMessage, error) {
	var messages []ChatMessage
	if strings.TrimSpace(instructions) != "" {
		content, _ := json.Marshal(instructions)
		messages = append(messages, ChatMessage{Role: "system", Content: content})
	}

	inputRaw = bytesTrimSpace(inputRaw)
	if len(inputRaw) == 0 || string(inputRaw) == "null" {
		return messages, nil
	}

	// Bare string input is a single user turn.
	var inputText string
	if err := json.Unmarshal(inputRaw, &inputText); err == nil {
		content, _ := json.Marshal(inputText)
		messages = append(messages, ChatMessage{Role: "user", Content: content})
		return messages, nil
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(inputRaw, &rawItems); err != nil {
		return nil, fmt.Errorf("parse responses input: %w", err)
	}

	built, mediaByCallID, err := buildChatMessagesFromItems(messages, rawItems, opts)
	if err != nil {
		return nil, err
	}
	normalized := normalizeChatMessagesWithToolOutputMedia(built, mediaByCallID)
	return normalizeResponsesDerivedChatMessageRoles(normalized), nil
}

// normalizeResponsesDerivedChatMessageRoles rewrites the Chat Completions
// message list produced by the Responses bridge so that strict upstreams which
// only accept system content at the very start of the conversation accept it.
//
// The bridge turns the Responses `instructions` field and every role:"developer"
// item into a system message. Codex always sends both instructions and a leading
// developer item, and it also injects developer notices into the middle of the
// message history (for example when the user switches models). Forwarded as-is
// that produces two leading system messages and mid-conversation system
// messages, which Qwen-family upstreams reject with
// "System message must be at the beginning." (HTTP 400).
//
// Leading system/developer messages are therefore merged into a single leading
// system message, while later ones keep their position but are downgraded to
// user messages so the same text still reaches the model.
func normalizeResponsesDerivedChatMessageRoles(messages []ChatMessage) []ChatMessage {
	isInstructionRole := func(role string) bool {
		return role == "system" || role == "developer"
	}

	leading := 0
	for leading < len(messages) && isInstructionRole(messages[leading].Role) {
		leading++
	}

	out := make([]ChatMessage, 0, len(messages))
	switch leading {
	case 0:
		// No leading instructions, nothing to merge.
	case 1:
		// A single leading prompt is already valid; keep its content byte for
		// byte instead of round-tripping it through the text merge below.
		out = append(out, messages[0])
	default:
		merged := make([]string, 0, leading)
		for _, m := range messages[:leading] {
			if text := strings.TrimSpace(chatMessageContentText(m.Content)); text != "" {
				merged = append(merged, text)
			}
		}
		if len(merged) > 0 {
			content, _ := json.Marshal(strings.Join(merged, "\n\n"))
			out = append(out, ChatMessage{Role: "system", Content: content})
		}
	}

	for _, m := range messages[leading:] {
		if isInstructionRole(m.Role) {
			m.Role = "user"
		}
		out = append(out, m)
	}
	return out
}

// buildChatMessagesFromItems walks the Responses input items and appends the
// corresponding Chat messages.
func buildChatMessagesFromItems(messages []ChatMessage, rawItems []json.RawMessage, opts *ResponsesToChatOptions) ([]ChatMessage, toolOutputMediaByCallID, error) {
	// pendingReasoning holds the reasoning text from a reasoning item until the
	// assistant message it belongs to is emitted. DeepSeek's thinking mode
	// requires the reasoning_content that produced a tool call to be passed back
	// on that assistant message; dropping it yields a 400. It only survives
	// across an assistant message (so a following tool call in the same turn
	// still receives it); any other role ends the thinking span.
	var pendingReasoning string
	// lastTurnReasoning is the most recent reasoning text of the current turn,
	// surviving tool outputs. DeepSeek emits reasoning only once per turn, so
	// chained tool calls (reasoning → call A → output A → call B) leave call B's
	// assistant message without reasoning_content and DeepSeek 400s the history;
	// replaying the turn's reasoning on B's message satisfies the contract. Only
	// a user-side item ends the turn and clears it.
	var lastTurnReasoning string
	mediaByCallID := make(toolOutputMediaByCallID)
	invalidFunctionCallIDs := make(map[string]struct{})
	invalidEmptyFunctionCallOutputs := 0

	reasoningForAssistant := func() string {
		if pendingReasoning != "" {
			return pendingReasoning
		}
		return lastTurnReasoning
	}

	for _, raw := range rawItems {
		raw = bytesTrimSpace(raw)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}

		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			var text string
			if textErr := json.Unmarshal(raw, &text); textErr == nil {
				content, _ := json.Marshal(text)
				messages = append(messages, ChatMessage{Role: "user", Content: content})
				pendingReasoning = ""
				lastTurnReasoning = ""
				continue
			}
			return nil, nil, fmt.Errorf("parse responses input item: %w", err)
		}

		role := chatCompletionsBridgeRole(rawString(item["role"]))
		itemType := rawString(item["type"])
		switch itemType {
		case "reasoning":
			if txt := extractResponsesReasoningText(item); txt != "" {
				pendingReasoning = txt
			} else if opts != nil && opts.ReasoningContentByID != nil {
				// No plaintext summary (encrypted-only reasoning, e.g. after codex
				// remote compaction): fall back to the gateway-side cache keyed
				// by the reasoning item id, which always round-trips in history.
				if id := rawString(item["id"]); id != "" {
					if cached := opts.ReasoningContentByID(id); cached != "" {
						pendingReasoning = cached
					}
				}
			}
			if pendingReasoning != "" {
				lastTurnReasoning = pendingReasoning
			}
			continue
		case "function_call":
			arguments := rawString(item["arguments"])
			if strings.TrimSpace(arguments) == "" {
				arguments = "{}"
			}
			callID := rawString(item["call_id"])
			if !json.Valid([]byte(arguments)) {
				// A previous streamed turn can leave a truncated function_call in
				// Codex history (for example after an upstream SSE parse failure or
				// an output-limit interruption). Do not forward that item to a
				// Chat Completions provider, which rejects the entire request. Its
				// matching output is skipped below as well, allowing the next user
				// turn to self-heal instead of repeatedly replaying the poison.
				if callID != "" {
					invalidFunctionCallIDs[callID] = struct{}{}
				} else {
					invalidEmptyFunctionCallOutputs++
				}
				pendingReasoning = ""
				continue
			}
			// FORK-ANCHOR: rc-low-empty-call-id-function-skip（二开：参数合法但 call_id 为空的
			// function_call 无法与任何 output 配对（output 同样缺 call_id，会被
			// rc-skip-empty-call-id-function-output 跳过），在源头跳过，不再产出永远等不到
			// 响应的空 id tool_call；与上方非法参数分支的处理保持一致）
			if callID == "" {
				pendingReasoning = ""
				continue
			}
			name := rawString(item["name"])
			// namespace 子工具的历史调用带 namespace 字段，需与请求方向的摊平
			// 命名（namespaceChildrenToChatTools）保持一致。
			if ns := rawString(item["namespace"]); ns != "" {
				name = flattenNamespaceToolName(ns, name)
			}
			toolCall := ChatToolCall{
				ID:   callID,
				Type: "function",
				Function: ChatFunctionCall{
					Name:      name,
					Arguments: arguments,
				},
			}
			messages = appendAssistantToolCall(messages, toolCall, reasoningForAssistant())
			pendingReasoning = ""
			continue
		case "tool_search_call":
			// tool_search 调用的 arguments 是 JSON 对象（如 {"query": ...}），
			// 原文即为降级 function 调用的 arguments 字符串。
			arguments := strings.TrimSpace(string(bytesTrimSpace(item["arguments"])))
			if s := rawString(item["arguments"]); s != "" {
				arguments = s
			}
			if arguments == "" || arguments == "null" {
				arguments = "{}"
			}
			toolCall := ChatToolCall{
				ID:   rawString(item["call_id"]),
				Type: "function",
				Function: ChatFunctionCall{
					Name:      toolSearchProxyName,
					Arguments: arguments,
				},
			}
			messages = appendAssistantToolCall(messages, toolCall, reasoningForAssistant())
			pendingReasoning = ""
			continue
		case "custom_tool_call":
			// custom/freeform 工具的历史调用：input 自由文本包进降级 function 工具
			// 的 {"input": ...} 参数，与请求方向的工具降级（customToolInputSchema）
			// 保持一致，模型才能把历史与当前工具定义对上。
			arguments, _ := json.Marshal(map[string]string{"input": rawString(item["input"])})
			toolCall := ChatToolCall{
				ID:   rawString(item["call_id"]),
				Type: "function",
				Function: ChatFunctionCall{
					Name:      rawString(item["name"]),
					Arguments: string(arguments),
				},
			}
			messages = appendAssistantToolCall(messages, toolCall, reasoningForAssistant())
			pendingReasoning = ""
			continue
		case "function_call_output", "custom_tool_call_output", "tool_search_output":
			outputRaw := bytesTrimSpace(item["output"])
			if itemType == "tool_search_output" && (len(outputRaw) == 0 || string(outputRaw) == "null") {
				// Newer clients return discoveries in tools[] without a separate
				// output field. Keep that useful result in Chat tool history.
				outputRaw = bytesTrimSpace(item["tools"])
			}
			callID := rawString(item["call_id"])
			if callID == "" && invalidEmptyFunctionCallOutputs > 0 {
				invalidEmptyFunctionCallOutputs--
				pendingReasoning = ""
				continue
			}
			// FORK-ANCHOR: rc-skip-empty-call-id-function-output（二开：缺 call_id 的 function_call_output
			// 直接跳过，避免产出无 tool_call_id 的裸 tool 消息被 Chat 上游 400 拒绝）
			if callID == "" {
				pendingReasoning = ""
				continue
			}
			if _, skipped := invalidFunctionCallIDs[callID]; skipped {
				pendingReasoning = ""
				continue
			}
			delete(mediaByCallID, callID)

			outputText, media, rewritten := extractToolOutputMedia(outputRaw)
			if rewritten {
				if callID != "" {
					mediaByCallID[callID] = media
				}
			} else {
				outputText = rawString(outputRaw)
				if outputText == "" && len(outputRaw) > 0 && string(outputRaw) != "null" && string(outputRaw) != `""` {
					// 对象/数组形式的输出（如 tool_search 的结果列表）整体字符串化。
					outputText = string(outputRaw)
				}
			}
			content, _ := json.Marshal(outputText)
			messages = append(messages, ChatMessage{
				Role:       "tool",
				ToolCallID: callID,
				Content:    content,
			})
			pendingReasoning = ""
			continue
		case "agent_message":
			// Codex multi_agent_v2 用 agent_message 在父线程与子智能体之间传递任务和回复：
			// input_text 是信封（消息类型、任务名、发送者），正文放在 encrypted_content 片段里
			// （自定义 provider 下为明文）。chat 上游没有对应条目，按原顺序拼成一条 user 消息，
			// 否则子智能体收不到任务却仍返回 200。
			text := AgentMessageText(item["content"])
			if text == "" {
				pendingReasoning = ""
				continue
			}
			content, _ := json.Marshal(text)
			messages = append(messages, ChatMessage{Role: "user", Content: content})
			pendingReasoning = ""
			lastTurnReasoning = ""
			continue
		case "input_text", "text":
			content, _ := json.Marshal(rawString(item["text"]))
			messages = append(messages, ChatMessage{Role: "user", Content: content})
			pendingReasoning = ""
			lastTurnReasoning = ""
			continue
		case "input_image", "input_file":
			// FORK-ANCHOR: responses-chat-top-level-input-file（二开：顶层 input_file 与 input_image 共用分片转换，不再静默跳过）
			content, err := chatContentFromSingleResponsesPart(itemType, item)
			if err != nil {
				return nil, nil, err
			}
			// FORK-ANCHOR: responses-chat-top-level-input-file（二开：顶层空 input_file/input_image 转换返回空串时跳过，不产出 content:"" 的 user 消息）
			if string(bytesTrimSpace(content)) == `""` {
				pendingReasoning = ""
				lastTurnReasoning = ""
				continue
			}
			messages = append(messages, ChatMessage{Role: "user", Content: content})
			pendingReasoning = ""
			lastTurnReasoning = ""
			continue
		}

		// Only genuine message items become chat messages. Codex emits other
		// Responses item types with no Chat equivalent (web_search_call,
		// local_shell_call, file_search_call, ...). Converting them via the
		// generic path would insert a spurious message between an assistant
		// tool_calls message and its tool reply, which DeepSeek rejects
		// ("insufficient tool messages following tool_calls message"). Skip them.
		if itemType != "" && itemType != "message" {
			pendingReasoning = ""
			continue
		}

		content := item["content"]
		if len(bytesTrimSpace(content)) == 0 {
			if text := rawString(item["text"]); text != "" {
				content, _ = json.Marshal(text)
			}
		}
		chatContent, err := responsesContentToChatContent(content, role)
		if err != nil {
			return nil, nil, err
		}
		msg := ChatMessage{Role: role, Content: chatContent}
		// FORK-ANCHOR: responses-chat-request-refusal-history（二开：Responses 历史里的 refusal 内容块 /
		// 顶层 refusal 字段映射到 ChatMessage.Refusal，不再退化成空 assistant 消息被丢弃）
		if refusalText := responsesMessageRefusalText(item); refusalText != "" {
			msg.Refusal = refusalText
		}
		// DeepSeek thinking mode requires the reasoning_content from a prior
		// reasoning-only / plain-text assistant turn to be passed back on its
		// assistant message; dropping it yields 400 "The `reasoning_content` in
		// the thinking mode must be passed back to the API" on the next turn.
		// A following function_call in the same turn still receives it because
		// appendAssistantToolCall merges into this message and only fills
		// ReasoningContent when it is still empty.
		if role == "assistant" {
			msg.ReasoningContent = reasoningForAssistant()
			pendingReasoning = ""
		} else {
			pendingReasoning = ""
			lastTurnReasoning = ""
		}
		if role == "assistant" {
			messages = appendAssistantMessage(messages, msg)
		} else {
			messages = append(messages, msg)
		}
	}

	return messages, mediaByCallID, nil
}

// appendAssistantMessage merges consecutive assistant items into one message.
// Codex can put a commentary message after a function_call but before that
// call's output. Keeping it separate makes normalizeChatMessagesWithToolOutputMedia
// move the tool reply ahead of the text and leave an assistant message last,
// which Gemini AI Studio rejects with "Requests ending with a model turn are
// not supported."
func appendAssistantMessage(messages []ChatMessage, msg ChatMessage) []ChatMessage {
	if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
		return append(messages, msg)
	}

	prev := &messages[len(messages)-1]
	if !isBlankChatContent(msg.Content) {
		if isBlankChatContent(prev.Content) {
			prev.Content = msg.Content
		} else {
			joined, _ := json.Marshal(chatMessageContentText(prev.Content) + "\n\n" + chatMessageContentText(msg.Content))
			prev.Content = joined
		}
	}
	if len(msg.ToolCalls) > 0 {
		prev.ToolCalls = append(prev.ToolCalls, msg.ToolCalls...)
	}
	if msg.ReasoningContent != "" {
		if prev.ReasoningContent == "" {
			prev.ReasoningContent = msg.ReasoningContent
		} else if prev.ReasoningContent != msg.ReasoningContent {
			prev.ReasoningContent += "\n\n" + msg.ReasoningContent
		}
	}
	// FORK-ANCHOR: responses-chat-request-refusal-history（二开：相邻 assistant 合并时保留 refusal 文本）
	if msg.Refusal != "" {
		if prev.Refusal == "" {
			prev.Refusal = msg.Refusal
		} else {
			prev.Refusal += "\n\n" + msg.Refusal
		}
	}
	return messages
}

// FORK-ANCHOR: responses-chat-request-refusal-history（二开：从 Responses 消息内容块或顶层
// refusal 字段提取拒答文本）
func responsesMessageRefusalText(item map[string]json.RawMessage) string {
	var parts []string
	if top := strings.TrimSpace(rawString(item["refusal"])); top != "" {
		parts = append(parts, top)
	}
	content := bytesTrimSpace(item["content"])
	var rawParts []json.RawMessage
	if len(content) > 0 && json.Unmarshal(content, &rawParts) == nil {
		for _, rawPart := range rawParts {
			var part map[string]json.RawMessage
			if err := json.Unmarshal(rawPart, &part); err != nil {
				continue
			}
			if rawString(part["type"]) != "refusal" {
				continue
			}
			text := rawString(part["refusal"])
			if text == "" {
				text = rawString(part["text"])
			}
			if strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
	} else if len(content) > 0 {
		// FORK-ANCHOR: responses-chat-request-refusal-history（二开：单对象形态的 refusal content 同样识别）
		var part map[string]json.RawMessage
		if err := json.Unmarshal(content, &part); err == nil && rawString(part["type"]) == "refusal" {
			text := rawString(part["refusal"])
			if text == "" {
				text = rawString(part["text"])
			}
			if strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// AgentMessageText concatenates agent_message text and plaintext encrypted_content
// parts in their original order without attempting to decrypt their contents.
func AgentMessageText(raw json.RawMessage) string {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, part := range parts {
		switch rawString(part["type"]) {
		case "input_text", "text":
			_, _ = b.WriteString(rawString(part["text"]))
		case "encrypted_content":
			_, _ = b.WriteString(rawString(part["encrypted_content"]))
		}
	}
	return b.String()
}

// extractToolOutputMedia rewrites only recognized image nodes. Media-free
// outputs return rewritten=false so the caller can preserve their original
// bytes and prompt-cache prefix.
func extractToolOutputMedia(outputRaw json.RawMessage) (string, []ChatContentPart, bool) {
	outputRaw = bytesTrimSpace(outputRaw)
	if len(outputRaw) == 0 || string(outputRaw) == "null" {
		return "", nil, false
	}

	var outputString string
	if err := json.Unmarshal(outputRaw, &outputString); err == nil {
		if isToolOutputImageDataURL(outputString) {
			return toolOutputMediaMarker, []ChatContentPart{toolOutputImagePart(outputString)}, true
		}

		nested, ok := decodeToolOutputJSON([]byte(outputString))
		if !ok {
			return "", nil, false
		}
		rewritten, media, changed := rewriteToolOutputMediaValue(nested)
		if !changed {
			return "", nil, false
		}
		encoded, err := json.Marshal(rewritten)
		if err != nil {
			return "", nil, false
		}
		return string(encoded), media, true
	}

	value, ok := decodeToolOutputJSON(outputRaw)
	if !ok {
		return "", nil, false
	}
	rewritten, media, changed := rewriteToolOutputMediaValue(value)
	if !changed {
		return "", nil, false
	}
	encoded, err := json.Marshal(rewritten)
	if err != nil {
		return "", nil, false
	}
	return string(encoded), media, true
}

func decodeToolOutputJSON(raw []byte) (any, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func rewriteToolOutputMediaValue(value any) (any, []ChatContentPart, bool) {
	switch typed := value.(type) {
	case []any:
		var media []ChatContentPart
		changed := false
		for i, item := range typed {
			rewritten, itemMedia, itemChanged := rewriteToolOutputMediaValue(item)
			if !itemChanged {
				continue
			}
			typed[i] = rewritten
			media = append(media, itemMedia...)
			changed = true
		}
		return typed, media, changed
	case map[string]any:
		if imageURL, ok := recognizedToolOutputImageURL(typed); ok {
			return map[string]any{
				"type": "input_text",
				"text": toolOutputMediaMarker,
			}, []ChatContentPart{toolOutputImagePart(imageURL)}, true
		}

		content, ok := typed["content"]
		if !ok {
			return typed, nil, false
		}
		rewritten, media, changed := rewriteToolOutputMediaValue(content)
		if !changed {
			return typed, nil, false
		}
		typed["content"] = rewritten
		return typed, media, true
	default:
		return value, nil, false
	}
}

func recognizedToolOutputImageURL(value map[string]any) (string, bool) {
	partType, _ := value["type"].(string)
	if partType != "input_image" && partType != "image_url" {
		return "", false
	}

	switch imageURL := value["image_url"].(type) {
	case string:
		return imageURL, strings.TrimSpace(imageURL) != ""
	case map[string]any:
		url, _ := imageURL["url"].(string)
		return url, strings.TrimSpace(url) != ""
	default:
		return "", false
	}
}

func isToolOutputImageDataURL(value string) bool {
	const prefix = "data:image/"
	const separator = ";base64,"
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	separatorIndex := strings.Index(value[len(prefix):], separator)
	if separatorIndex <= 0 {
		return false
	}
	payloadIndex := len(prefix) + separatorIndex + len(separator)
	return payloadIndex < len(value)
}

func toolOutputImagePart(imageURL string) ChatContentPart {
	return ChatContentPart{
		Type:     "image_url",
		ImageURL: &ChatImageURL{URL: imageURL},
	}
}

// appendAssistantToolCall merges a tool call into the chat message list.
// Parallel tool calls arrive as consecutive *_call items and must share one
// assistant message; the matching tool replies then follow it. Merge into the
// immediately preceding assistant message.
func appendAssistantToolCall(messages []ChatMessage, toolCall ChatToolCall, pendingReasoning string) []ChatMessage {
	if n := len(messages); n > 0 && messages[n-1].Role == "assistant" {
		messages[n-1].ToolCalls = append(messages[n-1].ToolCalls, toolCall)
		if messages[n-1].ReasoningContent == "" {
			messages[n-1].ReasoningContent = pendingReasoning
		}
		return messages
	}
	return append(messages, ChatMessage{
		Role:             "assistant",
		ToolCalls:        []ChatToolCall{toolCall},
		ReasoningContent: pendingReasoning,
	})
}

// normalizeChatMessages is the single place that enforces the tool-call
// invariant the DeepSeek / OpenAI Chat Completions schema requires: an assistant
// message with tool_calls must be immediately followed by one tool message per
// tool_call_id, in order, with nothing in between.
//
// Codex histories violate this in several ways that the builder alone can't fix:
//   - a non-tool message lands between an assistant tool_calls message and its
//     tool replies (e.g. an "Approved command prefix saved" system notice codex
//     injects mid tool-execution);
//   - a parallel tool_call's sibling output never arrives, or a call is left
//     dangling by a mid-execution reconnect (unanswered tool_call);
//   - a tool reply has no announcing assistant tool_call (orphan).
//
// It rebuilds the sequence so each assistant's answered tool_calls are followed
// directly by their replies (in call order); unanswered tool_calls are dropped
// (and an assistant left with neither tool_calls nor content is dropped); orphan
// tool replies and intervening messages are emitted in their natural position
// but never between an assistant tool_calls message and its replies.
func normalizeChatMessages(messages []ChatMessage) []ChatMessage {
	return normalizeChatMessagesWithToolOutputMedia(messages, nil)
}

func normalizeChatMessagesWithToolOutputMedia(messages []ChatMessage, mediaByCallID toolOutputMediaByCallID) []ChatMessage {
	// Index every tool reply by its tool_call_id (last wins on duplicates).
	replies := make(map[string]ChatMessage)
	for _, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			replies[m.ToolCallID] = m
		}
	}

	out := make([]ChatMessage, 0, len(messages))
	for _, m := range messages {
		switch {
		case m.Role == "tool":
			// A bare tool message with no tool_call_id is a direct Chat
			// Completions passthrough; keep it in place. A tool reply whose id is
			// announced by an assistant is emitted right after that assistant
			// (skip the standalone occurrence). Any other tool reply is an orphan
			// and is dropped.
			if m.ToolCallID == "" {
				out = append(out, m)
			}
			continue
		case len(m.ToolCalls) > 0:
			kept := make([]ChatToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if tc.ID == "" {
					continue
				}
				if _, ok := replies[tc.ID]; ok {
					kept = append(kept, tc)
				}
			}
			if len(kept) == 0 {
				// No answered tool_calls left: keep as a plain message if it has
				// content, otherwise drop it entirely.
				if isBlankChatContent(m.Content) {
					continue
				}
				m.ToolCalls = nil
				out = append(out, m)
				continue
			}
			m.ToolCalls = kept
			out = append(out, m)
			for _, tc := range kept {
				out = append(out, replies[tc.ID])
			}

			var mediaParts []ChatContentPart
			for _, tc := range kept {
				media := mediaByCallID[tc.ID]
				if len(media) == 0 {
					continue
				}
				mediaParts = append(mediaParts, ChatContentPart{
					Type: "text",
					Text: fmt.Sprintf(toolOutputMediaAttribution, tc.ID),
				})
				mediaParts = append(mediaParts, media...)
			}
			if len(mediaParts) > 0 {
				content, _ := json.Marshal(mediaParts)
				out = append(out, ChatMessage{Role: "user", Content: content})
			}
		default:
			out = append(out, m)
		}
	}
	return out
}

// isBlankChatContent reports whether a chat message content holds no usable text.
func isBlankChatContent(raw json.RawMessage) bool {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || string(raw) == `""` {
		return true
	}
	return chatMessageContentText(raw) == ""
}

// extractResponsesReasoningText pulls the reasoning text out of a Responses
// reasoning item. The Chat→Responses bridge writes the upstream reasoning_content
// verbatim into the summary_text parts (see closeChatReasoningItem), so codex
// round-trips it there; prefer summary[].text and fall back to content.
func extractResponsesReasoningText(item map[string]json.RawMessage) string {
	var parts []string
	collect := func(raw json.RawMessage) {
		raw = bytesTrimSpace(raw)
		if len(raw) == 0 || string(raw) == "null" {
			return
		}
		var arr []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &arr); err == nil {
			for _, p := range arr {
				if t := rawString(p["text"]); t != "" {
					parts = append(parts, t)
				}
			}
			return
		}
		if t := rawString(raw); t != "" {
			parts = append(parts, t)
		}
	}
	collect(item["summary"])
	if len(parts) == 0 {
		collect(item["content"])
	}
	return strings.Join(parts, "\n")
}

// ExtractResponsesReasoningItem parses a raw Responses input item and, when it
// is a reasoning item, returns its id and extractable plaintext (summary
// preferred, content fallback). ok is false for non-reasoning items. It exists
// for the gateway-side reasoning cache: items with plaintext get (re)cached so
// later encrypted-only replicas of the same item id can be restored.
func ExtractResponsesReasoningItem(raw json.RawMessage) (id string, text string, ok bool) {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", false
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(raw, &item); err != nil {
		return "", "", false
	}
	if rawString(item["type"]) != "reasoning" {
		return "", "", false
	}
	return rawString(item["id"]), extractResponsesReasoningText(item), true
}

func chatCompletionsBridgeRole(role string) string {
	trimmed := strings.TrimSpace(role)
	if trimmed == "" {
		return "user"
	}
	if strings.EqualFold(trimmed, "developer") {
		return "system"
	}
	return role
}

func responsesContentToChatContent(raw json.RawMessage, role string) (json.RawMessage, error) {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		empty, _ := json.Marshal("")
		return empty, nil
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return raw, nil
	}

	var rawParts []json.RawMessage
	if err := json.Unmarshal(raw, &rawParts); err == nil {
		return responsesContentPartsToChatContent(rawParts, role)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		return chatContentFromSingleResponsesPart(rawString(obj["type"]), obj)
	}

	return raw, nil
}

func responsesContentPartsToChatContent(rawParts []json.RawMessage, role string) (json.RawMessage, error) {
	var textParts []string
	var chatParts []ChatContentPart
	hasNonText := false

	for _, rawPart := range rawParts {
		var part map[string]json.RawMessage
		if err := json.Unmarshal(rawPart, &part); err != nil {
			continue
		}
		partType := rawString(part["type"])
		switch partType {
		case "input_text", "output_text", "text", "":
			text := rawString(part["text"])
			if text == "" {
				continue
			}
			textParts = append(textParts, text)
			// FORK-ANCHOR: rc11-prompt-cache-breakpoint-copy（二开：分片级 prompt_cache_breakpoint
			// 复制到 Chat 分片；text/image/file 三类分片与顶层单分片形态同此规则）
			chatParts = append(chatParts, ChatContentPart{
				Type:                  "text",
				Text:                  text,
				PromptCacheBreakpoint: part["prompt_cache_breakpoint"],
			})
		case "input_image", "image_url":
			imageURL := rawString(part["image_url"])
			if imageURL == "" {
				imageURL = rawNestedString(part["image_url"], "url")
			}
			// FORK-ANCHOR: responses-chat-input-image-file-id（二开：仅带 file_id 的 input_image 不再被丢弃，映射为 image_url.file_id）
			// 已知限制：严格 Chat 上游可能对空 url（仅 file_id）或非标准 file_id 字段回 400，
			// 由 400 兼容 failover 兜底；此前是直接跳过该分片（不 400 但丢图）。
			fileID := rawString(part["file_id"])
			if imageURL == "" && fileID == "" {
				continue
			}
			hasNonText = true
			chatParts = append(chatParts, ChatContentPart{
				Type:                  "image_url",
				ImageURL:              &ChatImageURL{URL: imageURL, FileID: fileID},
				PromptCacheBreakpoint: part["prompt_cache_breakpoint"],
			})
		case "input_file":
			// FORK-ANCHOR: responses-chat-input-file-part（二开：input_file 映射为 Chat file 分片，不再被静默丢弃）
			file := chatFileFromResponsesPart(part)
			if file == nil {
				continue
			}
			hasNonText = true
			chatParts = append(chatParts, ChatContentPart{
				Type:                  "file",
				File:                  file,
				PromptCacheBreakpoint: part["prompt_cache_breakpoint"],
			})
		}
	}

	// 全 text 分片拼成纯字符串的既有优化保留：该形态下 Chat 请求里只有 content 字符串，
	// 承载不了分片级 prompt_cache_breakpoint，断点信息在此形态下丢失（已知形态限制）。
	if !hasNonText {
		joined, _ := json.Marshal(strings.Join(textParts, "\n\n"))
		return joined, nil
	}
	if role != "user" {
		joined, _ := json.Marshal(strings.Join(textParts, "\n\n"))
		return joined, nil
	}
	if len(chatParts) == 0 {
		empty, _ := json.Marshal("")
		return empty, nil
	}
	return json.Marshal(chatParts)
}

func chatContentFromSingleResponsesPart(partType string, part map[string]json.RawMessage) (json.RawMessage, error) {
	switch partType {
	case "input_image", "image_url":
		imageURL := rawString(part["image_url"])
		if imageURL == "" {
			imageURL = rawNestedString(part["image_url"], "url")
		}
		// FORK-ANCHOR: responses-chat-single-image-file-id（二开：顶层/单分片 input_image 支持 file_id，空图返回空串）
		// 已知限制：严格 Chat 上游可能对空 url（仅 file_id）或非标准 file_id 字段回 400，
		// 由 400 兼容 failover 兜底；此前是直接跳过该分片（不 400 但丢图）。
		fileID := rawString(part["file_id"])
		if imageURL == "" && fileID == "" {
			return json.Marshal("")
		}
		return json.Marshal([]ChatContentPart{{
			Type:                  "image_url",
			ImageURL:              &ChatImageURL{URL: imageURL, FileID: fileID},
			PromptCacheBreakpoint: part["prompt_cache_breakpoint"],
		}})
	case "input_file":
		// FORK-ANCHOR: responses-chat-single-input-file（二开：顶层 input_file 映射为 file 分片，空文件返回空串）
		file := chatFileFromResponsesPart(part)
		if file == nil {
			return json.Marshal("")
		}
		return json.Marshal([]ChatContentPart{{
			Type:                  "file",
			File:                  file,
			PromptCacheBreakpoint: part["prompt_cache_breakpoint"],
		}})
	default:
		// 文本分片返回纯字符串（既有形态），承载不了分片级 prompt_cache_breakpoint，
		// 断点在此形态下丢失。
		return json.Marshal(rawString(part["text"]))
	}
}

// FORK-ANCHOR: responses-chat-input-file-part（二开：input_file 的 file_data/file_id 都为空时返回 nil 跳过）
func chatFileFromResponsesPart(part map[string]json.RawMessage) *ChatFile {
	fileData := rawString(part["file_data"])
	fileID := rawString(part["file_id"])
	if fileData == "" && fileID == "" {
		return nil
	}
	return &ChatFile{
		Filename: rawString(part["filename"]),
		FileData: fileData,
		FileID:   fileID,
	}
}

// customToolInputSchema 是 custom/freeform 工具降级为 function 工具时的参数 schema。
// chat 协议无法表达 custom 工具的自由文本输入（及其 grammar 约束），退化为单一
// input 字符串参数；回程时再从 arguments 的 input 字段还原（见
// extractCustomToolCallInput）。
const customToolInputSchema = `{"type":"object","properties":{"input":{"type":"string","description":"The raw input for this tool, passed through verbatim."}},"required":["input"]}`

func responsesToolsToChatTools(tools []ResponsesTool) ([]ChatTool, error) {
	// 顶层 function/custom 工具名集合：namespace 子工具摊平后与其撞名时，chat
	// 上游无法按 namespace 区分调用归属。这类请求在原生 Responses 上游是合法的
	// （按 namespace+name 路由），歧义由摊平转换制造且无法消除，必须显式拒绝，
	// 不能静默降级（重复声明发给上游、回程还原到错误工具）。
	topLevel := make(map[string]bool)
	for _, tool := range tools {
		if (tool.Type == "function" || tool.Type == "custom") && tool.Name != "" {
			if topLevel[tool.Name] {
				return nil, fmt.Errorf("duplicate top-level executable tool name %q; this upstream cannot disambiguate duplicate names, rename one of the tools", tool.Name)
			}
			topLevel[tool.Name] = true
		}
	}
	flatOwner := make(map[string]NamespacedToolName)
	toolSearchDeclared := false
	out := make([]ChatTool, 0, len(tools))
	for _, tool := range tools {
		switch tool.Type {
		case "function":
			// FORK-ANCHOR: responses-nested-function-tool (二开：无 name 的工具不能下发，否则上游 422)
			if strings.TrimSpace(tool.Name) == "" {
				continue
			}
			out = append(out, ChatTool{
				Type: "function",
				Function: &ChatFunction{
					Name:        tool.Name,
					Description: tool.Description,
					Parameters:  tool.Parameters,
					Strict:      tool.Strict,
				},
			})
		case "custom":
			// codex 0.14x 的核心执行工具 exec 即为 custom 类型；丢弃它会让模型
			// 无法执行任何命令，必须降级为 function 工具透传。
			if strings.TrimSpace(tool.Name) == "" {
				continue
			}
			out = append(out, ChatTool{
				Type: "function",
				Function: &ChatFunction{
					Name:        tool.Name,
					Description: tool.Description,
					Parameters:  json.RawMessage(customToolInputSchema),
				},
			})
		case "tool_search":
			// 代理不能改名（codex 的模型侧按 tool_search 这个名字调用），与客户端
			// 声明的同名工具无法区分——回程会把普通工具的调用劫持成 tool_search_call，
			// 必须显式拒绝；重复声明 type=tool_search 去重即可。
			if topLevel[toolSearchProxyName] {
				return nil, fmt.Errorf("built-in tool_search conflicts with a declared tool named %q; this upstream cannot disambiguate them, rename the tool", toolSearchProxyName)
			}
			if toolSearchDeclared {
				continue
			}
			toolSearchDeclared = true
			out = append(out, toolSearchProxyChatTool())
		case "namespace":
			flattened, err := namespaceChildrenToChatTools(tool, topLevel, flatOwner)
			if err != nil {
				return nil, err
			}
			out = append(out, flattened...)
		case "x_search":
			out = append(out, ChatTool{
				Type:                     "x_search",
				AllowedXHandles:          tool.AllowedXHandles,
				ExcludedXHandles:         tool.ExcludedXHandles,
				FromDate:                 tool.FromDate,
				ToDate:                   tool.ToDate,
				EnableImageUnderstanding: tool.EnableImageUnderstanding,
				EnableVideoUnderstanding: tool.EnableVideoUnderstanding,
			})
		}
		// 其余类型（web_search、image_generation 等服务端工具）在 chat 上游没有
		// 对应能力，维持丢弃。
	}
	return out, nil
}

// toolSearchProxyName 是 tool_search 服务端工具降级后的 function 工具名。模型对
// 它的调用以同名 function_call 原样回传，由 codex 端路由。
const toolSearchProxyName = "tool_search"

const toolSearchProxySchema = `{"type":"object","properties":{"query":{"type":"string","description":"Search query for tools or connectors to load."},"limit":{"type":"integer","description":"Maximum number of tool groups to return."}},"required":["query"]}`

func toolSearchProxyChatTool() ChatTool {
	return ChatTool{
		Type: "function",
		Function: &ChatFunction{
			Name:        toolSearchProxyName,
			Description: "Search and load Codex tools, plugins, connectors, and MCP namespaces for the current task.",
			Parameters:  json.RawMessage(toolSearchProxySchema),
		},
	}
}

// namespaceChildrenToChatTools 将 namespace 工具的 function/custom 子工具摊平为顶层
// function 工具，名字加 "<namespace>__" 前缀。摊平名与顶层工具或其他 namespace
// 撞名时返回错误（歧义不可消除，显式拒绝）；同一 (namespace, 子工具) 的重复声明
// 去重后不算冲突。
func namespaceChildrenToChatTools(tool ResponsesTool, topLevel map[string]bool, flatOwner map[string]NamespacedToolName) ([]ChatTool, error) {
	if tool.Name == "" {
		return nil, nil
	}
	children := tool.Tools
	if len(children) == 0 {
		children = tool.Children
	}
	var out []ChatTool
	for _, child := range children {
		if (child.Type != "function" && child.Type != "custom") || child.Name == "" {
			continue
		}
		flat := flattenNamespaceToolName(tool.Name, child.Name)
		entry := NamespacedToolName{Namespace: tool.Name, Name: child.Name, Custom: child.Type == "custom"}
		if topLevel[flat] {
			return nil, fmt.Errorf("namespace tool %q/%q flattens to %q which conflicts with a top-level tool of the same name; this upstream cannot disambiguate them, rename one of the tools", tool.Name, child.Name, flat)
		}
		if prev, ok := flatOwner[flat]; ok {
			if prev == entry {
				continue
			}
			return nil, fmt.Errorf("namespace tools %q/%q and %q/%q both flatten to %q; this upstream cannot disambiguate them, rename one of the tools", prev.Namespace, prev.Name, tool.Name, child.Name, flat)
		}
		flatOwner[flat] = entry
		parameters := child.Parameters
		if child.Type == "custom" {
			parameters = json.RawMessage(customToolInputSchema)
		}
		out = append(out, ChatTool{
			Type: "function",
			Function: &ChatFunction{
				Name:        flat,
				Description: child.Description,
				Parameters:  parameters,
				Strict:      child.Strict,
			},
		})
	}
	return out, nil
}

// chatToolNameMaxLen 是 Chat Completions function 工具名的通用长度上限。
const chatToolNameMaxLen = 64

// flattenNamespaceToolName 生成 namespace 子工具的摊平名；超长时截断并追加
// sha256 短哈希保证唯一性。
func flattenNamespaceToolName(namespace, name string) string {
	full := namespace + "__" + name
	if len(full) <= chatToolNameMaxLen {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	suffix := "__" + hex.EncodeToString(sum[:4])
	prefixLen := chatToolNameMaxLen - len(suffix)
	var prefix strings.Builder
	for _, ch := range full {
		if prefix.Len()+len(string(ch)) > prefixLen {
			break
		}
		_, _ = prefix.WriteRune(ch)
	}
	return prefix.String() + suffix
}

// responsesToolChoiceToChatToolChoice 把 Responses 的 tool_choice 转为 chat 形态。
// declared 是转换后实际声明的 chat 工具名集合：具名选择项仅在目标工具幸存时转发，
// 服务端工具（web_search 等）的选择项随工具本身丢弃——指向未声明工具的 tool_choice
// 会被 chat 上游 400 拒绝。返回 nil 表示丢弃 tool_choice。
func responsesToolChoiceToChatToolChoice(raw json.RawMessage, declared map[string]bool) json.RawMessage {
	var choice map[string]json.RawMessage
	if err := json.Unmarshal(raw, &choice); err != nil {
		// "auto"/"none"/"required" 等字符串形式原样转发。
		return raw
	}
	var name string
	switch rawString(choice["type"]) {
	case "x_search":
		if !declared["x_search"] {
			return nil
		}
		out, err := json.Marshal(map[string]any{"type": "x_search"})
		if err != nil {
			return raw
		}
		return out
	case "tool_search":
		// tool_search 未被丢弃而是降级为同名 function 代理（见
		// responsesToolsToChatTools），强制选择它同样降级为 function 选择，
		// 静默丢弃会把强制搜索退化为自动选择。
		name = toolSearchProxyName
	case "function", "custom":
		// custom 工具已降级为 function 工具，指向它的 tool_choice 同样按 function 转换。
		name = rawString(choice["name"])
		if name == "" {
			name = rawNestedString(choice["function"], "name")
		}
		if name == "" {
			return raw
		}
	default:
		return nil
	}
	if !declared[name] {
		return nil
	}
	out, err := json.Marshal(map[string]any{
		"type": "function",
		"function": map[string]string{
			"name": name,
		},
	})
	if err != nil {
		return raw
	}
	return out
}

// extractCustomToolCallInput 从降级 function 调用的 arguments 中还原 custom 工具的
// 自由文本输入：优先取 {"input": "..."} 的 input 字段；模型未按 schema 输出时原样
// 回传，交由客户端校验、模型重试。
func extractCustomToolCallInput(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return trimmed
	}
	if raw, ok := obj["input"]; ok {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
		return trimmed
	}
	if len(obj) == 0 {
		return ""
	}
	return trimmed
}

// ChatCompletionsResponseToResponses converts a non-streaming Chat Completions
// response into a Responses API response. customTools 是客户端请求中 custom 工具
// 的名字集合（见 CustomToolNames），命中的调用会还原为 custom_tool_call 项；
// toolSearch 表示客户端声明了 tool_search 工具（见 HasToolSearchTool），代理工具
// 的调用会还原为 tool_search_call 项；namespaceTools 是 namespace 子工具的摊平名
// 映射（见 NamespaceToolNames），命中的调用还原为带 namespace 字段的原始工具类型。
func ChatCompletionsResponseToResponses(resp *ChatCompletionsResponse, model string, customTools, functionTools map[string]bool, toolSearch bool, namespaceTools map[string]NamespacedToolName) *ResponsesResponse {
	id := ""
	if resp != nil {
		id = resp.ID
	}
	if id == "" {
		id = generateResponsesID()
	}

	// Carry the upstream's own creation timestamp when it sent one; otherwise
	// stamp now, same fallback shape as the generated id above.
	createdAt := int64(0)
	if resp != nil {
		createdAt = resp.Created
	}
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}

	out := &ResponsesResponse{
		ID:          id,
		Object:      "response",
		CreatedAt:   createdAt,
		Model:       model,
		Status:      "completed",
		ServiceTier: chatServiceTier(resp),
	}
	if resp == nil {
		out.Output = []ResponsesOutput{emptyResponsesMessageOutput()}
		return out
	}
	if out.Model == "" {
		out.Model = resp.Model
	}

	if len(resp.Choices) > 0 {
		// FORK-ANCHOR: cc-responses-bridge-single-choice（二开：非流式多候选
		// 与流式一致，只取 index 0 的候选；数组顺序不保证按 index 排列。）
		choice := pickChoiceZero(resp.Choices)
		var droppedInvalidToolArgs bool
		out.Output, droppedInvalidToolArgs = chatMessageToResponsesOutput(choice.Message, choice.FinishReason, customTools, functionTools, toolSearch, namespaceTools)
		// FORK-ANCHOR: cc-responses-bridge-content-filter-terminal（二开：finish_reason=content_filter
		// 映射为 incomplete/content_filter；上游 f80c27712 的 chatResponsesIncompleteReason
		// 已覆盖 length 与 content_filter 两种收尾，二开 switch 被其取代。）
		if reason := chatResponsesIncompleteReason(choice.FinishReason); reason != "" {
			out.Status = "incomplete"
			out.IncompleteDetails = &ResponsesIncompleteDetails{Reason: reason}
		} else if droppedInvalidToolArgs {
			// FORK-ANCHOR: rc-nonstream-invalid-tool-args-incomplete（二开：非法工具参数被丢弃时
			// 标记 incomplete，避免客户端收到 completed + 空消息而不知道调用被丢弃）
			out.Status = "incomplete"
			out.IncompleteDetails = &ResponsesIncompleteDetails{Reason: "invalid_tool_arguments"}
		}
	}
	if len(out.Output) == 0 {
		out.Output = []ResponsesOutput{emptyResponsesMessageOutput()}
	}
	if resp.Usage != nil {
		out.Usage = ChatUsageToResponsesUsage(resp.Usage)
	}
	return out
}

func chatServiceTier(resp *ChatCompletionsResponse) string {
	if resp == nil {
		return ""
	}
	return resp.ServiceTier
}

// pickChoiceZero 返回 index 0 的候选；没有 index 0 时退回第一个候选。
// FORK-ANCHOR: cc-responses-bridge-single-choice（二开：单输出转换固定取候选 0）
func pickChoiceZero(choices []ChatChoice) ChatChoice {
	for _, choice := range choices {
		if choice.Index == 0 {
			return choice
		}
	}
	return choices[0]
}

func chatResponsesIncompleteReason(finishReason string) string {
	switch finishReason {
	case "length":
		return "max_output_tokens"
	case "content_filter":
		return "content_filter"
	}
	return ""
}

func chatMessageToResponsesOutput(message ChatMessage, finishReason string, customTools, functionTools map[string]bool, toolSearch bool, namespaceTools map[string]NamespacedToolName) ([]ResponsesOutput, bool) {
	var outputs []ResponsesOutput
	droppedInvalidToolArgs := false
	reasoning := message.reasoningText()
	// FORK-ANCHOR: rc-nonstream-blank-reasoning-suppress（二开：非流式空白 reasoning 与流式同口径
	// 不产出 reasoning 项）
	if strings.TrimSpace(reasoning) != "" {
		outputs = append(outputs, ResponsesOutput{
			Type: "reasoning",
			ID:   generateItemID(),
			Summary: []ResponsesSummary{{
				Type: "summary_text",
				Text: reasoning,
			}},
		})
	}

	text := chatMessageContentText(message.Content)
	// FORK-ANCHOR: cc-responses-bridge-reasoning-dup-guard（二开：整段 reasoning
	// 被上游原样复制进 content 时不再产出可见 message 项，与 Messages→Chat 直桥一致。）
	duplicatedReasoning := reasoning != "" && text == reasoning
	var visible string
	var leakedThinking []string
	if !duplicatedReasoning {
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（非流式正文里的
		// <thinking>/<think>/<analysis>/<reasoning> 标签内容改走 reasoning 项，不再进入
		// 可见 output_text；标签片段按顺序排在 message 项之前。）
		visible, leakedThinking = ccSplitThinkingTagsFromText(text)
	}
	text = visible
	// FORK-ANCHOR: cc-anthropic-bridge-reasoning-copy-guard（二开：不再把
	// reasoning-only 回复复制成可见正文。思考内容只出现在 reasoning 项里，
	// 与 Messages→Chat 直桥的非流式行为保持一致。）
	for _, leaked := range leakedThinking {
		outputs = append(outputs, ResponsesOutput{
			Type: "reasoning",
			ID:   generateItemID(),
			Summary: []ResponsesSummary{{
				Type: "summary_text",
				Text: leaked,
			}},
		})
	}
	// 上游 f80c27712：refusal 作为独立内容部分保留。message 项的产出条件保留二开
	// 严格版（text 非空才产出）：二开 reasoning 复制守卫下 reasoning-only 回复不得
	// 合成空 message；上游 `Refusal == "" && len(ToolCalls) == 0` 的补空正文分支
	// 与之冲突，弃用。refusal 单独存在时仍产出 message 项承载 refusal 部分。
	var content []ResponsesContentPart
	if text != "" {
		content = append(content, ResponsesContentPart{Type: "output_text", Text: text})
	}
	if message.Refusal != "" {
		content = append(content, ResponsesContentPart{Type: "refusal", Refusal: message.Refusal})
	}
	if len(content) > 0 {
		outputs = append(outputs, ResponsesOutput{
			Type: "message", ID: generateItemID(), Role: "assistant", Content: content, Status: "completed",
		})
	}

	for _, toolCall := range message.ToolCalls {
		// FORK-ANCHOR: cc-responses-bridge-nonstream-call-id-placeholder（二开：Chat 工具调用缺 id 时生成占位 call_id，避免 Responses 必填 call_id 被 omitempty 吞掉）
		callID := toolCall.ID
		if callID == "" {
			callID = generateItemID()
		}
		arguments := toolCall.Function.Arguments
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		if customName, ok := customToolCallName(toolCall.Function.Name, customTools, functionTools, namespaceTools); ok {
			namespace := ""
			if namespaced, exists := namespaceTools[toolCall.Function.Name]; exists && namespaced.Custom {
				customName, namespace = namespaced.Name, namespaced.Namespace
			}
			outputs = append(outputs, ResponsesOutput{
				Type:      "custom_tool_call",
				ID:        generateItemID(),
				CallID:    callID,
				Name:      customName,
				Namespace: namespace,
				Input:     extractCustomToolCallInput(arguments),
				Status:    "completed",
			})
			continue
		}
		if toolSearch && toolCall.Function.Name == toolSearchProxyName {
			outputs = append(outputs, ResponsesOutput{
				Type:      "tool_search_call",
				ID:        generateItemID(),
				CallID:    callID,
				Arguments: arguments,
				Status:    "completed",
			})
			continue
		}
		// Ordinary Responses function_call arguments must contain valid JSON.
		// Do not mark a truncated non-streaming Chat tool call as completed;
		// Codex would persist it and poison the next request in the same way as
		// the streaming variant guarded by ValidateToolCallArguments.
		if !json.Valid([]byte(arguments)) {
			// FORK-ANCHOR: rc-nonstream-invalid-tool-args-incomplete（二开：记录非法工具参数被丢弃）
			droppedInvalidToolArgs = true
			continue
		}
		if ns, ok := namespaceTools[toolCall.Function.Name]; ok {
			outputs = append(outputs, ResponsesOutput{
				Type:      "function_call",
				ID:        generateItemID(),
				CallID:    callID,
				Name:      ns.Name,
				Namespace: ns.Namespace,
				Arguments: arguments,
				Status:    "completed",
			})
			continue
		}
		outputs = append(outputs, ResponsesOutput{
			Type:      "function_call",
			ID:        generateItemID(),
			CallID:    callID,
			Name:      toolCall.Function.Name,
			Arguments: arguments,
			Status:    "completed",
		})
	}

	return outputs, droppedInvalidToolArgs
}

// toolSearchCallArgumentsJSON 把降级 function 调用累积的 arguments 字符串还原为
// tool_search_call 线上要求的 JSON 对象；模型未按 schema 输出（非法 JSON）时按
// 字符串值兜底，交由 codex 解析报错后让模型重试。
func toolSearchCallArgumentsJSON(arguments string) json.RawMessage {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	fallback, _ := json.Marshal(arguments)
	return fallback
}

func emptyResponsesMessageOutput() ResponsesOutput {
	return ResponsesOutput{
		Type:    "message",
		ID:      generateItemID(),
		Role:    "assistant",
		Content: []ResponsesContentPart{{Type: "output_text", Text: ""}},
		Status:  "completed",
	}
}

func chatMessageContentText(raw json.RawMessage) string {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []ChatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var texts []string
		for _, part := range parts {
			if part.Type == "text" && part.Text != "" {
				texts = append(texts, part.Text)
			}
		}
		return strings.Join(texts, "\n\n")
	}
	return ""
}

// ChatUsageToResponsesUsage converts Chat Completions token usage to Responses
// usage shape.
func ChatUsageToResponsesUsage(usage *ChatUsage) *ResponsesUsage {
	if usage == nil {
		return nil
	}
	out := &ResponsesUsage{
		InputTokens:              usage.PromptTokens,
		OutputTokens:             usage.CompletionTokens,
		TotalTokens:              usage.TotalTokens,
		CacheCreationInputTokens: usage.PromptTokensDetails.cacheCreationInputTokens(),
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.InputTokens + out.OutputTokens
	}
	// FORK-ANCHOR: cc-responses-usage-details-symmetric（二开：补全 completion_tokens_details →
	// output_tokens_details；DeepSeek prompt_cache_hit_tokens 回填 cached_tokens，与计费口径一致）
	if details := usage.CompletionTokensDetails; details != nil &&
		(details.ReasoningTokens > 0 || details.AudioTokens > 0 ||
			details.AcceptedPredictionTokens > 0 || details.RejectedPredictionTokens > 0) {
		out.OutputTokensDetails = &ResponsesOutputTokensDetails{
			ReasoningTokens:          details.ReasoningTokens,
			AudioTokens:              details.AudioTokens,
			AcceptedPredictionTokens: details.AcceptedPredictionTokens,
			RejectedPredictionTokens: details.RejectedPredictionTokens,
		}
	}
	cachedTokens := 0
	if usage.PromptTokensDetails != nil {
		cachedTokens = usage.PromptTokensDetails.CachedTokens
	}
	if cachedTokens == 0 && usage.PromptCacheHitTokens != nil && *usage.PromptCacheHitTokens > 0 {
		cachedTokens = *usage.PromptCacheHitTokens
	}
	if usage.PromptTokensDetails != nil && (cachedTokens > 0 ||
		usage.PromptTokensDetails.CacheCreationTokens > 0 || usage.PromptTokensDetails.CacheWriteTokens > 0) {
		out.InputTokensDetails = &ResponsesInputTokensDetails{
			CachedTokens:        cachedTokens,
			CacheCreationTokens: usage.PromptTokensDetails.CacheCreationTokens,
			CacheWriteTokens:    usage.PromptTokensDetails.CacheWriteTokens,
		}
		if out.CacheCreationInputTokens == 0 {
			out.InputTokensDetails.CacheCreationTokens = 0
			out.InputTokensDetails.CacheWriteTokens = 0
		}
	} else if cachedTokens > 0 {
		out.InputTokensDetails = &ResponsesInputTokensDetails{CachedTokens: cachedTokens}
	}
	return out
}

// ChatCompletionsToResponsesStreamState tracks state while converting Chat
// Completions SSE chunks into Responses SSE events.
type ChatCompletionsToResponsesStreamState struct {
	ResponseID     string
	Model          string
	Created        int64
	ServiceTier    string // upstream Chat chunk service_tier, echoed on response events
	SequenceNumber int
	CreatedSent    bool
	CompletedSent  bool

	// nextOutputIndex assigns sequential output_index values to items as they
	// are opened (reasoning, message, tool calls), so the streamed indices match
	// the order of items in the final response.output array.
	nextOutputIndex int

	// Reasoning item lifecycle. DeepSeek-style upstreams stream all
	// reasoning_content before any content, so reasoning is modeled as its own
	// "reasoning" output item that must be opened (output_item.added) before any
	// reasoning delta and closed before the message/tool items open.
	ReasoningItemID string
	ReasoningIndex  int
	ReasoningOpen   bool
	ReasoningDone   bool

	// Message item + output_text content-part lifecycle.
	MessageItemID string
	MessageIndex  int
	TextPartOpen  bool

	Text          strings.Builder
	Reasoning     strings.Builder
	Refusal       strings.Builder
	RefusalItemID string
	RefusalIndex  int
	// FORK-ANCHOR: responses-chat-reasoning-sealed-snapshot（二开：记录 reasoning 项
	// 封口时的文本快照。封口后上游仍可能补发 reasoning，终止输出必须用快照，
	// 保证 completed.output 与流内 reasoning_summary_text.done 的摘要一致。
	// ReasoningSealed 表示快照已记录，与 ReasoningDone 区分——从未流式打开过的
	// 推理也会被标 done。）
	ReasoningSealedText string
	ReasoningSealed     bool
	// FORK-ANCHOR: responses-chat-blank-reasoning-pending（二开：暂存 reasoning
	// 项打开前的空白推理增量，等真实推理到达时一并写出。）
	ReasoningPending strings.Builder

	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（流式正文思考标签守卫）
	// textGuard 把正文里 <thinking> 等标签包裹的内容改道到 reasoning 摘要项；
	// textGuardDiverted 记录守卫是否搬出过思考片段，避免把纯标签正文再当作
	// reasoning-only 回复复制成可见文本（见 synthesizeChatReasoningFallbackMessage）。
	textGuard         ccTextGuard
	textGuardDiverted bool

	// FORK-ANCHOR: cc-responses-bridge-reasoning-dup-guard（二开：流式重复推理
	// 守卫，上游把整段 reasoning 原样复制进 content 时不再作为可见正文重复输出。）
	dupGuard ccReasoningDuplicateGuard

	// Tool-call lifecycle, keyed by the normalized tool slot. Upstream
	// tool_call indexes are mapped to dense slots in first-seen order.
	ToolCalls           map[int]*ChatToolCall
	ToolItemIDs         map[int]string
	ToolOutputIndex     map[int]int
	toolArgumentBuffers map[int]*strings.Builder
	// FORK-ANCHOR: responses-chat-tool-index-contiguous（二开：上游 Chat
	// tool_calls[].index 映射为按出现顺序从 0 连续分配的槽位，避免空洞/非零起始
	// 导致收尾遍历漏掉工具调用）
	toolCallSlots map[int]int

	// CustomTools 是客户端请求中 custom/freeform 工具的名字集合（见
	// CustomToolNames）。命中的调用按 custom_tool_call 生命周期下发，codex 才能
	// 路由回它注册的 custom 工具。
	CustomTools map[string]bool

	// FunctionTools is the set of explicitly declared top-level function tools.
	FunctionTools map[string]bool

	// ToolSearchDeclared 表示客户端请求声明了 tool_search 工具（见
	// HasToolSearchTool）。命中的代理调用按 tool_search_call 项还原，codex 只按
	// 该项类型（且 execution=client）执行 tool search。
	ToolSearchDeclared bool

	// NamespaceTools 是 namespace 子工具的摊平名 → 原始归属映射（见
	// NamespaceToolNames）。命中的调用还原为带 namespace 字段的原始工具类型，
	// codex 按 namespace+name 路由。
	NamespaceTools map[string]NamespacedToolName

	// toolIsCustom 记录每个工具调用宣告时的类型判定，保证 added/done 事件的
	// 项类型一致。
	toolIsCustom map[int]bool

	// toolIsToolSearch 记录工具调用是否判定为 tool_search 代理调用。
	toolIsToolSearch map[int]bool

	// toolNamespace 记录工具调用宣告时命中的 namespace 归属（见 NamespaceTools）。
	toolNamespace map[int]NamespacedToolName

	// toolAnnounced 记录 output_item.added 是否已发出。存在 custom 工具且名字
	// 尚未到达时延迟宣告，待名字可判定类型后再补发（见 announceChatToolItem）。
	toolAnnounced map[int]bool

	FinishReason string
	Usage        *ResponsesUsage
}

// NewChatCompletionsToResponsesStreamState returns an initialized stream state.
func NewChatCompletionsToResponsesStreamState(model string) *ChatCompletionsToResponsesStreamState {
	return &ChatCompletionsToResponsesStreamState{
		ResponseID:       generateResponsesID(),
		Model:            model,
		Created:          time.Now().Unix(),
		ToolCalls:        make(map[int]*ChatToolCall),
		ToolItemIDs:      make(map[int]string),
		ToolOutputIndex:  make(map[int]int),
		toolIsCustom:     make(map[int]bool),
		toolIsToolSearch: make(map[int]bool),
		toolNamespace:    make(map[int]NamespacedToolName),
		toolAnnounced:    make(map[int]bool),
	}
}

// ValidateToolCallArguments checks the accumulated function-call arguments
// before the stream is finalized. A tool call whose argument stream was
// truncated must not be emitted as a completed Responses item: Codex will
// persist it and replay it on the next turn, where a Chat Completions provider
// rejects the whole request.
func (state *ChatCompletionsToResponsesStreamState) ValidateToolCallArguments() error {
	if state == nil {
		return nil
	}
	for idx, toolCall := range state.ToolCalls {
		if toolCall == nil {
			continue
		}
		if state.toolIsCustom[idx] || state.toolIsToolSearch[idx] {
			continue
		}
		arguments := strings.TrimSpace(toolCall.Function.Arguments)
		if arguments == "" {
			continue
		}
		if !json.Valid([]byte(arguments)) {
			return fmt.Errorf("tool call %q (%s) arguments are invalid JSON", toolCall.ID, toolCall.Function.Name)
		}
	}
	return nil
}

// chatToolCallSlot picks the state slot for a streamed tool-call delta.
// Standard upstreams send an index; it is normalized to a dense slot in
// first-seen order instead of being used as the slot as-is, so upstream
// indexes that start at a non-zero value or leave gaps (for example 1, 3)
// still let closeChatToolItems and chatOutput walk every call. The same
// upstream index keeps the same slot across chunks. Google AI Studio's
// OpenAI-compatible endpoint omits the index and streams each parallel call
// whole, with its own id, in its own chunk; defaulting to 0 merged those calls
// into one invalid JSON argument string. Without an index, a delta continues
// the last call when it has no id or repeats that call's id, and otherwise
// opens the next slot (slots stay contiguous, as closeChatToolItems expects).
// FORK-ANCHOR: responses-chat-tool-index-contiguous（二开：按工具出现顺序分配
// 连续槽位，映射保留同一上游 index 跨 chunk 的增量）
// FORK-ANCHOR: responses-chat-tool-slot-mixed-index（二开：无 index 的新槽位也
// 登记隐式上游 index，并优先按已有 id 归槽，避免混用有/无 index chunk 时撞槽）
func chatToolCallSlot(state *ChatCompletionsToResponsesStreamState, toolCall ChatToolCall) int {
	if toolCall.Index != nil {
		if slot, ok := state.toolCallSlots[*toolCall.Index]; ok {
			// FORK-ANCHOR: responses-chat-tool-slot-id-conflict（二开：同一上游
			// index 命中槽位但槽内已有非空 id、本 chunk 又带来不同 id 时，说明是
			// 另一个工具调用，另开槽并重绑该 index，避免两个工具的参数拼成非法
			// JSON；槽内 id 为空（占位/迟到 id）或 id 相同仍沿用原槽位。）
			if stored := state.ToolCalls[slot]; stored != nil &&
				stored.ID != "" && toolCall.ID != "" && stored.ID != toolCall.ID {
				newSlot := len(state.ToolCalls)
				state.toolCallSlots[*toolCall.Index] = newSlot
				return newSlot
			}
			return slot
		}
		slot := len(state.ToolCalls)
		if state.toolCallSlots == nil {
			state.toolCallSlots = make(map[int]int)
		}
		state.toolCallSlots[*toolCall.Index] = slot
		return slot
	}
	// 无 index 但带 id：已有同 id 的工具调用则继续该槽位，避免重复开槽。
	if toolCall.ID != "" {
		for slot, call := range state.ToolCalls {
			if call != nil && call.ID == toolCall.ID {
				return slot
			}
		}
	}
	last := len(state.ToolCalls) - 1
	if last >= 0 {
		if prev := state.ToolCalls[last]; prev != nil && (toolCall.ID == "" || toolCall.ID == prev.ID) {
			return last
		}
	}
	slot := len(state.ToolCalls)
	if state.toolCallSlots == nil {
		state.toolCallSlots = make(map[int]int)
	}
	nextIndex := 0
	for index := range state.toolCallSlots {
		if index >= nextIndex {
			nextIndex = index + 1
		}
	}
	state.toolCallSlots[nextIndex] = slot
	return slot
}

func (state *ChatCompletionsToResponsesStreamState) allocOutputIndex() int {
	idx := state.nextOutputIndex
	state.nextOutputIndex++
	return idx
}

// ChatCompletionsChunkToResponsesEvents converts one Chat Completions stream
// chunk into zero or more Responses stream events.
func ChatCompletionsChunkToResponsesEvents(
	chunk *ChatCompletionsChunk,
	state *ChatCompletionsToResponsesStreamState,
) []ResponsesStreamEvent {
	if chunk == nil || state == nil {
		return nil
	}
	if chunk.ID != "" {
		state.ResponseID = chunk.ID
	}
	if state.Model == "" && chunk.Model != "" {
		state.Model = chunk.Model
	}
	if chunk.ServiceTier != "" {
		state.ServiceTier = chunk.ServiceTier
	}
	if chunk.Usage != nil {
		state.Usage = ChatUsageToResponsesUsage(chunk.Usage)
	}

	var events []ResponsesStreamEvent
	events = append(events, ensureChatToResponsesCreated(state)...)

	for _, choice := range chunk.Choices {
		// FORK-ANCHOR: cc-responses-bridge-single-choice（多候选防护：只处理候选 0
		// 的正文、推理、工具调用与 finish_reason，避免多个候选交错拼接进同一响应。）
		if choice.Index != 0 {
			continue
		}
		// Reasoning is emitted as its own output item and must be opened
		// (output_item.added + reasoning_summary_part.added) before the first
		// delta, otherwise a strict client discards the delta. The leading
		// empty-string reasoning delta upstreams send is filtered out.
		reasoning := choice.Delta.reasoningText()
		if reasoning != nil && *reasoning != "" {
			state.dupGuard.appendReasoning(*reasoning)
			// FORK-ANCHOR: responses-chat-blank-reasoning-suppress（二开：空白 reasoning
			// 不提前打开 reasoning 输出项，由 appendChatReasoningDelta 挂起等待真实推理。）
			events = append(events, state.appendChatReasoningDelta(*reasoning)...)
		}
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（流式正文先过
			// 思考标签守卫：thinking 片段走 reasoning 摘要增量，text 片段走
			// output_text；首个可见文本仍先关闭 reasoning 项再开 message 项。）
			// FORK-ANCHOR: cc-responses-bridge-reasoning-dup-guard（二开：正文先过
			// 重复推理守卫，确认不是 reasoning 复制后再交给思考标签守卫。）
			events = append(events, state.ccResponsesDupFeed(*choice.Delta.Content)...)
		}
		if refusal := choice.Delta.Refusal; refusal != nil && *refusal != "" {
			events = append(events, closeChatReasoningItem(state)...)
			if state.RefusalItemID == "" {
				state.RefusalItemID = generateItemID()
				state.RefusalIndex = state.allocOutputIndex()
				item := state.refusalItem("in_progress")
				item.Content = nil
				events = append(events,
					chatToResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
						OutputIndex: state.RefusalIndex, Item: &item,
					}),
					chatToResponsesEvent(state, "response.content_part.added", &ResponsesStreamEvent{
						OutputIndex: state.RefusalIndex, ItemID: state.RefusalItemID,
						Part: &ResponsesContentPart{Type: "refusal"},
					}),
				)
			}
			_, _ = state.Refusal.WriteString(*refusal)
			events = append(events, chatToResponsesEvent(state, "response.refusal.delta", &ResponsesStreamEvent{
				OutputIndex: state.RefusalIndex, ItemID: state.RefusalItemID, Delta: *refusal,
			}))
		}

		for _, toolCall := range choice.Delta.ToolCalls {
			// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（工具调用前释放守卫缓冲）
			events = append(events, state.ccResponsesDupFlush()...)
			events = append(events, state.ccResponsesEmitSpans(state.textGuard.finish())...)
			idx := chatToolCallSlot(state, toolCall)
			stored, ok := state.ToolCalls[idx]
			if !ok {
				// A tool call closes any open reasoning item first.
				events = append(events, closeChatReasoningItem(state)...)
				copyCall := toolCall
				// FORK-ANCHOR: cc-responses-bridge-tool-call-id-consistent（二开：
				// 首个 chunk 缺 id 时不再先填占位 id，而是在宣告前等真实 id 到达；
				// 若流结束仍无 id，由 announceChatToolItem 统一生成占位 id。）
				copyCall.Type = "function"
				// Arguments are accumulated by the shared block below so the
				// emitted delta and the stored value stay in sync. Some upstreams
				// (e.g. GLM/Zhipu) pack id+name+arguments into the first tool_call
				// chunk; without this reset the first chunk's arguments would be
				// counted twice (once from this copy, once from the append below),
				// producing a doubled, invalid JSON like {"a":1}{"a":1}.
				copyCall.Function.Arguments = ""
				state.ToolCalls[idx] = &copyCall
				stored = &copyCall
				state.ToolItemIDs[idx] = generateItemID()
				// FORK-ANCHOR: responses-chat-tool-output-index-defer（二开：output_index
				// 不在建槽时预占，延后到 announceChatToolItem 真正发出 added 时再分配，
				// 避免缺 id 的槽位先占号后 added 顺序与 output_index 倒置。）
			} else {
				if toolCall.ID != "" {
					stored.ID = toolCall.ID
				}
				if toolCall.Function.Name != "" {
					stored.Function.Name = toolCall.Function.Name
				}
			}
			events = append(events, announceChatToolItem(state, idx, stored, false)...)
			if toolCall.Function.Arguments != "" {
				stored.Function.Arguments = appendIndexedStreamString(&state.toolArgumentBuffers, idx, stored.Function.Arguments, toolCall.Function.Arguments)
				// 未宣告（名字或 id 未到）时仅累积，宣告时统一补发；custom 调用的
				// arguments 是包裹 input 的 JSON 片段，无法增量还原为自由文本
				// 输入，缓冲整份 arguments 收尾时一次性下发（见 closeChatToolItems）；
				// tool_search 调用同样收尾时随 output_item.done 全量下发。
				if state.toolAnnounced[idx] && !state.toolIsCustom[idx] && !state.toolIsToolSearch[idx] {
					events = append(events, chatToResponsesEvent(state, "response.function_call_arguments.delta", &ResponsesStreamEvent{
						OutputIndex: state.ToolOutputIndex[idx],
						ItemID:      state.ToolItemIDs[idx],
						Delta:       toolCall.Function.Arguments,
						CallID:      stored.ID,
						Name:        stored.Function.Name,
					}))
				}
			}
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			state.FinishReason = *choice.FinishReason
		}
	}

	return events
}

// FinalizeChatCompletionsResponsesStream emits terminal Responses events.
func FinalizeChatCompletionsResponsesStream(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if state == nil || state.CompletedSent {
		return nil
	}
	var events []ResponsesStreamEvent
	events = append(events, ensureChatToResponsesCreated(state)...)

	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（流结束先释放守卫缓冲，
	// 再关闭 reasoning / message / tool 项）
	// FORK-ANCHOR: cc-responses-bridge-reasoning-dup-guard（二开：流结束先释放
	// 重复推理守卫缓冲，再交给思考标签守卫收尾）
	events = append(events, state.ccResponsesDupFlush()...)
	events = append(events, state.ccResponsesEmitSpans(state.textGuard.finish())...)

	// Close a reasoning item that never transitioned to content (reasoning-only
	// or empty completion).
	events = append(events, closeChatReasoningItem(state)...)
	events = append(events, synthesizeChatReasoningFallbackMessage(state)...)

	if state.MessageItemID != "" {
		if state.TextPartOpen {
			events = append(events, chatToResponsesEvent(state, "response.output_text.done", &ResponsesStreamEvent{
				OutputIndex:  state.MessageIndex,
				ContentIndex: 0,
				Text:         state.Text.String(),
				ItemID:       state.MessageItemID,
			}))
			events = append(events, chatToResponsesEvent(state, "response.content_part.done", &ResponsesStreamEvent{
				OutputIndex:  state.MessageIndex,
				ContentIndex: 0,
				ItemID:       state.MessageItemID,
				Part:         &ResponsesContentPart{Type: "output_text", Text: state.Text.String()},
			}))
		}
		events = append(events, chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
			OutputIndex: state.MessageIndex,
			Item: &ResponsesOutput{
				Type:    "message",
				ID:      state.MessageItemID,
				Role:    "assistant",
				Content: []ResponsesContentPart{{Type: "output_text", Text: state.Text.String()}},
				Status:  "completed",
			},
		}))
	}

	if state.RefusalItemID != "" {
		item := state.refusalItem("completed")
		events = append(events,
			chatToResponsesEvent(state, "response.refusal.done", &ResponsesStreamEvent{
				OutputIndex: state.RefusalIndex, ItemID: item.ID, Refusal: state.Refusal.String(),
			}),
			chatToResponsesEvent(state, "response.content_part.done", &ResponsesStreamEvent{
				OutputIndex: state.RefusalIndex, ItemID: item.ID, Part: &item.Content[0],
			}),
			chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
				OutputIndex: state.RefusalIndex, Item: &item,
			}),
		)
	}

	// Close every function_call item opened during the stream. Codex finalizes a
	// tool call only after function_call_arguments.done + output_item.done for
	// that item; without them the call never completes and the session wedges.
	// Mirrors cc-switch's finalize_tools.
	events = append(events, closeChatToolItems(state)...)

	// 终止事件名必须与 response.status 一致：被 max_tokens 截断的流以
	// response.incomplete 收尾（与 Anthropic→Responses 转换器及原生上游一致），
	// 否则只看事件类型的客户端会把截断当作正常完成。
	eventType := "response.completed"
	status := "completed"
	var incompleteDetails *ResponsesIncompleteDetails
	// FORK-ANCHOR: cc-responses-bridge-stream-content-filter-terminal（二开：content_filter
	// 同样以 response.incomplete + content_filter 收尾；上游 f80c27712 的
	// chatResponsesIncompleteReason 已覆盖 length 与 content_filter，二开 switch 被其取代。）
	if reason := chatResponsesIncompleteReason(state.FinishReason); reason != "" {
		eventType = "response.incomplete"
		status = "incomplete"
		incompleteDetails = &ResponsesIncompleteDetails{Reason: reason}
	}

	state.CompletedSent = true
	events = append(events, chatToResponsesEvent(state, eventType, &ResponsesStreamEvent{
		Response: &ResponsesResponse{
			ID:                state.ResponseID,
			Object:            "response",
			CreatedAt:         state.Created,
			Model:             state.Model,
			Status:            status,
			ServiceTier:       state.ServiceTier,
			Output:            state.chatOutput(),
			Usage:             state.Usage,
			IncompleteDetails: incompleteDetails,
		},
	}))
	return events
}

// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（思考标签片段的 Responses 映射）
// ccResponsesEmitSpans 把思考标签守卫输出的文本片段映射到 Responses 事件：
// thinking 片段写入 reasoning 摘要项，text 片段写入 message 的 output_text。
// thinking 片段在 reasoning 项已封口后只累积进 state.Reasoning（随终止事件下发），
// 不再为已关闭的项发增量；text 片段先关闭 reasoning 项再开 message 项。
func (state *ChatCompletionsToResponsesStreamState) ccResponsesEmitSpans(spans []ccTextSpan) []ResponsesStreamEvent {
	var events []ResponsesStreamEvent
	for _, span := range spans {
		if span.Text == "" {
			continue
		}
		if span.Kind == ccTextSpanThinking {
			state.textGuardDiverted = true
			// FORK-ANCHOR: responses-chat-blank-reasoning-suppress-tagged（二开：
			// 思考标签片段的空白文本同样不打开 reasoning 输出项。）
			events = append(events, state.appendChatReasoningDelta(span.Text)...)
			continue
		}
		events = append(events, closeChatReasoningItem(state)...)
		events = append(events, ensureChatToResponsesMessageItem(state)...)
		events = append(events, ensureChatToResponsesTextPart(state)...)
		_, _ = state.Text.WriteString(span.Text)
		events = append(events, chatToResponsesEvent(state, "response.output_text.delta", &ResponsesStreamEvent{
			OutputIndex:  state.MessageIndex,
			ContentIndex: 0,
			Delta:        span.Text,
			ItemID:       state.MessageItemID,
		}))
	}
	return events
}

// FORK-ANCHOR: cc-responses-bridge-reasoning-dup-guard（二开：流式重复推理守卫
// 的 Responses 出口。只有守卫放行的正文才交给思考标签守卫，再映射成 Responses
// 事件；与 reasoning 完全相同的整段正文在 flush 时丢弃。）
func (state *ChatCompletionsToResponsesStreamState) ccResponsesDupFeed(text string) []ResponsesStreamEvent {
	return ccReasoningDupFeed(&state.dupGuard, text, func(s string) []ResponsesStreamEvent {
		return state.ccResponsesEmitSpans(state.textGuard.feed(s))
	})
}

func (state *ChatCompletionsToResponsesStreamState) ccResponsesDupFlush() []ResponsesStreamEvent {
	return ccReasoningDupFlush(&state.dupGuard, func(s string) []ResponsesStreamEvent {
		return state.ccResponsesEmitSpans(state.textGuard.feed(s))
	})
}

func ensureChatToResponsesCreated(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if state.CreatedSent {
		return nil
	}
	state.CreatedSent = true
	return []ResponsesStreamEvent{chatToResponsesEvent(state, "response.created", &ResponsesStreamEvent{
		Response: &ResponsesResponse{
			ID:          state.ResponseID,
			Object:      "response",
			CreatedAt:   state.Created,
			Model:       state.Model,
			Status:      "in_progress",
			ServiceTier: state.ServiceTier,
			Output:      []ResponsesOutput{},
		},
	})}
}

// ensureChatReasoningItem opens the reasoning output item (output_item.added +
// reasoning_summary_part.added) before the first reasoning delta. Codex renders
// streaming reasoning only when this summary-part lifecycle is present.
func ensureChatReasoningItem(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if state.ReasoningOpen || state.ReasoningDone {
		return nil
	}
	state.ReasoningOpen = true
	state.ReasoningItemID = generateItemID()
	state.ReasoningIndex = state.allocOutputIndex()
	return []ResponsesStreamEvent{
		chatToResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
			OutputIndex: state.ReasoningIndex,
			Item:        &ResponsesOutput{Type: "reasoning", ID: state.ReasoningItemID, Status: "in_progress"},
		}),
		chatToResponsesEvent(state, "response.reasoning_summary_part.added", &ResponsesStreamEvent{
			OutputIndex:  state.ReasoningIndex,
			SummaryIndex: 0,
			ItemID:       state.ReasoningItemID,
			Part:         &ResponsesContentPart{Type: "summary_text"},
		}),
	}
}

// FORK-ANCHOR: responses-chat-blank-reasoning-buffer（二开：空白推理增量先挂起，
// 不打开 reasoning 输出项；真实推理到达时把挂起前缀一并发出，流结束仍只有空白时
// 整项省略，避免 added/done 已发而 completed.output 缺项。）
func (state *ChatCompletionsToResponsesStreamState) appendChatReasoningDelta(delta string) []ResponsesStreamEvent {
	if state.ReasoningOpen || state.ReasoningDone {
		if state.ReasoningPending.Len() > 0 {
			_, _ = state.Reasoning.WriteString(state.ReasoningPending.String())
			state.ReasoningPending.Reset()
		}
		_, _ = state.Reasoning.WriteString(delta)
		if !state.ReasoningOpen {
			return nil
		}
		return []ResponsesStreamEvent{chatToResponsesEvent(state, "response.reasoning_summary_text.delta", &ResponsesStreamEvent{
			OutputIndex:  state.ReasoningIndex,
			SummaryIndex: 0,
			Delta:        delta,
			ItemID:       state.ReasoningItemID,
		})}
	}
	if strings.TrimSpace(delta) == "" {
		_, _ = state.ReasoningPending.WriteString(delta)
		return nil
	}
	events := ensureChatReasoningItem(state)
	text := delta
	if state.ReasoningPending.Len() > 0 {
		text = state.ReasoningPending.String() + delta
		state.ReasoningPending.Reset()
	}
	_, _ = state.Reasoning.WriteString(text)
	events = append(events, chatToResponsesEvent(state, "response.reasoning_summary_text.delta", &ResponsesStreamEvent{
		OutputIndex:  state.ReasoningIndex,
		SummaryIndex: 0,
		Delta:        text,
		ItemID:       state.ReasoningItemID,
	}))
	return events
}

// closeChatReasoningItem emits the reasoning item's terminal events
// (reasoning_summary_text.done + reasoning_summary_part.done + output_item.done).
//
// It also seals the reasoning lifecycle even when no reasoning item was ever
// opened: the Responses contract keeps reasoning items first, so once a message
// or tool-call item has opened, reasoning_content that arrives later must not
// open a new output item after it.
func closeChatReasoningItem(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	state.ReasoningDone = true
	if !state.ReasoningOpen {
		return nil
	}
	state.ReasoningOpen = false
	reasoning := state.Reasoning.String()
	// FORK-ANCHOR: responses-chat-reasoning-seal-snapshot（二开：封口时记录文本
	// 快照，封口后迟到的推理只留在 state.Reasoning，不再进入终止输出。）
	state.ReasoningSealedText = reasoning
	state.ReasoningSealed = true
	return []ResponsesStreamEvent{
		chatToResponsesEvent(state, "response.reasoning_summary_text.done", &ResponsesStreamEvent{
			OutputIndex:  state.ReasoningIndex,
			SummaryIndex: 0,
			Text:         reasoning,
			ItemID:       state.ReasoningItemID,
		}),
		chatToResponsesEvent(state, "response.reasoning_summary_part.done", &ResponsesStreamEvent{
			OutputIndex:  state.ReasoningIndex,
			SummaryIndex: 0,
			ItemID:       state.ReasoningItemID,
			Part:         &ResponsesContentPart{Type: "summary_text", Text: reasoning},
		}),
		chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
			OutputIndex: state.ReasoningIndex,
			Item: &ResponsesOutput{
				Type:    "reasoning",
				ID:      state.ReasoningItemID,
				Status:  "completed",
				Summary: []ResponsesSummary{{Type: "summary_text", Text: reasoning}},
			},
		}),
	}
}

func synthesizeChatReasoningFallbackMessage(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	// FORK-ANCHOR: cc-anthropic-bridge-reasoning-copy-guard（二开：不再把
	// reasoning-only 回复复制成可见正文。思考内容只出现在 reasoning 项里，
	// 与 Messages→Chat 直桥的非流式行为保持一致。上游 f80c27712 给该函数加的
	// refusal / content_filter 守卫随函数体一并保留在二开实现之外——二开直接
	// 返回 nil，任何情况下都不合成可见正文，上游新增条件无需再判。）
	return nil
}

func ensureChatToResponsesMessageItem(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if state.MessageItemID != "" {
		return nil
	}
	state.MessageItemID = generateItemID()
	state.MessageIndex = state.allocOutputIndex()
	return []ResponsesStreamEvent{chatToResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
		OutputIndex: state.MessageIndex,
		Item: &ResponsesOutput{
			Type:    "message",
			ID:      state.MessageItemID,
			Role:    "assistant",
			Status:  "in_progress",
			Content: []ResponsesContentPart{{Type: "output_text"}},
		},
	})}
}

func ensureChatToResponsesTextPart(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if state.TextPartOpen {
		return nil
	}
	state.TextPartOpen = true
	return []ResponsesStreamEvent{chatToResponsesEvent(state, "response.content_part.added", &ResponsesStreamEvent{
		OutputIndex:  state.MessageIndex,
		ContentIndex: 0,
		ItemID:       state.MessageItemID,
		Part:         &ResponsesContentPart{Type: "output_text", Text: ""},
	})}
}

// announceChatToolItem 在类型可判定时发出工具调用的 output_item.added。custom
// 工具的判定依赖名字：名字未到且请求里存在 custom 工具时延迟宣告，避免 added/done
// 的项类型不一致；force 用于流收尾，名字始终未到时按 function_call 兜底。
func announceChatToolItem(
	state *ChatCompletionsToResponsesStreamState,
	idx int,
	stored *ChatToolCall,
	force bool,
) []ResponsesStreamEvent {
	if state.toolAnnounced[idx] {
		return nil
	}
	// FORK-ANCHOR: cc-responses-bridge-tool-call-id-consistent（二开：call_id
	// 在 added/delta/done 中必须一致。真实 id 未到时不宣告，避免先用占位 id
	// 发出 output_item.added、后续又被真实 id 覆盖；收尾时仍为空才生成占位 id。）
	if !force && stored.ID == "" {
		return nil
	}
	if stored.ID == "" {
		stored.ID = generateItemID()
	}
	if !force && stored.Function.Name == "" && (len(state.CustomTools) > 0 || len(state.FunctionTools) > 0 || state.ToolSearchDeclared || len(state.NamespaceTools) > 0) {
		return nil
	}
	state.toolAnnounced[idx] = true
	// FORK-ANCHOR: responses-chat-tool-output-index-on-announce（二开：工具项
	// 首次真正宣告 output_item.added 时才分配 output_index，保证 added 顺序与
	// output_index 递增一致。）
	if _, ok := state.ToolOutputIndex[idx]; !ok {
		state.ToolOutputIndex[idx] = state.allocOutputIndex()
	}
	customName, isCustom := customToolCallName(stored.Function.Name, state.CustomTools, state.FunctionTools, state.NamespaceTools)
	isToolSearch := !isCustom && state.ToolSearchDeclared && stored.Function.Name == toolSearchProxyName
	state.toolIsCustom[idx] = isCustom
	state.toolIsToolSearch[idx] = isToolSearch
	itemType := "function_call"
	if isCustom {
		itemType = "custom_tool_call"
	}
	if isToolSearch {
		itemType = "tool_search_call"
	}
	// namespace 子工具的调用仍按 function_call 生命周期下发，但 added/done 项要
	// 还原为裸子工具名 + namespace 字段（codex 按 namespace+name 路由）。
	itemName, itemNamespace := stored.Function.Name, ""
	if isCustom {
		itemName = customName
	}
	if ns, ok := state.NamespaceTools[stored.Function.Name]; ok && !isToolSearch {
		state.toolNamespace[idx] = ns
		itemName, itemNamespace = ns.Name, ns.Namespace
	}
	events := []ResponsesStreamEvent{chatToResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
		OutputIndex: state.ToolOutputIndex[idx],
		Item: &ResponsesOutput{
			Type:      itemType,
			ID:        state.ToolItemIDs[idx],
			CallID:    stored.ID,
			Name:      itemName,
			Namespace: itemNamespace,
			Status:    "in_progress",
		},
	})}
	// 迟到宣告时补发已累积的参数增量（custom/tool_search 的输入收尾统一下发，不补发）。
	if !isCustom && !isToolSearch && stored.Function.Arguments != "" {
		events = append(events, chatToResponsesEvent(state, "response.function_call_arguments.delta", &ResponsesStreamEvent{
			OutputIndex: state.ToolOutputIndex[idx],
			ItemID:      state.ToolItemIDs[idx],
			Delta:       stored.Function.Arguments,
			CallID:      stored.ID,
			Name:        stored.Function.Name,
		}))
	}
	return events
}

// closeChatToolItems emits function_call_arguments.done + output_item.done for
// every tool call opened during the stream, carrying the full call_id/name/
// arguments so codex can deserialize and execute the call. Mirrors cc-switch's
// finalize_tools.
func closeChatToolItems(state *ChatCompletionsToResponsesStreamState) []ResponsesStreamEvent {
	if len(state.ToolCalls) == 0 {
		return nil
	}
	var events []ResponsesStreamEvent
	for i := 0; i < len(state.ToolCalls); i++ {
		toolCall, ok := state.ToolCalls[i]
		if !ok || toolCall == nil {
			continue
		}
		itemID, opened := state.ToolItemIDs[i]
		if !opened {
			continue
		}
		// 名字始终未到导致尚未宣告的调用，收尾前按最终名字兜底宣告。
		events = append(events, announceChatToolItem(state, i, toolCall, true)...)
		arguments := toolCall.Function.Arguments
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		outputIndex := state.ToolOutputIndex[i]
		if state.toolIsCustom[i] {
			// custom 调用按 custom_tool_call 生命周期收尾：input 在此处一次性下发
			// （流中不产出增量，见 ChatCompletionsChunkToResponsesEvents）。
			input := extractCustomToolCallInput(arguments)
			name, namespace := customNameForStreamTool(state, toolCall.Function.Name), ""
			if ns, ok := state.toolNamespace[i]; ok {
				name, namespace = ns.Name, ns.Namespace
			}
			if input != "" {
				events = append(events, chatToResponsesEvent(state, "response.custom_tool_call_input.delta", &ResponsesStreamEvent{
					OutputIndex: outputIndex,
					ItemID:      itemID,
					Delta:       input,
				}))
			}
			events = append(events,
				chatToResponsesEvent(state, "response.custom_tool_call_input.done", &ResponsesStreamEvent{
					OutputIndex: outputIndex,
					ItemID:      itemID,
					CallID:      toolCall.ID,
					Name:        name,
					Input:       input,
				}),
				chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
					OutputIndex: outputIndex,
					Item: &ResponsesOutput{
						Type:      "custom_tool_call",
						ID:        itemID,
						CallID:    toolCall.ID,
						Name:      name,
						Namespace: namespace,
						Input:     input,
						Status:    "completed",
					},
				}),
			)
			continue
		}
		if state.toolIsToolSearch[i] {
			// tool_search 调用按 tool_search_call 项收尾：codex 从 output_item.done
			// 物化该调用（无参数增量事件），arguments 全量随项下发。
			events = append(events, chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
				OutputIndex: outputIndex,
				Item: &ResponsesOutput{
					Type:      "tool_search_call",
					ID:        itemID,
					CallID:    toolCall.ID,
					Arguments: arguments,
					Status:    "completed",
				},
			}))
			continue
		}
		// namespace 子工具调用在宣告时已记录归属，收尾项同样带还原名与 namespace。
		name, namespace := toolCall.Function.Name, ""
		if ns, ok := state.toolNamespace[i]; ok {
			name, namespace = ns.Name, ns.Namespace
		}
		events = append(events,
			chatToResponsesEvent(state, "response.function_call_arguments.done", &ResponsesStreamEvent{
				OutputIndex: outputIndex,
				ItemID:      itemID,
				CallID:      toolCall.ID,
				Name:        name,
				Arguments:   arguments,
			}),
			chatToResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
				OutputIndex: outputIndex,
				Item: &ResponsesOutput{
					Type:      "function_call",
					ID:        itemID,
					CallID:    toolCall.ID,
					Name:      name,
					Namespace: namespace,
					Arguments: arguments,
					Status:    "completed",
				},
			}),
		)
	}
	return events
}

// FORK-ANCHOR: cc-responses-bridge-chat-output-index-order（二开：终止输出的
// output 数组按已分配的 output_index 排序，保证正文晚于工具调用到达时数组位置
// 与流事件里的 output_index 一致。）
func (state *ChatCompletionsToResponsesStreamState) refusalItem(status string) ResponsesOutput {
	return ResponsesOutput{
		Type:    "message",
		ID:      state.RefusalItemID,
		Role:    "assistant",
		Status:  status,
		Content: []ResponsesContentPart{{Type: "refusal", Refusal: state.Refusal.String()}},
	}
}

func (state *ChatCompletionsToResponsesStreamState) chatOutput() []ResponsesOutput {
	type outputEntry struct {
		outputIndex int
		output      ResponsesOutput
	}
	var entries []outputEntry
	// 只有空白的占位推理不产出 reasoning 项。
	// FORK-ANCHOR: responses-chat-late-reasoning-omit-from-output（二开：只有已以 output_item
	// 流式发出并分配了 output_index 的 reasoning 项才进入 completed.output；从未流式打开的
	// 迟到推理不进入终止输出，避免与流内 output_index 冲突，文本仍保留在 state.Reasoning。）
	if strings.TrimSpace(state.Reasoning.String()) != "" && state.ReasoningItemID != "" {
		// FORK-ANCHOR: responses-chat-completed-reasoning-item-id（二开：completed.output
		// 的 reasoning 项沿用流事件里的 ReasoningItemID，不再重新生成。）
		// FORK-ANCHOR: responses-chat-reasoning-sealed-output（二开：已封口的项用
		// 封口时快照，不把封口后迟到的增量并进终止输出，保证与 done 事件文本一致。）
		reasoningText := state.Reasoning.String()
		if state.ReasoningSealed {
			reasoningText = state.ReasoningSealedText
		}
		entries = append(entries, outputEntry{outputIndex: state.ReasoningIndex, output: ResponsesOutput{
			Type: "reasoning",
			ID:   state.ReasoningItemID,
			Summary: []ResponsesSummary{{
				Type: "summary_text",
				Text: reasoningText,
			}},
		}})
	}
	// 上游 f80c27712：refusal 项按流内顺序排在正文前后；二开 reasoning-copy-guard
	// 之下 MessageItemID 只在真正写出过可见文本时才非空，条件取二开严格版。
	refusalBeforeText := state.RefusalItemID != "" &&
		(state.MessageItemID == "" || state.RefusalIndex < state.MessageIndex)
	if refusalBeforeText {
		entries = append(entries, outputEntry{outputIndex: state.RefusalIndex, output: state.refusalItem("completed")})
	}
	// FORK-ANCHOR: cc-anthropic-bridge-reasoning-copy-guard（二开：只有真正写出
	// 过可见文本时才产出 message 项；reasoning-only 回复不再合成空 message）
	if state.MessageItemID != "" {
		entries = append(entries, outputEntry{outputIndex: state.MessageIndex, output: ResponsesOutput{
			Type: "message",
			ID:   nonEmpty(state.MessageItemID, generateItemID()),
			Role: "assistant",
			Content: []ResponsesContentPart{{
				Type: "output_text",
				Text: state.Text.String(),
			}},
			Status: "completed",
		}})
	}
	if state.RefusalItemID != "" && !refusalBeforeText {
		entries = append(entries, outputEntry{outputIndex: state.RefusalIndex, output: state.refusalItem("completed")})
	}

	for i := 0; i < len(state.ToolCalls); i++ {
		toolCall, ok := state.ToolCalls[i]
		if !ok || toolCall == nil {
			continue
		}
		arguments := toolCall.Function.Arguments
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		// FORK-ANCHOR: responses-chat-completed-tool-item-id（二开：completed.output
		// 的工具项沿用流事件里的 ToolItemIDs，不再重新生成。）
		itemID := nonEmpty(state.ToolItemIDs[i], generateItemID())
		var item ResponsesOutput
		if state.toolIsCustom[i] {
			name, namespace := customNameForStreamTool(state, toolCall.Function.Name), ""
			if ns, ok := state.toolNamespace[i]; ok {
				name, namespace = ns.Name, ns.Namespace
			}
			item = ResponsesOutput{
				Type:      "custom_tool_call",
				ID:        itemID,
				CallID:    toolCall.ID,
				Name:      name,
				Namespace: namespace,
				Input:     extractCustomToolCallInput(arguments),
				Status:    "completed",
			}
		} else if state.toolIsToolSearch[i] {
			item = ResponsesOutput{
				Type:      "tool_search_call",
				ID:        itemID,
				CallID:    toolCall.ID,
				Arguments: arguments,
				Status:    "completed",
			}
		} else {
			name, namespace := toolCall.Function.Name, ""
			if ns, ok := state.toolNamespace[i]; ok {
				name, namespace = ns.Name, ns.Namespace
			}
			item = ResponsesOutput{
				Type:      "function_call",
				ID:        itemID,
				CallID:    toolCall.ID,
				Name:      name,
				Namespace: namespace,
				Arguments: arguments,
				Status:    "completed",
			}
		}
		entries = append(entries, outputEntry{outputIndex: state.ToolOutputIndex[i], output: item})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].outputIndex < entries[j].outputIndex
	})
	outputs := make([]ResponsesOutput, 0, len(entries))
	for _, entry := range entries {
		outputs = append(outputs, entry.output)
	}
	return outputs
}

func chatToResponsesEvent(
	state *ChatCompletionsToResponsesStreamState,
	eventType string,
	template *ResponsesStreamEvent,
) ResponsesStreamEvent {
	seq := state.SequenceNumber
	state.SequenceNumber++
	evt := *template
	evt.Type = eventType
	evt.SequenceNumber = seq
	return evt
}

func rawString(raw json.RawMessage) string {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

func rawNestedString(raw json.RawMessage, key string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	return rawString(obj[key])
}

func bytesTrimSpace(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.TrimSpace(string(raw)))
}

func nonEmpty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
