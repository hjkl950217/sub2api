package service

// 国产供应商 Anthropic 协议账号的 Responses 入站反向路径。
//
// 客户端说 OpenAI Responses（/v1/responses，Codex 等）、上游是供应商原生
// Anthropic 端点（api_protocol=anthropic）时的交叉组合：请求 Responses→Anthropic
// 单次转换，响应 Anthropic 事件→Responses 事件转换。转换链与 Anthropic 平台的
// gateway_forward_as_responses.go 完全一致（复用同一组 apicompat 状态机），仅上游
// 发送/错误处理对齐 OpenAI 网关语义（模型映射、failover、transport error）。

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

// forwardResponsesViaNativeAnthropic serves OpenAI /v1/responses clients through
// a CN provider's native Anthropic endpoint.
//
// Conversion chain:
//
//	Request:  Responses → Anthropic (single conversion)
//	Response: Anthropic events → Responses events (stream state machine)
func (s *OpenAIGatewayService) forwardResponsesViaNativeAnthropic(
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

	// 1. Lower Codex client-side tools to function tools understood by Anthropic.
	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(body)
	if err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "Failed to adapt request tools")
		return nil, fmt.Errorf("adapt responses client tools: %w", err)
	}

	// 2. Parse Responses request
	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(adaptedBody, &responsesReq); err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
		return nil, fmt.Errorf("parse responses request: %w", err)
	}
	originalModel := responsesReq.Model
	if strings.TrimSpace(originalModel) == "" {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := responsesReq.Stream

	// 3. Convert Responses → Anthropic
	// Resolve the mapped model before choosing its thinking/tool protocol.
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateClaude55Request(body, upstreamModel); err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	responsesReq.Model = upstreamModel
	// FORK-ANCHOR: rm-low-previous-response-id-dropped-warn（二开：转换前记录被丢弃的续接 ID）
	warnDroppedPreviousResponseID(account, upstreamModel, responsesReq.PreviousResponseID)
	anthropicReq, err := responsesToAnthropicForAccount(&responsesReq, account)
	if err != nil {
		// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
		// 低于 thinking 预算是参数冲突，回 400 说明，不走 failover 换号）
		var conflict *apicompat.AnthropicRequestConflict
		if errors.As(err, &conflict) {
			writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", conflict.Error())
			return nil, err
		}
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, fmt.Errorf("convert responses to anthropic: %w", err)
	}

	// 5. Force upstream streaming（客户端原始终决定响应格式；
	// 上游恒为流式，非流式由缓冲路径组装）。
	anthropicReq.Stream = true
	reqStream := true

	logger.L().Debug("openai responses: forwarding via native anthropic endpoint",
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

	// 与 /v1/messages 直通路径相同的 pre-filter。
	anthropicBody = StripEmptyTextBlocks(anthropicBody)
	anthropicBody = FilterWebSearchHistoryBlocks(anthropicBody, upstreamModel)
	// FORK-ANCHOR: deepseek-anthropic-thinking-repair-responses-cc-native (二开：DeepSeek thinking 模式工具续接历史补位 thinking 块)
	// thinking 模式下 DeepSeek 要求工具续接请求回传历史 thinking 块；缺失时上游
	// 会 400。仅对 DeepSeek 官方账号、thinking 启用时生效，与 /v1/messages 直通一致。
	if shouldRepairDeepSeekAnthropicThinking(account, anthropicBody) {
		anthropicBody = ensureDeepSeekAnthropicThinkingBlocks(anthropicBody)
	}
	// Responses 客户端不带 cache_control：补上随对话前进的断点，否则缓存只会在
	// 上游 tools 固定前缀上写一次，后续轮次的新增内容永远不写入缓存。
	anthropicBody = applyResponsesAnthropicCacheBreakpoints(anthropicBody, upstreamModel)
	anthropicBody = enforceCacheControlLimit(anthropicBody)
	if IsCNProvider(account.Platform) {
		anthropicBody, _, err = applyFinalOpenAIReasoningEffortCeiling(ctx, account, anthropicBody, upstreamModel)
		if err != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeResponsesError(c, http.StatusForbidden, "permission_error", err.Error())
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
	// Bill the Anthropic effort actually sent upstream (for example xhigh → max).
	reasoningEffort := NormalizeClaudeOutputEffort(gjson.GetBytes(forwardedBody, "output_config.effort").String())
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, forwardedBody, upstreamModel)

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
		writeResponsesError(c, statusCode, chatCompletionsErrorTypeForStatus(resp.StatusCode), upstreamMsg)
		return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
	}

	if clientStream {
		return s.handleResponsesStreamingFromNativeAnthropic(resp, c, originalModel, billingModel, upstreamModel, reasoningEffort, startTime, clientToolMapping)
	}
	return s.handleResponsesBufferedFromNativeAnthropic(resp, c, originalModel, billingModel, upstreamModel, reasoningEffort, startTime, clientToolMapping)
}

