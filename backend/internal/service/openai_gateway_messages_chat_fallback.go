package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// forwardAnthropicViaRawChatCompletions serves /v1/messages clients through
// an OpenAI-compatible upstream that only supports /v1/chat/completions.
//
// Conversion chain (direct, no Responses intermediary):
//
//	Request:  Anthropic Messages → Chat Completions (AnthropicToChatCompletionsRequest)
//	Response: CC chunk/response → Anthropic events/response (direct bridge)
//
// This is the /v1/messages counterpart of forwardResponsesViaRawChatCompletions
// (which serves /v1/responses clients). Unlike the Responses path, the direct
// bridge skips the Responses API intermediate representation entirely — every
// streaming token runs through a single state machine instead of two.
func (s *OpenAIGatewayService) forwardAnthropicViaRawChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()
	if IsCNProvider(account.Platform) {
		policyBody, _, policyErr := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, body)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
			}
			return nil, policyErr
		}
		body = policyBody
	}

	// 1. Parse Anthropic request
	var anthropicReq apicompat.AnthropicRequest
	if err := json.Unmarshal(body, &anthropicReq); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
		return nil, fmt.Errorf("parse anthropic request: %w", err)
	}
	originalModel := anthropicReq.Model
	if strings.TrimSpace(originalModel) == "" {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	applyOpenAICompatModelNormalization(&anthropicReq)
	clientStream := anthropicReq.Stream

	// 2. Anthropic → Chat Completions (direct, no Responses intermediary)
	chatReq, err := apicompat.AnthropicToChatCompletionsRequestWithMinOutputTokens(
		&anthropicReq,
		configuredMinOutputTokens(s.cfg),
	)
	if err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("convert anthropic to chat completions: %w", err)
	}

	billingModel := resolveOpenAIForwardModel(account, anthropicReq.Model, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateGPT61RawEffort(body, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if openai.RequiresResponsesForToolCalls(upstreamModel) && len(anthropicReq.Tools) > 0 {
		err := fmt.Errorf("%s requires Responses for tool calls; this account only supports Chat Completions", normalizeKnownOpenAICodexModel(upstreamModel))
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	chatReq.Model = upstreamModel
	if openai.IsGPT61SolModelSpelling(upstreamModel) || openai.GPT62ModelID(upstreamModel) != "" || openai.GPT63ModelID(upstreamModel) != "" {
		chatReq.Temperature = nil
		chatReq.TopP = nil
	}
	chatReq.ReasoningEffort = openAICompatAnthropicReasoningEffort(&anthropicReq, upstreamModel, chatReq.ReasoningEffort)
	chatReq.Stream = clientStream
	if clientStream {
		chatReq.StreamOptions = &apicompat.ChatStreamOptions{IncludeUsage: true}
	}

	// FORK-ANCHOR: deepseek-3351-noop-finalize（2026-11-17：仅账号3351/deepseek-flash及已确认别名试点，范围见deepseek_noop_finalizer.go，扩大须另行确认）
	finalizeNoop := shouldFinalizeDeepSeekNoop(account.ID, originalModel, anthropicReq.Messages)
	c.Set(deepseekNoopFinalizerContextKey, finalizeNoop)
	if finalizeNoop {
		chatReq.ToolChoice = json.RawMessage(`"none"`)
		logger.L().Info("deepseek noop finalizer: disabled tools for completed loop",
			zap.Int64("account_id", account.ID),
			zap.String("model", originalModel),
		)
	}

	chatBody, err := json.Marshal(chatReq)
	if err != nil {
		return nil, fmt.Errorf("marshal chat completions request: %w", err)
	}
	if !IsCNProvider(account.Platform) {
		if normalizedBody, normalized := NormalizeGLMOpenAIReasoningEffort(chatBody, upstreamModel); normalized {
			chatBody = normalizedBody
		}
	}
	if account.Platform == PlatformOpenAI || IsCNProvider(account.Platform) {
		policyBody, changed, policyErr := applyMessagesConvertedReasoningEffortPolicy(ctx, account, chatBody, upstreamModel)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
			} else {
				writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", policyErr.Error())
			}
			return nil, policyErr
		}
		if changed {
			chatBody = policyBody
		}
	}
	if IsCNProvider(account.Platform) {
		// 策略可能改写 effort，CN provider 需再归一化一次。
		if normalizedBody, normalized := NormalizeGLMOpenAIReasoningEffort(chatBody, upstreamModel); normalized {
			chatBody = normalizedBody
		}
	}
	if err := validateGPT61CompatRequest(chatBody, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	// Provider normalization and policy caps can both change the converted effort.
	// Use the final outbound value for usage logs and billing.
	reasoningEffort := extractOpenAIReasoningEffortFromBody(chatBody, upstreamModel, billingModel, originalModel)
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, chatBody, upstreamModel)
	// Unlike forwardResponsesViaRawChatCompletions, applyOpenAIFastPolicyToBody
	// is intentionally skipped: Anthropic Messages bodies carry no OpenAI
	// service_tier, so the converted Chat Completions body never contains one
	// and the policy would always be a no-op on this path.

	// Ollama Cloud → DeepSeek 出站（chatReq.Model 已是模型映射后的 upstreamModel）：
	// 与 raw 路径同序——先归一化 request（历史 assistant 消息
	// reasoning_content → reasoning）、再 clamp max_tokens（>65535 → 65535）。
	// 官方 DeepSeek/glm 等未命中时字节级透传。
	chatBody = applyRawChatCompletionsReasoningCompatRequest(account, upstreamModel, chatBody)
	chatBody = clampOllamaCloudUpstreamMaxTokens(account, chatBody)
	// Keep the final outbound tier for usage-time reconciliation, matching
	// forwardResponsesViaRawChatCompletions.
	serviceTier := extractOpenAIServiceTierFromBody(chatBody)

	logger.L().Debug("openai messages: forwarding via raw chat completions",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
	)

	// 3. Build and send upstream request via the shared CC pipeline
	apiKey, targetURL, err := s.resolveCCFallbackTarget(account)
	if err != nil {
		return nil, err
	}
	// 发送前记录最终映射模型（端点由 sendCCUpstreamRequest 统一记录），
	// 失败路径的错误日志才能带上真实的 account-mapped model。
	SetOpsUpstreamModel(c, upstreamModel)
	resp, err := s.sendCCUpstreamRequest(ctx, c, account, targetURL, chatBody, clientStream, apiKey, account.GetOpenAIUserAgent(), "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	// 4. Handle error responses
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		// Non-failover error: return Anthropic-formatted error to client via the
		// shared compat handler (passthrough rules, ops recording, cyber_policy).
		return s.handleAnthropicErrorResponse(resp, c, account, billingModel)
	}

	// 5. Convert response
	if clientStream {
		return s.streamChatCompletionsAsAnthropic(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	return s.bufferChatCompletionsAsAnthropic(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
}

// FORK-ANCHOR: messages-cc-empty-completion-guard（二开：/v1/messages→CC 回退链路的上游空正文判定）
//
// 上游返回 200 但整条流没有任何正文 / 工具调用 / 推理内容时，按上游异常处理：本次请求记为
// 错误请求并换号重试。2026-10-10 长空报的 sharellm站-免费（账号 3310）就是这种情况 ——
// 用量表里 input_tokens 有值、output_tokens=0，客户端只见 message_start 后直接结束。
//
// 不复用 openAIChatSilentRefusalDetector.IsSilentRefusal()：那个判据要求整条流里没有 usage，
// 而中转站通常仍会回一个 completion_tokens=0 的 usage 块，会被判成"有 usage"而漏掉。
func newChatStreamEmptyBodyDetector() *openAIChatSilentRefusalDetector {
	// 强制开启：本链路已固定 stream_options.include_usage=true，正常流必有 usage 块，
	// 空正文只可能是上游异常，不需要 detector 自带的 64KB 请求体门控。
	detector := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
	detector.enabled = true
	return detector
}

// chatStreamProducedAssistantOutput 报告上游是否已经产出过可交付给客户端的内容。
// 判据里刻意不含 usage：只有 usage 的流对客户端来说同样是空回复。
func chatStreamProducedAssistantOutput(d *openAIChatSilentRefusalDetector) bool {
	if d == nil {
		return true
	}
	return d.sawContent || d.sawToolCall || d.sawFunctionCall || d.sawReasoning || d.sawError
}

// chatAnthropicResponseHasContent 报告非流式 Anthropic 响应里是否真有可交付内容。
// 不能只看 len(resp.Content)：完全无块的空回复会保留一个 Text 为空串的 text 占位块
// （仅 reasoning 的响应只输出 thinking 块，不再追加空 text 块），所以空回复的 Content 长度是 1 不是 0。
// FORK-ANCHOR: anthropic-chat-bridge-empty-text-only-when-no-blocks-service-comment（二开：同步空 text 占位注释）
func chatAnthropicResponseHasContent(resp *apicompat.AnthropicResponse) bool {
	if resp == nil {
		return false
	}
	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				return true
			}
		case "thinking":
			if strings.TrimSpace(block.Thinking) != "" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func (s *OpenAIGatewayService) bufferChatCompletionsAsAnthropic(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	ccResp, usage, err := s.readCCUpstreamJSONResponse(c, resp, account, upstreamModel, writeAnthropicError)
	if err != nil {
		return nil, err
	}
	// FORK-ANCHOR: deepseek-3351-noop-buffer-response（2026-11-17：仅已命中3351试点的本轮响应禁止工具返回）
	if c.GetBool(deepseekNoopFinalizerContextKey) {
		finalizeDeepSeekNoopResponse(ccResp)
	}
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-service-nonstream（二开：空签名 thinking 块在 apicompat 桥内补合成签名，本层透传）
	anthropicResp := apicompat.ChatCompletionsResponseToAnthropic(ccResp, compositeClientModel(c.Request.Context(), originalModel))
	// FORK-ANCHOR: messages-cc-empty-completion-nonstream（二开：非流式分支，上游 200 但正文为空
	// 同样按上游异常处理并换号；判据见 chatAnthropicResponseHasContent 上方注释）
	if !chatAnthropicResponseHasContent(anthropicResp) {
		return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.JSON(http.StatusOK, anthropicResp)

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

func (s *OpenAIGatewayService) streamChatCompletionsAsAnthropic(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	anthropicState := apicompat.NewChatCompletionsToAnthropicStreamState(compositeClientModel(c.Request.Context(), originalModel))
	clientDisconnected := false

	// FORK-ANCHOR: messages-cc-empty-completion-prebuffer（二开：先确认上游有正文再放行客户端输出，
	// 否则空响应一旦写出响应头就无法换号，客户端只会看到半截空流。见上方 helper 注释）
	emptyBodyDetector := newChatStreamEmptyBodyDetector()
	pendingSSE := make([]string, 0, 16)
	clientOutputStarted := false

	// 与 responses 兄弟不同：客户端断开后仍继续做事件转换（喂 anthropicState），
	// 仅跳过写出，保证 finalize 阶段的 usage 汇总不受断开影响。
	// FORK-ANCHOR: deepseek-3351-noop-stream-response（2026-11-17：仅已命中3351试点的本轮流禁止工具分片）
	finalizeNoop := c.GetBool(deepseekNoopFinalizerContextKey)
	var noopFilter deepseekNoopStreamFilter
	emitChunk := func(chunk *apicompat.ChatCompletionsChunk) {
		if finalizeNoop {
			noopFilter.filter(chunk)
		}
		emptyBodyDetector.ObserveChatChunk(*chunk)
		// CC chunk → Anthropic events (direct, single state machine)
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-service-stream（二开：流式 thinking 块在桥内关闭时补 signature_delta，本层原样写出）
		anthropicEvents := apicompat.ChatCompletionsChunkToAnthropicEvents(chunk, anthropicState)
		if clientDisconnected {
			return
		}
		var batch []string
		for _, aEvt := range anthropicEvents {
			sse, err := apicompat.ResponsesAnthropicEventToSSE(aEvt)
			if err != nil {
				continue
			}
			batch = append(batch, sse)
		}
		if len(batch) == 0 {
			return
		}
		if !clientOutputStarted && !chatStreamProducedAssistantOutput(emptyBodyDetector) {
			pendingSSE = append(pendingSSE, batch...)
			return
		}
		writeStreamHeaders()
		for _, sse := range pendingSSE {
			if _, err := fmt.Fprint(c.Writer, sse); err != nil {
				clientDisconnected = true
				return
			}
		}
		pendingSSE = pendingSSE[:0]
		for _, sse := range batch {
			if _, err := fmt.Fprint(c.Writer, sse); err != nil {
				clientDisconnected = true
				return
			}
		}
		clientOutputStarted = true
		c.Writer.Flush()
	}

	scan := s.scanCCStream(c, resp, account, upstreamModel, "openai messages chat fallback", requestID, startTime, emitChunk)
	usage := scan.Usage

	if scan.Err != nil {
		// FORK-ANCHOR: cc-fallback-stream-chunk-shape-validation（二开：畸形流式 chunk
		// 未输出时走 upstream_stream_invalid_chunk 换号，已输出时保留已写内容并按流错误返回）
		if errors.Is(scan.Err, ErrOpenAIUpstreamStreamInvalidChunk) && !clientOutputStarted && !c.Writer.Written() {
			return nil, newOpenAIRawStreamInvalidChunkFailoverError(c, account, requestID, scan.Err)
		}
		// FORK-ANCHOR: messages-cc-stream-error-failover（二开：HTTP 200 流内 error 且尚无正文时换号，与 responses chat fallback 一致；已写出正文时补发 error 事件）
		var failure *ccStreamUpstreamError
		if errors.As(scan.Err, &failure) {
			if !clientOutputStarted && !c.Writer.Written() {
				// FORK-ANCHOR: messages-fallback-deterministic-stream-error-no-failover（二开：确定性
				// 客户端错误未输出时也不跨账号重放，与 R→C 回退及 C→C 直转一致）
				if !ccStreamErrorIsDeterministic(failure.Payload, failure.Message) {
					return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, failure.Payload, failure.Message, upstreamModel, resp.Header)
				}
			}
			// FORK-ANCHOR: messages-cc-stream-error-after-output-sse（二开：已输出后流内错误写 Anthropic event: error；不写 message_stop，仍按流错误返回）
			// FORK-ANCHOR: ccf-low-after-output-ops-kind（二开：已输出后流内错误的 ops kind 记
			// stream_failed_after_output，与 R→C 回退及直转路径的已提交失败分类一致；未输出时的
			// 确定性错误仍记 http_error）
			opsKind := "http_error"
			if clientOutputStarted || c.Writer.Written() {
				opsKind = openAIStreamFailedAfterOutputKind
			}
			message := s.recordOpenAIStreamUpstreamError(c, account, false, requestID, opsKind, failure.Payload, failure.Message)
			// FORK-ANCHOR: messages-cc-stream-error-after-output-committed（二开：已输出/已写响应后流内错误已由本层告知客户端，标记响应已提交，避免 handler 再追加 generic error 帧）
			MarkResponseCommitted(c)
			if !clientDisconnected {
				writeStreamHeaders()
				if _, writeErr := fmt.Fprint(c.Writer, buildAnthropicStreamErrorSSE("api_error", message)); writeErr == nil {
					c.Writer.Flush()
				}
			}
		}
		// Broken upstream read: skip finalization so no synthetic message_stop
		// masks the truncation, and surface the error to flag usage incomplete
		// (mirrors forwardResponsesViaRawChatCompletions).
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
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  scan.FirstTokenMs,
			ClientDisconnect:              clientDisconnected,
			ImageCountUnmeasured:          true,
		}, fmt.Errorf("stream usage incomplete: %w", scan.Err)
	}

	// Finalize: close open blocks + emit message_delta/message_stop.
	finalEvents := apicompat.FinalizeChatCompletionsAnthropicStream(anthropicState)
	// FORK-ANCHOR: messages-cc-empty-completion-finalize（二开：整条流没有任何正文 → 记错误请求 + 换号）
	if !clientDisconnected && !clientOutputStarted && !chatStreamProducedAssistantOutput(emptyBodyDetector) {
		return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
	}
	if !clientDisconnected {
		if !clientOutputStarted && len(pendingSSE) > 0 {
			writeStreamHeaders()
			for _, sse := range pendingSSE {
				if _, err := fmt.Fprint(c.Writer, sse); err != nil {
					clientDisconnected = true
					break
				}
			}
			pendingSSE = pendingSSE[:0]
			clientOutputStarted = !clientDisconnected
		}
		for _, aEvt := range finalEvents {
			sse, err := apicompat.ResponsesAnthropicEventToSSE(aEvt)
			if err != nil {
				continue
			}
			writeStreamHeaders()
			if _, err := fmt.Fprint(c.Writer, sse); err != nil {
				clientDisconnected = true
				break
			}
		}
		c.Writer.Flush()
	}
	if !scan.SawDone {
		logCCStreamMissingDoneSentinel("openai messages chat fallback", requestID)
	}
	// FORK-ANCHOR: cc-fallback-stream-missing-usage-warn-messages（二开：M→C 流成功收尾但全程无有效 usage 时记 warn，仍按 0 计费）
	if !scan.UsageSeen {
		logCCFallbackMissingUsage(c, account, resp, "openai messages chat fallback: upstream stream missing usage", requestID, upstreamModel)
	}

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
		Stream:                        true,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  scan.FirstTokenMs,
		ClientDisconnect:              clientDisconnected,
		ImageCountUnmeasured:          true,
	}, nil
}
