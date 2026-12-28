package service

// 国产供应商 Anthropic 协议账号的 CC 入站反向路径。
//
// 客户端说 OpenAI Chat Completions、上游是供应商原生 Anthropic 端点
// （api_protocol=anthropic）时的交叉组合：请求 CC→Responses→Anthropic 转换，
// 响应 Anthropic→Responses→CC 转换。转换链与 Anthropic 平台的
// gateway_forward_as_chat_completions.go 完全一致（复用同一组 apicompat
// 状态机），仅上游发送/错误处理对齐 OpenAI 网关语义。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// forwardChatCompletionsViaNativeAnthropic serves OpenAI /v1/chat/completions
// clients through a CN provider's native Anthropic endpoint.
//
// Conversion chain:
//
//	Request:  Chat Completions → Responses → Anthropic (chained)
//	Response: Anthropic events → Responses events → CC chunks (chained state machines)
func (s *OpenAIGatewayService) forwardChatCompletionsViaNativeAnthropic(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()
	SetActualOpenAIUpstreamEndpoint(c, "/v1/messages")
	if diagnosticRequestedReasoningEffortFromContext(ctx) == nil {
		ctx = WithRawRequestedReasoningEffort(ctx, body)
	}

	// 1. Parse Chat Completions request
	var ccReq apicompat.ChatCompletionsRequest
	if err := parseChatRequestForBridge(body, account.Platform, &ccReq); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
		return nil, fmt.Errorf("parse chat completions request: %w", err)
	}
	originalModel := ccReq.Model
	if strings.TrimSpace(originalModel) == "" {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := ccReq.Stream

	// 2. Resolve the mapped model before model-specific conversion.
	// FORK-ANCHOR: cm-low-model-resolve-before-convert-native（二开：模型解析提前到
	// chatCompletionsToResponses 之前并写回 ccReq.Model，采样参数门控与 effort 校验
	// 按映射后的上游模型名判定，与 C→R 路径 openai_gateway_chat_completions.go 口径统一）
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateClaude55Request(body, upstreamModel); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	ccReq.Model = upstreamModel

	// 3. Convert CC → Responses → Anthropic (chained conversion)
	responsesReq, err := chatCompletionsToResponses(s.cfg, &ccReq)
	if err != nil {
		if !writeChatInputAudioValidationError(c, err) {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Failed to convert request")
		}
		return nil, fmt.Errorf("convert chat completions to responses: %w", err)
	}
	responsesReq.Model = upstreamModel
	// FORK-ANCHOR: rm-low-previous-response-id-dropped-warn（二开：转换前记录被丢弃的续接 ID）
	warnDroppedPreviousResponseID(account, upstreamModel, responsesReq.PreviousResponseID)
	anthropicReq, err := responsesToAnthropicForAccount(responsesReq, account)
	if err != nil {
		// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
		// 低于 thinking 预算是参数冲突，回 400 说明，不走 failover 换号）
		var conflict *apicompat.AnthropicRequestConflict
		if errors.As(err, &conflict) {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", conflict.Error())
			return nil, err
		}
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("convert responses to anthropic: %w", err)
	}

	// 4. Force upstream streaming（客户端原始终决定响应格式；
	// 上游恒为流式，非流式由缓冲路径组装）。
	anthropicReq.Stream = true
	reqStream := true

	applyChatCompletionsAnthropicAutoCache(account, upstreamModel, body, anthropicReq)

	logger.L().Debug("openai chat_completions: forwarding via native anthropic endpoint",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("client_stream", clientStream),
	)

	anthropicBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}
	anthropicBody = withChatCompletionsMetadataUserID(body, anthropicBody)

	// 与 /v1/messages 直通路径相同的 pre-filter。
	anthropicBody = StripEmptyTextBlocks(anthropicBody)
	anthropicBody = FilterWebSearchHistoryBlocks(anthropicBody, upstreamModel)
	// FORK-ANCHOR: deepseek-anthropic-thinking-repair-responses-cc-native (二开：DeepSeek thinking 模式工具续接历史补位 thinking 块)
	// thinking 模式下 DeepSeek 要求工具续接请求回传历史 thinking 块；缺失时上游
	// 会 400。仅对 DeepSeek 官方账号、thinking 启用时生效，与 /v1/messages 直通一致。
	if shouldRepairDeepSeekAnthropicThinking(account, anthropicBody) {
		anthropicBody = ensureDeepSeekAnthropicThinkingBlocks(anthropicBody)
	}
	// CC 客户端不带 cache_control，且 CC→Responses→Anthropic 转换也不会补断点，
	// 与 Anthropic 平台的 gateway_forward_as_chat_completions.go 一样注入随对话
	// 前进的断点，否则上游每轮只有 cache_read，新增长的内容永远不写缓存。
	anthropicBody = applyResponsesAnthropicCacheBreakpoints(anthropicBody, upstreamModel)
	anthropicBody = enforceCacheControlLimit(anthropicBody)
	if IsCNProvider(account.Platform) {
		anthropicBody, _, err = applyFinalOpenAIReasoningEffortCeiling(ctx, account, anthropicBody, upstreamModel)
		if err != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", err.Error())
			return nil, err
		}
	}

	apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return nil, fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err := s.nativeAnthropicTargetURL(account)
	if err != nil {
		return nil, err
	}

	proxyURL := AccountProxyURLFailClosed(account)

	upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, reqStream)
	upstreamReq, forwardedBody, err := s.buildNativeAnthropicUpstreamRequest(upstreamCtx, c, account, anthropicBody, apiKey, targetURL, body)
	releaseUpstreamCtx()
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}

	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, true)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		safeguardHit := MarkClaudeSafeguardErrorForAccount(c, account, resp.StatusCode, respBody, nil, originalModel, billingModel, upstreamModel)
		if !safeguardHit {
			if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
				return nil, foErr
			}
			MarkOpenAIUpstreamSafetyEvent(c, resp.StatusCode, respBody, resp.Header.Get("x-request-id"))
		}
		// FORK-ANCHOR: cc-native-error-type-by-status（二开：按状态码映射 error.type，不再统一 server_error）
		statusCode := mapUpstreamStatusCode(resp.StatusCode)
		if safeguardHit && isBedrockContentFilterError(resp.StatusCode, respBody) {
			statusCode = http.StatusBadRequest
		}
		writeChatCompletionsError(c, statusCode, chatCompletionsErrorTypeForStatus(resp.StatusCode), upstreamMsg)
		return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
	}

	// Bill the Anthropic effort actually sent upstream (for example xhigh → max).
	reasoningEffort := NormalizeClaudeOutputEffort(gjson.GetBytes(forwardedBody, "output_config.effort").String())
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, forwardedBody, upstreamModel)

	if clientStream {
		return s.handleCCStreamingFromNativeAnthropic(resp, c, originalModel, billingModel, upstreamModel, reasoningEffort, startTime,
			ccNativeStreamOptions{IncludeUsage: ccReq.StreamOptions != nil && ccReq.StreamOptions.IncludeUsage})
	}
	return s.handleCCBufferedFromNativeAnthropic(resp, c, originalModel, billingModel, upstreamModel, reasoningEffort, startTime)
}