// handleResponsesBufferedFromNativeAnthropic reads Anthropic SSE events, assembles
// the full response, then converts Anthropic → Responses.
func (s *OpenAIGatewayService) handleResponsesBufferedFromNativeAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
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
			logger.L().Warn("openai responses via native anthropic buffered: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	onIdle := func() (*OpenAIForwardResult, error) {
		_ = resp.Body.Close()
		logger.L().Warn("openai responses via native anthropic buffered: data interval timeout",
			zap.String("request_id", requestID),
			zap.Duration("interval", streamInterval),
		)
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Upstream stream data interval timeout")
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
			// FORK-ANCHOR: responses-anthropic-buffered-tool-missing-index（二开：缺 index 的 delta 回退到唯一在开块；有 delta 时 deltas 胜出丢弃种子）
			fallbackIdx := -1
			if event.Index == nil && len(finalResp.Content) == 1 {
				fallbackIdx = 0
			}
			applyAnthropicBufferedInputDelta(finalResp, toolInputs, &event, fallbackIdx)
		}
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		statusCode, errCode := http.StatusBadGateway, "server_error"
		if streamStatus.upstreamErrPayload != "" && (GetOpsCyberPolicy(c) != nil || GetOpsOpenAISafety(c) != nil) {
			statusCode, errCode = http.StatusBadRequest, "invalid_request_error"
		}
		writeResponsesError(c, statusCode, errCode, failure.message)
		return &OpenAIForwardResult{
			RequestID: requestID, UpstreamHeaders: resp.Header, Usage: claudeUsageToOpenAIUsage(&usage),
			Model: originalModel, BillingModel: billingModel, UpstreamModel: upstreamModel,
			UpstreamEndpoint: "/v1/messages", ReasoningEffort: reasoningEffort, Duration: time.Since(startTime),
		}, failure.err
	}

	if finalResp == nil {
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Upstream stream ended without a response")
		return nil, fmt.Errorf("upstream stream ended without response")
	}

	normalizeAnthropicEventUsageForResponses(&apicompat.AnthropicStreamEvent{Message: finalResp}, usage)
	UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)

	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：写回前把工具参数结算成合法 JSON）
	finalizeAnthropicBufferedToolInputs(finalResp, toolInputs)

	if isClaude55SignedThinkingModel(upstreamModel) {
		finalResp.Model = upstreamModel
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	responsesResp.Model = originalModel

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须是 application/json（上游被强制流式，透传头会污染）。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if respBytes, err := json.Marshal(responsesResp); err == nil {
		respBytes = reverseToolNamesIfPresent(c, respBytes)
		respBytes, _, err = apicompat.RestoreResponsesClientToolPayload(respBytes, clientToolMapping)
		if err != nil {
			return nil, fmt.Errorf("restore responses client tools: %w", err)
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
	} else {
		c.JSON(http.StatusOK, responsesResp)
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

// handleResponsesStreamingFromNativeAnthropic reads Anthropic SSE events, converts
// each to Responses SSE events, and writes them to the client.
func (s *OpenAIGatewayService) handleResponsesStreamingFromNativeAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)

	state := apicompat.NewAnthropicEventToResponsesState()
	state.Model = originalModel
	state.PreserveThinkingSignatures = isClaude55SignedThinkingModel(upstreamModel)
	clientToolRestorer := apicompat.NewResponsesClientToolStreamRestorer(clientToolMapping)

	var usage ClaudeUsage
	var firstTokenMs *int
	firstChunk := true
	clientDisconnected := false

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

	// 读间隔上限：上游挂住 SSE（不发数据也不断连）时结束转换循环。上游 ctx 为
	// WithoutCancel 且 http.Client 无整体 Timeout，无此界限则 scanner.Scan()
	// 永久阻塞（见 anthropic native pump 文件注释）。
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
	streamStatus := &anthropicCompatStream{body: resp.Body}
	defer pump.stop()

	logReadErr := func(err error) {
		if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("openai responses via native anthropic stream: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	// FORK-ANCHOR: rm-low-native-idle-failed-event（二开：原生流式 idle 超时补写
	// response.failed，与 ForwardAsResponses 路径的 stream_timeout 口径一致）
	onIdle := func() (*OpenAIForwardResult, error) {
		_ = resp.Body.Close()
		logger.L().Warn("openai responses via native anthropic stream: data interval timeout",
			zap.String("request_id", requestID),
			zap.Duration("interval", streamInterval),
		)
		// 此处 pump 未启用客户端断开排空窗口，客户端是否还在收只能靠写失败探测；
		// 断开时 writeAnthropicCompatResponsesStreamFailure 写不进数据，行为与改动前一致。
		if !clientDisconnected {
			writeAnthropicCompatResponsesStreamFailure(c, state, clientToolRestorer, &anthropicCompatStreamFailure{
				err:     errAnthropicNativeStreamIdle,
				errType: "stream_timeout",
				message: fmt.Sprintf("upstream stream idle for %s", streamInterval),
			})
		}
		return resultWithUsage(), fmt.Errorf("stream data interval timeout")
	}

	// 与 CC 姊妹路径（handleCCStreamingFromNativeAnthropic.writeChunk）同语义：
	// 客户端断开后不再写出，但继续排水上游至流自然结束——Anthropic 的最终
	// output_tokens 只在末尾 message_delta 携带，提前退出会把整段生成记成 ~1
	// token，payg 上游照常计费而平台漏记。断连后只采集 usage，避免继续累积转换输出。
	processAnthropicEvent := func(event *apicompat.AnthropicStreamEvent) {
		if firstChunk && event.Type != "ping" {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}

		if event.Type == "message_delta" && event.Usage != nil {
			mergeAnthropicUsage(&usage, *event.Usage)
		}
		if event.Type == "message_start" && event.Message != nil {
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}

		// Keep terminal Responses usage aligned with the normalized billing
		// buckets. Normalize converter input too so raw overlapping totals cannot
		// overwrite the state when message_start/message_delta handlers run.
		syncAnthropicResponsesUsage(state, usage)
		normalizeAnthropicEventUsageForResponses(event, usage)

		if clientDisconnected {
			return
		}
		events := apicompat.AnthropicEventToResponsesEvents(event, state)
		for _, evt := range events {
			payload, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			payload = reverseToolNamesIfPresent(c, payload)
			payloads, _, err := clientToolRestorer.RestoreEvent(payload)
			if err != nil {
				continue
			}
			for _, restored := range payloads {
				eventType := gjson.GetBytes(restored, "type").String()
				if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventType, restored); err != nil {
					clientDisconnected = true
					return
				}
			}
		}
		if len(events) > 0 {
			c.Writer.Flush()
		}
	}

	// FORK-ANCHOR: anthropic-native-sse-frame-reader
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

		processAnthropicEvent(&event)
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		if !clientDisconnected {
			writeAnthropicCompatResponsesStreamFailure(c, state, clientToolRestorer, failure)
		}
		return resultWithUsage(), failure.err
	}

	if clientDisconnected {
		UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		return resultWithUsage(), nil
	}

	// Finalize only after the upstream has supplied a terminal event.
	// 终态帧与逐事件路径一致过工具名反转与客户端工具还原，
	// 避免流截断时终态帧携带改写后的工具名。
	if finalEvents := apicompat.FinalizeAnthropicResponsesStream(state); len(finalEvents) > 0 && !clientDisconnected {
		wrote := false
		for _, evt := range finalEvents {
			payload, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			payload = reverseToolNamesIfPresent(c, payload)
			payloads, _, err := clientToolRestorer.RestoreEvent(payload)
			if err != nil {
				continue
			}
			for _, restored := range payloads {
				eventType := gjson.GetBytes(restored, "type").String()
				if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventType, restored); err != nil {
					clientDisconnected = true
					break
				}
				wrote = true
			}
			if clientDisconnected {
				break
			}
		}
		if wrote {
			c.Writer.Flush()
		}
	}

	UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
	return resultWithUsage(), nil
}
