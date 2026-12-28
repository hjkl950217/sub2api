package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

const OpenAIResponsesToolsUnsupportedReason GatewayFailureReason = "openai_responses_tools_unsupported"

// forwardResponsesViaRawChatCompletions serves /v1/responses clients through an
// upstream that only supports /v1/chat/completions.
func (s *OpenAIGatewayService) forwardResponsesViaRawChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	if diagnosticRequestedReasoningEffortFromContext(ctx) == nil {
		ctx = WithRawRequestedReasoningEffort(ctx, body)
	}
	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(body, &responsesReq); err != nil {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
		return nil, fmt.Errorf("parse responses request: %w", err)
	}
	originalModel := strings.TrimSpace(responsesReq.Model)
	if originalModel == "" {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	// FORK-ANCHOR: rc-previous-response-id-reject（二开：R→C 没有会话状态重放能力，
	// previous_response_id / item_reference 显式拒绝，避免静默丢失上下文）
	if strings.TrimSpace(responsesReq.PreviousResponseID) != "" {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", "previous_response_id is not supported for Chat Completions upstreams; resend the full conversation input")
		return nil, fmt.Errorf("previous_response_id is not supported for chat completions fallback")
	}
	if len(responsesReq.Input) > 0 && gjson.GetBytes(responsesReq.Input, `#(type=="item_reference")`).Exists() {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", "item_reference is not supported for Chat Completions upstreams; resend the full conversation input")
		return nil, fmt.Errorf("item_reference is not supported for chat completions fallback")
	}

	clientStream := responsesReq.Stream
	// custom 工具（如 codex 的 exec）降级为 function 工具转发，回程需按名字还原为
	// custom_tool_call 项，先记下名字集合；tool_search 工具同理，回程还原为
	// tool_search_call 项；namespace 子工具（如 MCP 工具）摊平转发，回程按映射还原
	// 为带 namespace 字段的 function_call 项。
	effectiveTools, err := apicompat.EffectiveResponsesTools(&responsesReq)
	if err != nil {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("resolve responses tools: %w", err)
	}
	billingModel := resolveOpenAIForwardModel(account, originalModel, "")
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, body); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			writeOpenAIReasoningEffortPolicyDeniedResponse(c, policyErr)
		}
		return nil, policyErr
	} else if changed {
		body = cappedBody
		if responsesReq.Reasoning != nil {
			responsesReq.Reasoning.Effort = gjson.GetBytes(body, "reasoning.effort").String()
		}
	}
	if err := validateGPT61SolCompatRequest(body, upstreamModel); err != nil {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if openai.RequiresResponsesForToolCalls(upstreamModel) && len(effectiveTools) > 0 {
		err := fmt.Errorf("%s requires Responses for tool calls; this account only supports Chat Completions", normalizeKnownOpenAICodexModel(upstreamModel))
		// A managed gateway can select another account. Do not commit an error or
		// attempt a lossy Chat conversion before the existing failover loop runs.
		// Direct/single-account callers have no selector and keep their JSON 400.
		// FORK-ANCHOR: model-requires-responses-failover-fallback
		if s.accountRepo != nil {
			return nil, &UpstreamFailoverError{
				StatusCode:        http.StatusBadRequest,
				Stage:             GatewayFailureStageRequestCompatibility,
				Scope:             GatewayFailureScopeRequest,
				Reason:            OpenAIResponsesToolsUnsupportedReason,
				NextAccountAction: NextAccountRetry,
				ClientStatusCode:  http.StatusBadRequest,
				ClientMessage:     err.Error(),
			}
		}
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	customTools := apicompat.CustomToolNames(effectiveTools)
	functionTools := apicompat.FunctionToolNames(effectiveTools)
	toolSearch := apicompat.HasToolSearchTool(effectiveTools)
	namespaceTools := apicompat.NamespaceToolNames(effectiveTools)

	// 自愈回写：历史里带明文 summary 的 reasoning item 刷新进缓存，覆盖 Redis
	// 被 flush / 跨实例漂移后同 id 的 encrypted-only 副本无法再取明文的情况。
	s.recacheReasoningItemsFromInput(responsesReq.Input)

	chatReq, err := apicompat.ResponsesToChatCompletionsRequestWithOptions(&responsesReq, &apicompat.ResponsesToChatOptions{
		ReasoningContentByID: s.reasoningContentByID,
	})
	if err != nil {
		writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("convert responses to chat completions: %w", err)
	}

	chatReq.Model = upstreamModel
	// FORK-ANCHOR: rc-sampling-params-gate（二开：与 C→R / M→C 口径一致，推理模型默认清理
	// temperature/top_p，仅 GPT-6 Sol/Luna 且 effort=none 时允许保留）
	effortForSampling := ""
	if chatReq.ReasoningEffort != "" {
		effortForSampling = strings.ToLower(strings.TrimSpace(chatReq.ReasoningEffort))
	}
	if !apicompat.ChatSamplingParamsAllowed(upstreamModel, effortForSampling) {
		chatReq.Temperature = nil
		chatReq.TopP = nil
	}
	if clientStream {
		chatReq.StreamOptions = &apicompat.ChatStreamOptions{IncludeUsage: true}
	}

	chatBody, err := json.Marshal(chatReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat completions fallback request: %w", err)
	}
	if IsCNProvider(account.Platform) {
		if normalized, changed := NormalizeGLMOpenAIReasoningEffort(chatBody, upstreamModel); changed {
			chatBody = normalized
		}
		capped, _, policyErr := applyFinalOpenAIReasoningEffortCeiling(ctx, account, chatBody, upstreamModel)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeOpenAIResponsesFallbackError(c, http.StatusForbidden, "permission_error", policyErr.Error())
			}
			return nil, policyErr
		}
		chatBody = capped
	}
	chatBody, err = s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, chatBody)
	if err != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(err, &blocked) {
			writeOpenAIFastPolicyBlockedResponse(c, blocked)
		}
		return nil, err
	}
	// /v1/responses 降级到 raw CC 的出站与 forwardAsRawChatCompletions 共用同一个
	// 独立 Ollama Cloud token 钩子；chatReq.Model 已是模型映射后的 upstreamModel。
	// reasoning 归一化与 raw 路径同序：先归一化 request（历史 assistant 消息的
	// reasoning_content → reasoning）再 clamp max_tokens。
	chatBody = applyRawChatCompletionsReasoningCompatRequest(account, upstreamModel, chatBody)
	chatBody = clampOllamaCloudUpstreamMaxTokens(account, chatBody)
	// Responses configuration_update items do not survive the Chat conversion.
	// Read the serialized effort, retaining the original thinking hint for providers that use it.
	reasoningEffort := extractOpenAIReasoningEffortFromBody(chatBody, upstreamModel, billingModel, originalModel)
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, body, billingModel)
	// Keep the final outbound tier for usage-time reconciliation. A policy
	// filter that removes the field therefore leaves this nil.
	serviceTier := extractOpenAIServiceTierFromBody(chatBody)

	logger.L().Debug("openai responses: forwarding via raw chat completions",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
	)
	SetOpsUpstreamModel(c, upstreamModel)

	// Build and send upstream request via the shared CC pipeline
	apiKey, targetURL, err := s.resolveCCFallbackTarget(account)
	if err != nil {
		return nil, err
	}
	resp, err := s.sendCCUpstreamRequest(ctx, c, account, targetURL, chatBody, clientStream, apiKey, account.GetOpenAIUserAgent(), "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		return s.handleErrorResponse(ctx, resp, c, account, chatBody, billingModel)
	}

	if clientStream {
		return s.streamChatCompletionsAsResponses(c, resp, account, originalModel, customTools, functionTools, toolSearch, namespaceTools, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	return s.bufferChatCompletionsAsResponses(c, resp, account, originalModel, customTools, functionTools, toolSearch, namespaceTools, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
}

func (s *OpenAIGatewayService) bufferChatCompletionsAsResponses(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	customTools map[string]bool,
	functionTools map[string]bool,
	toolSearch bool,
	namespaceTools map[string]apicompat.NamespacedToolName,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	ccResp, usage, err := s.readCCUpstreamJSONResponse(c, resp, account, upstreamModel, writeOpenAIResponsesFallbackError)
	if err != nil {
		return nil, err
	}
	responsesResp := apicompat.ChatCompletionsResponseToResponses(ccResp, originalModel, customTools, functionTools, toolSearch, namespaceTools)
	s.cacheReasoningItemsFromOutput(responsesResp.Output)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.JSON(http.StatusOK, responsesResp)

	return &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		ReasoningEffort:               reasoningEffort,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        false,
		Duration:                      time.Since(startTime),
		ImageCountUnmeasured:          true,
	}, nil
}

func (s *OpenAIGatewayService) streamChatCompletionsAsResponses(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	customTools map[string]bool,
	functionTools map[string]bool,
	toolSearch bool,
	namespaceTools map[string]apicompat.NamespacedToolName,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	state := apicompat.NewChatCompletionsToResponsesStreamState(originalModel)
	state.CustomTools = customTools
	state.FunctionTools = functionTools
	state.ToolSearchDeclared = toolSearch
	state.NamespaceTools = namespaceTools
	clientDisconnected := false
	hasModelOutput := false
	var pendingEvents []apicompat.ResponsesStreamEvent

	writeEvents := func(events []apicompat.ResponsesStreamEvent) {
		if clientDisconnected || len(events) == 0 {
			return
		}
		writeStreamHeaders()
		for _, event := range events {
			sse, err := apicompat.ResponsesEventToSSE(event)
			if err != nil {
				logger.L().Warn("openai responses chat fallback: failed to marshal stream event",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				continue
			}
			if _, err := fmt.Fprint(c.Writer, sse); err != nil {
				clientDisconnected = true
				logger.L().Debug("openai responses chat fallback: client disconnected, continuing to drain upstream for billing",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				return
			}
		}
		c.Writer.Flush()
	}

	scan := s.scanCCStream(c, resp, account, upstreamModel, "openai responses chat fallback", requestID, startTime, func(chunk *apicompat.ChatCompletionsChunk) {
		events := apicompat.ChatCompletionsChunkToResponsesEvents(chunk, state)
		s.cacheReasoningItemsFromEvents(events)
		if !hasModelOutput {
			pendingEvents = append(pendingEvents, events...)
			if !chatChunkStartsResponsesOutput(chunk) {
				return
			}
			hasModelOutput = true
			writeEvents(pendingEvents)
			pendingEvents = nil
			return
		}
		writeEvents(events)
	})

	if scan.Err == nil && !hasModelOutput {
		scan.Err = &ccStreamUpstreamError{Payload: []byte(`{"error":{"code":"EMPTY_RESPONSE","message":"Upstream completed without any model output"}}`), Message: "Upstream completed without any model output"}
	}
	if scan.Err != nil {
		// FORK-ANCHOR: cc-fallback-stream-chunk-shape-validation（二开：畸形流式 chunk
		// 未输出时走 upstream_stream_invalid_chunk 换号，已输出时保留已写内容并按流错误返回）
		if errors.Is(scan.Err, ErrOpenAIUpstreamStreamInvalidChunk) && !hasModelOutput && !c.Writer.Written() {
			return nil, newOpenAIRawStreamInvalidChunkFailoverError(c, account, requestID, scan.Err)
		}
		var failure *ccStreamUpstreamError
		if errors.As(scan.Err, &failure) {
			if !hasModelOutput && !c.Writer.Written() {
				// FORK-ANCHOR: rc-fallback-deterministic-stream-error-no-failover（二开：确定性客户端
				// 错误（invalid_request/content_policy 等）未输出时也不跨账号重放，与 C→C 直转一致）
				if !ccStreamErrorIsDeterministic(failure.Payload, failure.Message) {
					return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, failure.Payload, failure.Message, upstreamModel, resp.Header)
				}
			}
			// FORK-ANCHOR: rc-low-after-output-ops-kind（二开：已输出后流内错误的 ops kind 记
			// stream_failed_after_output，与直转/透传路径的已提交失败分类一致，便于运维区分；
			// 未输出时的确定性错误仍记 http_error）
			opsKind := "http_error"
			if hasModelOutput || c.Writer.Written() {
				opsKind = openAIStreamFailedAfterOutputKind
			}
			s.recordOpenAIStreamUpstreamError(c, account, false, requestID, opsKind, failure.Payload, failure.Message)
			source, _ := sjson.SetBytes(failure.Payload, "sequence_number", state.SequenceNumber)
			failedEvent := buildOpenAIResponseFailedSSE(state.ResponseID, originalModel, state.Created, source, failure.Message)
			// FORK-ANCHOR: responses-cc-stream-error-after-output-committed（二开：已输出/已写响应后
			// 流内错误由本层写 response.failed 并标记响应已提交，避免 handler 再追加第二帧 generic
			// response.failed；与 M→C 的 messages-cc-stream-error-after-output-committed 对齐）
			MarkResponseCommitted(c)
			if !clientDisconnected {
				writeStreamHeaders()
				_, _ = fmt.Fprint(c.Writer, failedEvent)
				c.Writer.Flush()
			}
		}
		return &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         scan.Usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			ReasoningEffort:               reasoningEffort,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  scan.FirstTokenMs,
			ImageCountUnmeasured:          true,
		}, fmt.Errorf("stream usage incomplete: %w", scan.Err)
	}
	if err := state.ValidateToolCallArguments(); err != nil {
		return &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         scan.Usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			ReasoningEffort:               reasoningEffort,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  scan.FirstTokenMs,
			ImageCountUnmeasured:          true,
		}, fmt.Errorf("invalid tool call arguments from upstream: %w", err)
	}

	finalEvents := apicompat.FinalizeChatCompletionsResponsesStream(state)
	s.cacheReasoningItemsFromEvents(finalEvents)
	writeEvents(finalEvents)
	if !clientDisconnected {
		writeStreamHeaders()
		// FORK-ANCHOR: rc10-chat-done-sentinel-kept
		// 保留 Chat 协议的 [DONE] 收尾帧：本路径是把 Chat 上游响应翻译成 Responses 事件
		// 后交给按 Chat 习惯收尾的客户端，Responses 官方以 response.completed 终止，
		// 但依赖 data: [DONE] 判定流结束的客户端在 Responses 协议下大量存在，去掉会让
		// 这类客户端一直等下去。行为不变，仅记录取舍。
		if _, err := fmt.Fprint(c.Writer, "data: [DONE]\n\n"); err != nil {
			clientDisconnected = true
		}
		if !clientDisconnected {
			c.Writer.Flush()
		}
	}
	if !scan.SawDone {
		logCCStreamMissingDoneSentinel("openai responses chat fallback", requestID)
	}
	// FORK-ANCHOR: cc-fallback-stream-missing-usage-warn-responses（二开：R→C 流成功收尾但全程无有效 usage 时记 warn，仍按 0 计费）
	if !scan.UsageSeen {
		logCCFallbackMissingUsage(c, account, resp, "openai responses chat fallback: upstream stream missing usage", requestID, upstreamModel)
	}

	return &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         scan.Usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		ReasoningEffort:               reasoningEffort,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        true,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  scan.FirstTokenMs,
		ImageCountUnmeasured:          true,
	}, nil
}