// handleCCBufferedFromNativeAnthropic reads Anthropic SSE events, assembles the
// full response, then converts Anthropic → Responses → Chat Completions.
func (s *OpenAIGatewayService) handleCCBufferedFromNativeAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	var finalResp *apicompat.AnthropicResponse
	var usage ClaudeUsage
	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：缓冲组装的工具参数种子与 delta 状态）
	toolInputs := make(map[int]*anthropicBufferedToolInputs)

	// 读间隔上限：上游挂住 SSE 时中止组装（缓冲路径尚未提交响应头，可回 502）。
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
	streamStatus := &anthropicCompatStream{body: resp.Body}
	defer pump.stop()

	logReadErr := func(err error) {
		if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("openai cc via native anthropic buffered: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	onIdle := func() (*OpenAIForwardResult, error) {
		_ = resp.Body.Close()
		logger.L().Warn("openai cc via native anthropic buffered: data interval timeout",
			zap.String("request_id", requestID),
			zap.Duration("interval", streamInterval),
		)
		writeChatCompletionsError(c, http.StatusBadGateway, "server_error", "Upstream stream data interval timeout")
		return nil, fmt.Errorf("stream data interval timeout")
	}

	// FORK-ANCHOR: anthropic-native-sse-frame-reader（按完整帧读取，兼容缺
	// event 行、多行 data、event 与 data 之间夹注释/id 行的上游）
	frameReader := newAnthropicSSEFrameReader(pump)
	for {
		eventName, payload, rerr := frameReader.next()
		if rerr != nil {
			if errors.Is(rerr, errAnthropicNativeStreamIdle) {
				return onIdle()
			}
			logReadErr(rerr)
			streamStatus.readErr = rerr
			break
		}
		if payload == "" {
			continue
		}
		// FORK-ANCHOR: cc-native-sse-frame-event-name（二开：data:[DONE] 视为正常终止；payload 缺 type 时用 event 名回填）
		if isAnthropicNativeDoneSentinel(payload) {
			streamStatus.markTerminal()
			break
		}

		var event apicompat.AnthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		if event.Type == "" {
			event.Type = eventName
		}

		MarkNativeAnthropicRefusalOrSafety(c, "", []byte(payload), &usage, originalModel, billingModel, upstreamModel)
		streamStatus.observe(&event, payload)
		if streamStatus.upstreamErrType != "" {
			if !MarkClaudeSafeguardErrorForModels(c, "", http.StatusOK, []byte(streamStatus.upstreamErrPayload), &usage, originalModel, billingModel, upstreamModel) {
				MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, []byte(streamStatus.upstreamErrPayload), requestID)
			}
			break
		}

		if event.Type == "message_start" && event.Message != nil {
			finalResp = event.Message
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}
		if event.Type == "message_delta" {
			if event.Usage != nil {
				mergeAnthropicUsage(&usage, *event.Usage)
			}
			if event.Delta != nil && event.Delta.StopReason != "" && finalResp != nil {
				finalResp.StopReason = apicompat.AnthropicStopReasonPtr(event.Delta.StopReason)
			}
		}
		if event.Type == "content_block_start" && event.ContentBlock != nil && finalResp != nil {
			finalResp.Content = append(finalResp.Content, *event.ContentBlock)
			// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：记录 content_block_start 内联工具参数种子）
			if event.ContentBlock.Type == "tool_use" {
				idx := len(finalResp.Content) - 1
				toolInputs[idx] = &anthropicBufferedToolInputs{seed: event.ContentBlock.Input}
			}
		}
		if event.Type == "content_block_delta" && event.Delta != nil && finalResp != nil {
			// FORK-ANCHOR: cc-anthropic-buffered-signature-delta (二开：CC 缓冲路径补齐 signature_delta，与 responses 路径一致)
			applyAnthropicBufferedContentDelta(finalResp, toolInputs, &event)
		}
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		statusCode, errType := http.StatusBadGateway, "server_error"
		if streamStatus.upstreamErrPayload != "" && (GetOpsCyberPolicy(c) != nil || GetOpsOpenAISafety(c) != nil) {
			statusCode, errType = http.StatusBadRequest, "invalid_request_error"
		}
		writeChatCompletionsError(c, statusCode, errType, failure.message)
		return &OpenAIForwardResult{
			RequestID: requestID, UpstreamHeaders: resp.Header, Usage: claudeUsageToOpenAIUsage(&usage),
			Model: originalModel, BillingModel: billingModel, UpstreamModel: upstreamModel,
			UpstreamEndpoint: "/v1/messages", ReasoningEffort: reasoningEffort, Duration: time.Since(startTime),
		}, failure.err
	}

	if finalResp == nil {
		writeChatCompletionsError(c, http.StatusBadGateway, "server_error", "Upstream stream ended without a response")
		return nil, fmt.Errorf("upstream stream ended without response")
	}

	normalizeAnthropicEventUsageForResponses(&apicompat.AnthropicStreamEvent{Message: finalResp}, usage)
	UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)

	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：写回前把工具参数结算成合法 JSON）
	finalizeAnthropicBufferedToolInputs(finalResp, toolInputs)

	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	ccResp := apicompat.ResponsesToChatCompletions(responsesResp, originalModel)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须是 application/json（上游被强制流式，透传头会污染）。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if respBytes, err := json.Marshal(ccResp); err == nil {
		respBytes = reverseToolNamesIfPresent(c, respBytes)
		c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
	} else {
		c.JSON(http.StatusOK, ccResp)
	}

	return &OpenAIForwardResult{
		RequestID:        requestID,
		UpstreamHeaders:  resp.Header,
		Usage:            claudeUsageToOpenAIUsage(&usage),
		Model:            originalModel,
		BillingModel:     billingModel,
		UpstreamModel:    upstreamModel,
		UpstreamEndpoint: "/v1/messages",
		ReasoningEffort:  reasoningEffort,
		Stream:           false,
		Duration:         time.Since(startTime),
	}, nil
}

// FORK-ANCHOR: cc-native-include-usage-from-client（二开：usage-only 块只在客户端显式 stream_options.include_usage 时下发）
// ccNativeStreamOptions 描述客户端显式声明的 Chat Completions 流式选项。
type ccNativeStreamOptions struct {
	IncludeUsage bool
}

// handleCCStreamingFromNativeAnthropic reads Anthropic SSE events, converts each
// to Responses events, then to Chat Completions chunks, and writes them.
func (s *OpenAIGatewayService) handleCCStreamingFromNativeAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
	opts ...ccNativeStreamOptions,
) (*OpenAIForwardResult, error) {
	var includeUsage bool
	if len(opts) > 0 {
		includeUsage = opts[0].IncludeUsage
	}
	requestID := resp.Header.Get("x-request-id")

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)

	anthState := apicompat.NewAnthropicEventToResponsesState()
	anthState.Model = originalModel
	ccState := apicompat.NewResponsesEventToChatState()
	ccState.Model = originalModel
	// FORK-ANCHOR: cc-native-include-usage-from-client（二开：usage-only 块要求客户端显式请求且上游确实报过 usage）
	ccState.IncludeUsage = false
	sawUsageObject := false
	refreshIncludeUsage := func() {
		ccState.IncludeUsage = includeUsage && sawUsageObject
	}

	var usage ClaudeUsage
	var firstTokenMs *int
	firstChunk := true
	clientDisconnected := false
	// FORK-ANCHOR: cm-low-late-usage-replay-native（二开：终态事件时刻的计费值快照；
	// 尾窗口内迟到合并的 usage 与快照不一致时，[DONE] 前补发 usage-only chunk，
	// 保证客户端可见 usage 与计费一致）
	var lateUsageTerminalSnapshot *ClaudeUsage

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	resultWithUsage := func() *OpenAIForwardResult {
		return &OpenAIForwardResult{
			RequestID:        requestID,
			UpstreamHeaders:  resp.Header,
			Usage:            claudeUsageToOpenAIUsage(&usage),
			Model:            originalModel,
			BillingModel:     billingModel,
			UpstreamModel:    upstreamModel,
			UpstreamEndpoint: "/v1/messages",
			ReasoningEffort:  reasoningEffort,
			Stream:           true,
			Duration:         time.Since(startTime),
			FirstTokenMs:     firstTokenMs,
			ClientDisconnect: clientDisconnected,
		}
	}

	// 读间隔上限：上游挂住 SSE（不发数据也不断连）时结束排水。上游 ctx 为
	// WithoutCancel 且 http.Client 无整体 Timeout，无此界限则客户端断开后
	// scanner.Scan() 永久阻塞（见 anthropic native pump 文件注释）。
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
	streamStatus := &anthropicCompatStream{body: resp.Body}
	defer pump.stop()

	logReadErr := func(err error) {
		if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("openai cc via native anthropic stream: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	// onIdle 关闭上游连接（解除阻塞的读、归还连接池位），并按已累计 usage
	// 返回——与 messages 主路径 "stream usage incomplete after timeout" 同语义。
	onIdle := func() (*OpenAIForwardResult, error) {
		_ = resp.Body.Close()
		if !clientDisconnected {
			logger.L().Warn("openai cc via native anthropic stream: data interval timeout",
				zap.String("request_id", requestID),
				zap.Duration("interval", streamInterval),
			)
		}
		return resultWithUsage(), fmt.Errorf("stream data interval timeout")
	}

	writeChunk := func(chunk apicompat.ChatCompletionsChunk) bool {
		if clientDisconnected {
			return false // 已断开：不再写客户端，只排水上游累计 usage
		}
		sse, err := apicompat.ChatChunkToSSE(chunk)
		if err != nil {
			return false
		}
		out := reverseToolNamesIfPresentString(c, sse)
		if _, err := fmt.Fprint(c.Writer, out); err != nil {
			clientDisconnected = true
			return false
		}
		return false
	}

	processAnthropicEvent := func(event *apicompat.AnthropicStreamEvent) bool {
		// FORK-ANCHOR: native-anthropic-ping-forward（二开：把上游 ping 转发为 SSE 注释保活；
		// 吸收上游 0.2.32 ca0a0e7b8：首 token 判定同样排除 ping，两处口径一致）
		// Keep the transport heartbeat alive: the upstream ping carries no model
		// output, so forward it as an SSE comment and flush it right away, before
		// it can be mistaken for the first token (same contract as the chat
		// completions bridge, #7854).
		if event.Type == "ping" {
			if _, err := fmt.Fprint(c.Writer, ": ping\n\n"); err != nil {
				return true
			}
			c.Writer.Flush()
			return false
		}
		if firstChunk && event.Type != "ping" {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}

		// usage 恒累计（含客户端断开后的排水阶段，payg 上游照常计费）。
		if event.Type == "message_delta" && event.Usage != nil {
			mergeAnthropicUsage(&usage, *event.Usage)
		}
		if event.Type == "message_start" && event.Message != nil {
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}

		// Keep the outward Responses/Chat usage on the same normalized buckets used
		// for billing, including converter handlers that consume event usage.
		syncAnthropicResponsesUsage(anthState, usage)
		normalizeAnthropicEventUsageForResponses(event, usage)

		// 客户端已断开：跳过转换与写出，继续读上游直到流结束（usage 完整、
		// 连接及时归还），不再提前 return。
		if clientDisconnected {
			return false
		}

		completedBefore := anthState.CompletedSent
		responsesEvents := apicompat.AnthropicEventToResponsesEvents(event, anthState)
		// FORK-ANCHOR: cm-low-late-usage-replay-native（二开：终态事件首次发出时记下客户端
		// 可见的计费值；此后迟到合并的 usage 不再下发客户端，收尾时比对补发）
		if !completedBefore && anthState.CompletedSent && lateUsageTerminalSnapshot == nil {
			snapshot := usage
			lateUsageTerminalSnapshot = &snapshot
		}
		for _, resEvt := range responsesEvents {
			ccChunks := apicompat.ResponsesEventToChatChunks(&resEvt, ccState)
			for _, chunk := range ccChunks {
				writeChunk(chunk)
			}
		}
		if len(responsesEvents) > 0 {
			c.Writer.Flush()
		}
		return false
	}

	// FORK-ANCHOR: anthropic-native-sse-frame-reader
	frameReader := newAnthropicSSEFrameReader(pump)
	for {
		eventName, payload, rerr := frameReader.next()
		if rerr != nil {
			if errors.Is(rerr, errAnthropicNativeStreamIdle) {
				return onIdle()
			}
			// EOF / 读错误：当前帧已处理完，流终止进入 finalize。
			logReadErr(rerr)
			streamStatus.readErr = rerr
			break
		}
		if payload == "" {
			continue
		}
		// FORK-ANCHOR: cc-native-sse-frame-event-name（二开：data:[DONE] 视为正常终止；payload 缺 type 时用 event 名回填）
		if isAnthropicNativeDoneSentinel(payload) {
			streamStatus.markTerminal()
			break
		}

		var event apicompat.AnthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		if event.Type == "" {
			event.Type = eventName
		}

		MarkNativeAnthropicRefusalOrSafety(c, "", []byte(payload), &usage, originalModel, billingModel, upstreamModel)
		streamStatus.observe(&event, payload)
		if streamStatus.upstreamErrType != "" {
			if !MarkClaudeSafeguardErrorForModels(c, "", http.StatusOK, []byte(streamStatus.upstreamErrPayload), &usage, originalModel, billingModel, upstreamModel) {
				MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, []byte(streamStatus.upstreamErrPayload), requestID)
			}
			break
		}
		// FORK-ANCHOR: cc-native-include-usage-from-client（二开：记录上游是否真的报过 usage 对象，usage-only 块需同时满足客户端显式请求）
		if anthropicChatStreamHasUsage(&event, payload) {
			sawUsageObject = true
		}
		refreshIncludeUsage()

		if processAnthropicEvent(&event) {
			return resultWithUsage(), nil
		}
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		if !clientDisconnected {
			writeAnthropicCompatCCStreamFailure(c, failure)
		}
		return resultWithUsage(), failure.err
	}

	if clientDisconnected {
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		return resultWithUsage(), nil
	}
	// FORK-ANCHOR: cc-empty-upstream-stream-failure（二开：上游 200 空流不再按成功写出
	// 空 finish + [DONE]；没有任何模型事件时按流失败返回错误并写协议内错误帧）
	if !streamStatus.sawMessageStart && firstChunk {
		failure := &anthropicCompatStreamFailure{
			err:     errors.New("stream usage incomplete: empty upstream stream"),
			errType: "empty_response",
			message: "Upstream completed without any model output",
		}
		writeAnthropicCompatCCStreamFailure(c, failure)
		return resultWithUsage(), failure.err
	}

	// Finalize only after the upstream has supplied a terminal event.
	finalResEvents := apicompat.FinalizeAnthropicResponsesStream(anthState)
	for _, resEvt := range finalResEvents {
		ccChunks := apicompat.ResponsesEventToChatChunks(&resEvt, ccState)
		for _, chunk := range ccChunks {
			writeChunk(chunk) //nolint:errcheck
		}
	}
	finalCCChunks := apicompat.FinalizeResponsesChatStream(ccState)
	for _, chunk := range finalCCChunks {
		writeChunk(chunk) //nolint:errcheck
	}

	// FORK-ANCHOR: cm-low-late-usage-replay-native（二开：终态后迟到 usage 只进了计费；
	// 客户端显式请求 include_usage 且计费值与终态已发值不一致时，[DONE] 前补发
	// usage-only chunk（choices:[]），形态与 finalize 的 usage 块一致）
	if !clientDisconnected && lateUsageTerminalSnapshot != nil && ccState.IncludeUsage && ccState.Usage != nil &&
		claudeUsageBillingBucketsChanged(*lateUsageTerminalSnapshot, usage) {
		writeChunk(apicompat.ChatCompletionsChunk{
			ID:          ccState.ID,
			Object:      "chat.completion.chunk",
			Created:     ccState.Created,
			Model:       ccState.Model,
			ServiceTier: ccState.ServiceTier,
			Choices:     []apicompat.ChatChunkChoice{},
			Usage:       claudeUsageToLateChatUsage(&usage),
		})
		c.Writer.Flush()
	}

	if !clientDisconnected {
		fmt.Fprint(c.Writer, "data: [DONE]\n\n") //nolint:errcheck
		c.Writer.Flush()
	}

	UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
	return resultWithUsage(), nil
}

// FORK-ANCHOR: cc-native-error-type-by-status（二开：原生 Anthropic 上游 4xx 按状态码映射 OpenAI error.type，不再统一 server_error）
func chatCompletionsErrorTypeForStatus(statusCode int) string {
	switch mapUpstreamStatusCode(statusCode) {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "server_error"
	}
}