// FORK-ANCHOR: responses-chat-fallback-reasoning-alias-output（二开：首输出判定
// 与 ChatDelta.reasoningText 对齐，reasoning 别名非空也算模型输出，避免只有
// reasoning 别名的流被判成 EMPTY_RESPONSE。）
// FORK-ANCHOR: responses-chat-fallback-blank-reasoning-not-output（二开：推理按
// strings.TrimSpace 非空才算模型输出，与桥接层空白推理抑制、M→C 静默拒绝判定
// 口径一致；只有空白的推理流不应算作已产出。）
// 范围声明：本判定只服务 R→C 回退的流式首输出与 messages 回退的 FirstTokenMs。
// 非流式（pickChoiceZero 回退首候选、空白推理产项）与 C→A 边界的既有行为不在
// 本次范围内，均已有测试固定。
func chatChunkStartsResponsesOutput(chunk *apicompat.ChatCompletionsChunk) bool {
	if chunk == nil {
		return false
	}
	// FORK-ANCHOR: responses-chat-fallback-first-output-choice-zero（二开：与桥接层
	// 只处理 choice.Index==0 对齐，非 0 候选的正文/推理/工具调用不算模型输出；
	// JSON 缺省 index 解析为 0。）
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		delta := choice.Delta
		// 正文仍按非空字符串判定：空白正文会写出 output_text，不随之收窄。
		// FORK-ANCHOR: responses-chat-fallback-refusal-first-output（二开：0.2.31 新增
		// delta.refusal 流式输出后，refusal-only 流也要算模型输出，否则会被判成
		// EMPTY_RESPONSE 换号；空白 refusal 不算）
		if (delta.Content != nil && *delta.Content != "") ||
			(delta.ReasoningContent != nil && strings.TrimSpace(*delta.ReasoningContent) != "") ||
			(delta.Reasoning != nil && strings.TrimSpace(*delta.Reasoning) != "") ||
			(delta.Refusal != nil && strings.TrimSpace(*delta.Refusal) != "") ||
			len(delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// responsesReasoningCacheTTL 是 reasoning 缓存（按 reasoning item id）的过期时间。
// Codex 会话可能跨多天恢复历史，取 7 天。
const responsesReasoningCacheTTL = 7 * 24 * time.Hour

// reasoningContentByID 按 reasoning item id 回查缓存的 reasoning 全文，供
// Responses→CC 桥接在客户端不回传明文 summary（encrypted-only reasoning
// item）时回注 reasoning_content。任何失败都 fail-open 返回 ""（维持桥接原
// 行为），因为缓存只是优化而非正确性前提。
func (s *OpenAIGatewayService) reasoningContentByID(itemID string) string {
	if s == nil || s.cache == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	content, err := s.cache.GetReasoningContent(ctx, itemID)
	if err != nil {
		return ""
	}
	return content
}

// recacheReasoningItemsFromInput 把请求历史里带明文 summary 的 reasoning item
// 重新写入缓存（best-effort）。Codex 多数时候会原样回传明文 summary，借机
// 刷新 TTL 并自愈 Redis 被 flush / 跨实例漂移造成的缓存缺失。
func (s *OpenAIGatewayService) recacheReasoningItemsFromInput(inputRaw json.RawMessage) {
	if s == nil || s.cache == nil {
		return
	}
	inputRaw = bytes.TrimSpace(inputRaw)
	if len(inputRaw) == 0 || inputRaw[0] != '[' {
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(inputRaw, &items); err != nil {
		return
	}
	for _, raw := range items {
		id, text, ok := apicompat.ExtractResponsesReasoningItem(raw)
		if !ok || id == "" || text == "" {
			continue
		}
		s.setReasoningContent(id, text)
	}
}

// cacheReasoningItemsFromEvents 从 Responses 流事件里提取完成的 reasoning
// item 写入缓存（覆盖一个流中的多个 reasoning item）。
func (s *OpenAIGatewayService) cacheReasoningItemsFromEvents(events []apicompat.ResponsesStreamEvent) {
	for _, event := range events {
		if event.Type != "response.output_item.done" || event.Item == nil {
			continue
		}
		s.cacheReasoningItem(event.Item)
	}
}

// cacheReasoningItemsFromOutput 从非流式 Responses 响应的 output 里提取
// reasoning item 写入缓存。
func (s *OpenAIGatewayService) cacheReasoningItemsFromOutput(output []apicompat.ResponsesOutput) {
	for i := range output {
		s.cacheReasoningItem(&output[i])
	}
}

func (s *OpenAIGatewayService) cacheReasoningItem(item *apicompat.ResponsesOutput) {
	if item == nil || item.Type != "reasoning" || item.ID == "" {
		return
	}
	var parts []string
	for _, sum := range item.Summary {
		if t := strings.TrimSpace(sum.Text); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return
	}
	s.setReasoningContent(item.ID, strings.Join(parts, "\n"))
}

// setReasoningContent 写入缓存，使用 detached ctx：客户端断连后仍在 drain
// 上游流（计费需要），此时的 reasoning 也是后续轮次回注所依赖的，不能随
// 请求 ctx 一起取消。失败仅记日志，不影响转发。
func (s *OpenAIGatewayService) setReasoningContent(itemID, content string) {
	if s == nil || s.cache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.cache.SetReasoningContent(ctx, itemID, content, responsesReasoningCacheTTL); err != nil {
		logger.L().Warn("openai responses chat fallback: cache reasoning content failed",
			zap.Error(err),
			zap.String("item_id", itemID),
		)
	}
}

// deepSeekChatReasoningPlaceholderText 是 Chat Completions 侧 thinking-mode
// 占位明文。必须是单个空格：DeepSeek 拒绝空串，非空即可通过；LiteLLM 同样注入
// 单个空格。
const deepSeekChatReasoningPlaceholderText = " "

// deepSeekChatTemperatureMax 是 DeepSeek 系上游 temperature 的出站钳制上限。
// DeepSeek 官方 API 接受 [0, 2]，但百炼（dashscope）对 ≥ 2 的值回 400
// "'temperature' must be Float"（文案误导，实为越界而非类型），负值同样被拒。
// 钳到 1.99：与 2 的采样行为差异可忽略，换来百炼承载账号不再吃 400。
const deepSeekChatTemperatureMax = 1.99

// clampDeepSeekChatTemperature 把 temperature 钳进 DeepSeek 系上游接受的范围
// [0, deepSeekChatTemperatureMax]。判定与 requiresDeepSeekChatReasoning 同源
// （官方 DeepSeek API / platform=deepseek / OpenCode Zen 的 deepseek-* 模型），
// 不命中的上游原样返回（字节不变）；temperature 缺省或非数字时同样不动。
func clampDeepSeekChatTemperature(account *Account, body []byte) []byte {
	if !requiresDeepSeekChatReasoning(account, body) {
		return body
	}
	temperature := gjson.GetBytes(body, "temperature")
	if temperature.Type != gjson.Number {
		return body
	}
	value := temperature.Float()
	clamped := value
	if value < 0 {
		clamped = 0
	} else if value >= 2 {
		clamped = deepSeekChatTemperatureMax
	}
	if clamped == value {
		return body
	}
	if updated, err := sjson.SetBytes(body, "temperature", clamped); err == nil {
		return updated
	}
	return body
}

// targetsDeepSeekAPIHost 报告该账号实际上游是否是 DeepSeek 官方 API。
// platform=deepseek 直接命中；platform=openai 但 base_url 指向
// api.deepseek.com 的映射账号同样命中（Codex 把 GPT 模型名映射到 DeepSeek
// 时的典型接入方式）。
func targetsDeepSeekAPIHost(account *Account) bool {
	if account == nil {
		return false
	}
	if account.Platform == PlatformDeepseek {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(account.GetOpenAIBaseURL()))
	if err != nil {
		return false
	}
	ds, err := url.Parse(DefaultDeepseekBaseURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), ds.Hostname())
}

// targetsOpenCodeZenUpstream 报告该账号上游是否是官方 OpenCode Zen / Go 网关。
// platform=opencode_go 直接命中；其他平台按 base_url 主机判定，覆盖用 API Key
// 直接把 openai 平台账号指向 opencode.ai 的接入方式。
func targetsOpenCodeZenUpstream(account *Account) bool {
	if account == nil {
		return false
	}
	if account.IsOpenCodeGo() {
		return true
	}
	return isOfficialOpenCodeHost(account.GetOpenAIBaseURL())
}

// isDeepSeekCatalogModel 判定（剥掉 opencode 前缀后的）模型 ID 是否属于
// DeepSeek 系列，例如 deepseek-v4-flash / deepseek-v4.1-flash / deepseek-chat。
func isDeepSeekCatalogModel(model string) bool {
	return strings.HasPrefix(normalizeOpenCodeGoModelID(model), "deepseek")
}

// requiresDeepSeekChatReasoning 报告该 Chat Completions 请求的上游是否按
// DeepSeek thinking mode 语义校验 reasoning_content。
//
// DeepSeek 官方 API 直接命中。OpenCode Zen / Go 是转发型订阅网关：deepseek-*
// 模型由 DeepSeek 实际承载，同一条 400 原文会被一字不差地回吐，所以按
// 「官方 OpenCode 上游 + deepseek-* 模型」补一条判定。
//
// 不放宽成「任意上游的 deepseek-* 模型名」：占位符是写进请求体的额外字段，
// 对没有这条约束的上游属于无谓改写，且可能触发未知字段校验。
func requiresDeepSeekChatReasoning(account *Account, body []byte) bool {
	if targetsDeepSeekAPIHost(account) {
		return true
	}
	if !targetsOpenCodeZenUpstream(account) {
		return false
	}
	return isDeepSeekCatalogModel(gjson.GetBytes(body, "model").String())
}

// ensureDeepSeekChatReasoningPlaceholders 给缺 reasoning_content 的 assistant
// 消息补单个空格占位。DeepSeek thinking mode 要求历史里每条产生过思维的
// assistant 消息都回传该字段，否则 400
// "The `reasoning_content` in the thinking mode must be passed back to the API"。
//
// 桥接会从 summary / 缓存回注真实明文；这里只填仍为空的缺口，不覆盖已有内容。
// 判定见 requiresDeepSeekChatReasoning，不命中的上游原样返回（字节不变）。
func ensureDeepSeekChatReasoningPlaceholders(account *Account, body []byte) []byte {
	if len(body) == 0 || !requiresDeepSeekChatReasoning(account, body) || !gjson.ValidBytes(body) {
		return body
	}
	messages := parseRawJSONView(body).Get("messages")
	if !messages.IsArray() {
		return body
	}
	var edits []jsonObjectStringFieldEdit
	var indexes []int
	idx := 0
	messages.ForEach(func(_, msg gjson.Result) bool {
		i := idx
		idx++
		if strings.TrimSpace(msg.Get("role").String()) != "assistant" {
			return true
		}
		if msg.Get("reasoning_content").String() != "" {
			return true
		}
		edits = append(edits, jsonObjectStringFieldEdit{object: msg, value: deepSeekChatReasoningPlaceholderText})
		indexes = append(indexes, i)
		return true
	})
	if len(edits) == 0 {
		return body
	}
	if updated, ok := setStringFieldInJSONObjects(body, "reasoning_content", edits); ok {
		return updated
	}
	// 无法可靠定位时逐条改写（输出相同，只是每条都复制一次请求体）。
	updated := body
	for _, i := range indexes {
		next, err := sjson.SetBytes(updated, "messages."+strconv.Itoa(i)+".reasoning_content", deepSeekChatReasoningPlaceholderText)
		if err != nil {
			return body
		}
		updated = next
	}
	return updated
}
