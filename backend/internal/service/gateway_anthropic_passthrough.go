package service

// Anthropic API Key 直通转发及其流式/非流式响应与 usage 解析。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

type anthropicPassthroughForwardInput struct {
	Body          []byte
	Parsed        *ParsedRequest
	RequestModel  string
	OriginalModel string
	RequestStream bool
	StartTime     time.Time
}

// Native API-key passthrough must keep Anthropic/Claude Code feature headers
// alongside opaque request fields. Authentication and unrelated client headers
// still use the existing allowlist and credential replacement below.
func forwardableAnthropicPassthroughHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return allowedHeaders[lower] || strings.HasPrefix(lower, "anthropic-") || strings.HasPrefix(lower, "x-claude-code-")
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	reqModel string,
	originalModel string,
	reqStream bool,
	startTime time.Time,
) (*ForwardResult, error) {
	return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
		Body:          body,
		RequestModel:  reqModel,
		OriginalModel: originalModel,
		RequestStream: reqStream,
		StartTime:     startTime,
	})
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthroughWithInput(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	input anthropicPassthroughForwardInput,
) (*ForwardResult, error) {
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic api key passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := AccountProxyURLFailClosed(account)

	logger.LegacyPrintf("service.gateway", "[Anthropic 自动透传] 命中 API Key 透传分支: account=%d name=%s model=%s stream=%v",
		account.ID, account.Name, input.RequestModel, input.RequestStream)

	if c != nil {
		c.Set("anthropic_passthrough", true)
	}
	// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
	input.Body = StripEmptyTextBlocks(input.Body)
	// Pre-filter: remove historical thinking blocks whose signature is missing or
	// empty. Anthropic-strict upstreams validate the signature on every replayed
	// assistant turn, so one truncated stream (client persisted a thinking block
	// but never received signature_delta) poisons the whole conversation: every
	// later turn is rejected with 500 `signature` is required in `thinking` block.
	// The normal forward path already applies this (gateway_forward.go); the
	// passthrough branch was missing it. Gating lives inside FilterThinkingBlocks:
	// anthropic-strict strips invalid blocks, passback-required (DeepSeek/Kimi/GLM)
	// and unknown upstreams get the body back untouched.
	// Pre-filter rather than post-400 repair: this branch returns 500 here, and it
	// deliberately refuses body-rewriting retries.
	input.Body = FilterThinkingBlocks(input.Body, input.RequestModel)
	// Pre-filter: strip web-search history blocks the upstream cannot accept
	// (emulation-synthesized ones always; genuine ones additionally for
	// passback-required third-party upstreams such as GLM/Kimi/DeepSeek,
	// which reject server_tool_use with 400). input.RequestModel 已是映射后的模型 ID。
	input.Body = FilterWebSearchHistoryBlocks(input.Body, input.RequestModel)
	if input.Parsed != nil {
		// 透传分支也会改写实际 wire body，成功 usage hash 依赖这里同步当前 body。
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}

	var resp *http.Response
	retryStart := time.Now()
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, input.RequestStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(upstreamCtx, c, account, input.Body, token)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		if input.Parsed != nil && !bytes.Equal(wireBody, input.Body) {
			// build 阶段会按 beta 能力清理 body，发送前同步到 ParsedRequest 当前视图。
			if err := input.Parsed.ReplaceBody(wireBody); err != nil {
				return nil, err
			}
			input.Body = input.Parsed.Body.Bytes()
		}

		resp, err = s.doUpstreamWithClientKeepalive(c, input.RequestStream, upstreamReq, proxyURL, account, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
				Passthrough: true,
			})
		}

		// 透传分支禁止 400 请求体降级重试（该重试会改写请求体）
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < maxRetryAttempts {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Passthrough:        true,
					Kind:               "retry",
					Message:            extractUpstreamErrorMessage(respBody),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			break
		}

		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, _ := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, input.RequestModel)
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Passthrough:        true,
				Kind:               "retry_exhausted_failover",
				Message:            extractUpstreamErrorMessage(respBody),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			}
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, input.RequestModel)
	}

	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

		s.handleFailoverSideEffects(ctx, resp, account, input.RequestModel)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Passthrough:        true,
			Kind:               "failover",
			Message:            extractUpstreamErrorMessage(respBody),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           respBody,
			RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
		}
	}

	if resp.StatusCode >= 400 {
		return s.handleErrorResponse(ctx, resp, c, account, input.RequestModel)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	if input.RequestStream {
		streamResult, err := s.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.StartTime, input.RequestModel)
		if err != nil {
			// 流中断时保留已观测到的 usage 与错误一起返回，避免上游已计量的请求
			// 完全漏记漏计费（issue #5148）。
			if partial := partialStreamUsageResult(c, resp, streamResult, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				return partial, err
			}
			return nil, err
		}
		usage = streamResult.usage
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
	} else {
		usage, err = s.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account)
		if err != nil {
			return nil, err
		}
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         input.OriginalModel,
		UpstreamModel:                 input.RequestModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        input.RequestStream,
		Duration:                      time.Since(input.StartTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}, nil
}

func (s *GatewayService) buildUpstreamRequestAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, []byte, error) {
	guardedBody, guardErr := guardAnthropicImages(ctx, c, s.cfg, body)
	if guardErr != nil {
		return nil, nil, guardErr
	}
	body = guardedBody
	body = stripDeferredToolCacheControl(body)
	// 与 buildUpstreamRequest 同源的 base 协议化：CN/多协议账号按协议 base 拼
	// /v1/messages（无 ?beta=true）；classic anthropic 保持
	// GetBaseURL()+"/v1/messages?beta=true"。认证 / clamp 与本次实际选用的 base 同源。
	targetURL := claudeAPIURL
	baseURL := getAnthropicGatewayBaseURL(account)
	if account.Type == AccountTypeAPIKey {
		protocolTargetURL, err := s.anthropicUpstreamTargetURL(account, "/v1/messages")
		if err != nil {
			return nil, nil, err
		}
		if protocolTargetURL != "" {
			targetURL = protocolTargetURL
		} else if account.Platform != PlatformAnthropic {
			return nil, nil, fmt.Errorf("account %d (%s) has no anthropic base url and cannot default to api.anthropic.com", account.ID, account.Platform)
		}
	}

	// 能力维度 body sanitize：透传路径上 anthropic-beta header 原样透传客户端值，
	// 依此决定是否保留 body 中的 context_management。避免“客户端 body 带字段但
	// header 忘记带 beta token”的客户端 bug 在透传场景下让上游 400。
	clientBeta := ""
	if c != nil && c.Request != nil {
		clientBeta = getHeaderRaw(c.Request.Header, "anthropic-beta")
	}
	// 账号覆写了 anthropic-beta 时，覆写值即最终上游值：净化以覆写值为准
	if beta, ok := account.HeaderOverrideValue("anthropic-beta"); ok {
		clientBeta = beta
	}
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokens(body, clientBeta); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与上方 targetURL 的
	// base 取值同源，详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, baseURL, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !forwardableAnthropicPassthroughHeader(lowerKey) {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，并注入上游认证
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer（同上方
	// targetURL 的 base 取值），其余保持 extra/default 行为。
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	setHeaderRaw(req.Header, "anthropic-version", resolveAnthropicAPIVersion(c, account))

	// 账号级请求头覆写（最终生效，覆盖上面所有来源的同名头）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())

	return req, body, nil
}

func (s *GatewayService) handleStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
	model string,
) (*streamingResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	writerSizeBeforeStream := w.Size()
	headersWritten := false
	streamCommitted := false
	commitHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

		contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if contentType == "" {
			contentType = "text/event-stream"
		}
		c.Header("Content-Type", contentType)
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "no-cache")
		}
		if c.Writer.Header().Get("Connection") == "" {
			c.Header("Connection", "keep-alive")
		}
		c.Header("X-Accel-Buffering", "no")
		if v := resp.Header.Get("x-request-id"); v != "" {
			c.Header("x-request-id", v)
		}
	}
	isClientUncommitted := func() bool {
		return !streamCommitted && w.Size() == writerSizeBeforeStream
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	sawTerminalEvent := false
	sawInBandError := false
	sawNonPingData := false
	// 二开：客户端写路径统一经协议守卫 protocolGuard（上游带内错误/缓冲架构保留，
	// 写出的每一行都先过守卫做协议合规转换）；守卫错误暂存 protocolGuardErr，流结束时返回。
	protocolGuard := newAnthropicPassthroughSSEGuard()
	var protocolGuardErr error

	writeLineToClient := func(rawLine string) {
		if clientDisconnected {
			return
		}
		commitHeaders()
		streamCommitted = true
		guardedLines, guardErr := protocolGuard.PushLine(rawLine)
		if guardErr != nil && protocolGuardErr == nil {
			protocolGuardErr = guardErr
		}
		if !clientDisconnected && len(guardedLines) > 0 {
			disconnected, _ := writeAnthropicGuardedLines(w, c, flusher, guardedLines)
			clientDisconnected = disconnected
			if clientDisconnected {
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
			}
		}
	}
	// FORK-ANCHOR: anthropic-passthrough-stream-interruption-error-event（二开：已输出后流中断补 Anthropic
	// 标准 event: error，与 M→R 的 writeInterruptionError 对齐；未输出时不写，交给上层 failover）
	// 仅有保活 ping 写入时不算已输出（sawNonPingData=false），此时仍留给上层写终止错误/换号。
	writeInterruptionError := func() {
		if clientDisconnected || !streamCommitted || !sawNonPingData {
			return
		}
		writeAnthropicError(c, http.StatusBadGateway, "api_error", "Upstream stream interrupted")
	}

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func(scanBuf *sseScannerBuf64K) {
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			line := scanner.Text()
			// 心跳行不刷新数据间隔计时：只发心跳的上游挂流必须能被
			// StreamDataIntervalTimeout 熔断（issue #7955）。
			if !anthropicSSELineIsHeartbeat(line) {
				atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			}
			if !sendEvent(scanEvent{line: line}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	defer close(done)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}
	inPartialEvent := false
	clientModel := compositeClientModel(ctx, "")
	// FORK-ANCHOR: anthropic-passthrough-sse-multiline-data（二开：按帧聚合多行 data 行，以换行拼接后再观测 usage/终止事件）
	// transformEvent 只读首条 data 行、多行 data 不经 protocolGuard 文本转换的限制本轮保留；
	// 这里只修正网关自身的 usage/终止判断。
	var frameDataLines []string
	flushFrameData := func() {
		if len(frameDataLines) == 0 {
			return
		}
		joined := strings.Join(frameDataLines, "\n")
		trimmed := strings.TrimSpace(joined)
		if anthropicSSEDataPayloadComplete(trimmed) {
			observer.ObserveAnthropic([]byte(trimmed))
			if anthropicStreamEventIsTerminal("", trimmed) {
				sawTerminalEvent = true
			}
			if firstTokenMs == nil && trimmed != "" && trimmed != "[DONE]" {
				ms := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &ms
			}
			parseSSEUsagePassthrough(joined, usage)
		}
		frameDataLines = frameDataLines[:0]
	}

	var pendingEventLines []string
	currentEventName := ""
	currentEventIsError := false
	currentEventHasErrorData := false
	currentEventErrorData := ""
	currentEventIsPing := false
	resetCurrentEvent := func() {
		pendingEventLines = pendingEventLines[:0]
		// FORK-ANCHOR: anthropic-passthrough-frame-data-reset（二开：事件边界清空未完成的
		// frameDataLines；否则非完整 JSON 的 data 残片会跨事件污染后续多行 data 帧）
		frameDataLines = frameDataLines[:0]
		currentEventName = ""
		currentEventIsError = false
		currentEventHasErrorData = false
		currentEventErrorData = ""
		currentEventIsPing = false
		inPartialEvent = false
	}

	// finalizeInBandError 处理当前缓冲的带内 SSE 错误事件：
	//   - 无论响应是否已提交给客户端，均对账号执行错误策略（含池模式下的临时不可调度规则）；
	//   - 若响应尚未提交且语义状态码满足 failover 条件，返回 UpstreamFailoverError 供上层切号；
	//   - 否则将原始错误事件透传刷出给客户端并标记 ResponseCommitted，防止上层再补写通用 502 帧。
	finalizeInBandError := func(appendBlankLine bool) *UpstreamFailoverError {
		sawInBandError = true
		rawBody := []byte(strings.TrimSpace(currentEventErrorData))
		safeguardHit := MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, rawBody, usage)
		if !safeguardHit {
			semanticStatus := anthropicPassthroughStreamErrorStatus(rawBody)
			canFailover := s.shouldFailoverUpstreamError(semanticStatus)
			allowAccountPolicy := canFailover || semanticStatus == http.StatusPaymentRequired
			shouldDisable := s.applyAnthropicPassthroughStreamErrorSideEffects(ctx, c, account, semanticStatus, rawBody, model, allowAccountPolicy)

			if allowAccountPolicy {
				s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, semanticStatus, rawBody)
			}

			if isClientUncommitted() && canFailover {
				return &UpstreamFailoverError{
					StatusCode:             semanticStatus,
					ResponseBody:           rawBody,
					RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(semanticStatus),
				}
			}
		} else if mark := GetOpsCyberPolicy(c); mark != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, mark.Message, truncateString(string(rawBody), 2048))
		}

		for _, pending := range pendingEventLines {
			writeLineToClient(pending)
		}
		if appendBlankLine && !clientDisconnected {
			writeLineToClient("")
			if !clientDisconnected {
				flusher.Flush()
				lastDataAt = time.Now()
				resetKeepaliveTimer()
			}
		}
		if c != nil && streamCommitted {
			MarkResponseCommitted(c)
		}
		return nil
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				flushFrameData()
				if currentEventIsError {
					if failoverErr := finalizeInBandError(false); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
				} else if len(pendingEventLines) > 0 && (!isClientUncommitted() || (!currentEventIsPing && !sseLinesOnlyComments(pendingEventLines))) {
					for _, pending := range pendingEventLines {
						writeLineToClient(pending)
					}
					resetCurrentEvent()
				}
				guardedLines, guardErr := protocolGuard.Flush()
				if guardErr != nil && protocolGuardErr == nil {
					protocolGuardErr = guardErr
				}
				if !clientDisconnected && len(guardedLines) > 0 {
					disconnected, _ := writeAnthropicGuardedLines(w, c, flusher, guardedLines)
					clientDisconnected = disconnected
				}
				if protocolGuardErr != nil {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, protocolGuardErr
				}
				if !clientDisconnected && streamCommitted {
					// 兜底补刷，确保最后一个未以空行结尾的事件也能及时送达客户端。
					flusher.Flush()
				}
				if !sawTerminalEvent {
					if clientDisconnected && streamInterval > 0 {
						lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
						if time.Since(lastRead) >= streamInterval {
							return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
						}
					}
					if !sawInBandError && !clientDisconnected && !sawNonPingData && !usage.hasObservedTokens() {
						emptyBody := []byte(anthropicEmptyStreamErrorJSON)
						shouldDisable := s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, http.StatusBadGateway, emptyBody, model)
						s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, http.StatusBadGateway, emptyBody)
						if isClientUncommitted() {
							return nil, &UpstreamFailoverError{
								StatusCode:             http.StatusBadGateway,
								ResponseBody:           emptyBody,
								RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
							}
						}
					}
					if !sawInBandError {
						writeInterruptionError()
					}
					// FORK-ANCHOR: mm-low-missing-terminal-not-in-ops-taxonomy（二开：该 error 文案只用于
					// Go 层返回值与日志；客户端可见错误与 ops 落库由 finalizeInBandError / handler 统一
					// 兜底决定（落库 message 为 `Upstream request failed`），因此
					// channel_monitor_v2_error_taxonomy 的 `missing terminal event` needle 对该场景
					// 从未命中，无需改分类器（Go 与 SQL 两份保持锁步不动）。）
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, fmt.Errorf("stream usage incomplete: missing terminal event")
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
			}
			if ev.err != nil {
				flushFrameData()
				// FORK-ANCHOR: mm-low-inband-error-finalize-before-guard-flush（二开：带内 error 事件
				// 未遇空行即发生读错误时，先 finalize 再 flush guard，与 EOF 分支顺序一致；
				// 否则 pendingEventLines 经 writeLineToClient 写入 guard 缓冲后不再被刷出，
				// 错误事件字节丢失且响应已提交 200 无法换号）
				hadInBandErrorEvent := currentEventIsError
				if hadInBandErrorEvent {
					if failoverErr := finalizeInBandError(false); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
					if !clientDisconnected && streamCommitted {
						flusher.Flush()
					}
				}
				// FORK-ANCHOR: anthropic-passthrough-read-error-guard-flush（二开：读错误分支
				// 也要刷出协议守卫缓冲；否则末事件 data 行之后、空行之前的读错误会丢掉
				// guard 内待发的 message_stop/补签帧）
				guardedLines, guardErr := protocolGuard.Flush()
				if guardErr != nil && protocolGuardErr == nil {
					protocolGuardErr = guardErr
				}
				// FORK-ANCHOR: anthropic-passthrough-read-error-guard-flush（二开：guard 报错时
				// 已产出的行仍要写出，与 EOF 分支口径一致）
				if !clientDisconnected && len(guardedLines) > 0 {
					disconnected, _ := writeAnthropicGuardedLines(w, c, flusher, guardedLines)
					clientDisconnected = disconnected
				}
				if protocolGuardErr != nil {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, protocolGuardErr
				}
				if sawTerminalEvent {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
				}
				if clientDisconnected {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err)
				}
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete: %w", ev.err)
				}
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					writeInterruptionError()
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, ev.err
				}
				// FORK-ANCHOR: mm-low-inband-error-finalize-before-guard-flush（二开：带内 error
				// 已在分支开头 finalize 写出；未带错误事件时才补中断错误帧）
				if !hadInBandErrorEvent {
					writeInterruptionError()
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream read error: %w", ev.err)
			}

			line := ev.line
			if line == "" {
				if currentEventIsError {
					if failoverErr := finalizeInBandError(true); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
					continue
				}
				if isClientUncommitted() && (len(pendingEventLines) == 0 || currentEventIsPing || sseLinesOnlyComments(pendingEventLines)) {
					// 首条有效内容到达前的上游 ping / 注释 / 前导空行不提交响应头，保留切号窗口。
					resetCurrentEvent()
					continue
				}
				for _, pending := range pendingEventLines {
					writeLineToClient(pending)
				}
				resetCurrentEvent()
				if !clientDisconnected {
					writeLineToClient("")
					if !clientDisconnected {
						// 按 SSE 事件边界刷出，减少每行 flush 带来的 syscall 开销。
						flusher.Flush()
						lastDataAt = time.Now()
						resetKeepaliveTimer()
					}
				}
				continue
			}

			if data, ok := extractAnthropicSSEDataLine(line); ok {
				// FORK-ANCHOR: anthropic-passthrough-sse-multiline-data（二开：多行 data 帧按规范以换行拼接后再观测）
				if len(frameDataLines) > 0 {
					prevJoined := strings.TrimSpace(strings.Join(frameDataLines, "\n"))
					currentTrimmed := strings.TrimSpace(data)
					if !anthropicSSEDataPayloadComplete(prevJoined) && anthropicSSEDataPayloadComplete(currentTrimmed) {
						frameDataLines = frameDataLines[:0]
					}
				}
				trimmed := strings.TrimSpace(data)
				dataType := ""
				if trimmed != "" && trimmed != "[DONE]" && strings.HasPrefix(trimmed, "{") {
					dataType = strings.TrimSpace(gjson.Get(trimmed, "type").String())
				}
				if currentEventIsError || strings.EqualFold(dataType, "error") {
					currentEventIsError = true
					currentEventHasErrorData = true
					currentEventIsPing = false
					if trimmed != "" && len(currentEventErrorData) < tempUnschedBodyMaxBytes {
						if currentEventErrorData == "" {
							currentEventErrorData = trimmed
						} else {
							currentEventErrorData += "\n" + trimmed
						}
					}
					pendingEventLines = append(pendingEventLines, line)
					inPartialEvent = true
					continue
				}
				isPingEvent := strings.EqualFold(dataType, "ping") || (dataType == "" && currentEventIsPing)
				if isClientUncommitted() && isPingEvent {
					currentEventIsPing = true
					pendingEventLines = append(pendingEventLines, line)
					inPartialEvent = true
					continue
				}

				if !isPingEvent {
					currentEventIsPing = false
					sawNonPingData = true
				}
				if MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), []byte(trimmed), usage) {
					UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
				}
				frameDataLines = append(frameDataLines, data)
				joined := strings.Join(frameDataLines, "\n")
				complete := strings.TrimSpace(joined)
				if anthropicSSEDataPayloadComplete(complete) {
					observer.ObserveAnthropic([]byte(complete))
					if anthropicStreamEventIsTerminal("", complete) {
						sawTerminalEvent = true
					}
					// FORK-ANCHOR: anthropic-first-token-exclude-ping（吸收上游 0.2.32 ca0a0e7b8：complete 块内同样排除 ping）
					if firstTokenMs == nil && !isPingEvent && complete != "" && complete != "[DONE]" {
						ms := int(time.Since(startTime).Milliseconds())
						firstTokenMs = &ms
					}
					parseSSEUsagePassthrough(joined, usage)
					frameDataLines = frameDataLines[:0]
				}
				// FORK-ANCHOR: anthropic-first-token-exclude-ping（吸收上游 0.2.32 ca0a0e7b8：ping 不计首 token）
				if firstTokenMs == nil && !isPingEvent && trimmed != "" && trimmed != "[DONE]" {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				if clientModel != "" && dataType == "message_start" && gjson.Get(data, "message.model").Exists() {
					if rewritten, err := sjson.Set(data, "message.model", clientModel); err == nil {
						line = "data: " + rewritten
					}
				}

				for _, pending := range pendingEventLines {
					writeLineToClient(pending)
				}
				pendingEventLines = pendingEventLines[:0]
				writeLineToClient(line)
				inPartialEvent = true
				continue
			}

			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "event:") {
				currentEventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
				currentEventIsPing = strings.EqualFold(currentEventName, "ping")
				currentEventIsError = currentEventHasErrorData || strings.EqualFold(currentEventName, "error")
				if anthropicStreamEventIsTerminal(currentEventName, "") {
					sawTerminalEvent = true
				}
				pendingEventLines = append(pendingEventLines, line)
				inPartialEvent = true
				continue
			}

			if isClientUncommitted() || currentEventIsError || len(pendingEventLines) > 0 {
				pendingEventLines = append(pendingEventLines, line)
				inPartialEvent = true
				continue
			}

			writeLineToClient(line)
			inPartialEvent = true

		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			writeInterruptionError()
			return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if inPartialEvent {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			commitHeaders()
			streamCommitted = true
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

const anthropicEmptyStreamErrorJSON = `{"type":"error","error":{"type":"upstream_error","message":"Upstream stream ended without a response"}}`

var anthropicStreamErrorStatusPaths = []string{
	"error.status_code",
	"error.status",
	"status_code",
	"status",
}

// anthropicPassthroughStreamErrorStatus 从 Anthropic 带内 SSE error JSON 提取语义 HTTP 状态码：
// 优先使用载荷显式携带的 4xx/5xx 状态码，否则按 error.type / error.code 归类，默认 502。
func anthropicPassthroughStreamErrorStatus(payload []byte) int {
	if len(payload) > 0 {
		for _, path := range anthropicStreamErrorStatusPaths {
			if status := int(gjson.GetBytes(payload, path).Int()); status >= 400 && status <= 599 {
				return status
			}
		}
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
		switch errType {
		case "overloaded_error":
			return 529
		case "rate_limit_error":
			return http.StatusTooManyRequests
		case "authentication_error":
			return http.StatusUnauthorized
		case "permission_error":
			return http.StatusForbidden
		case "billing_error":
			return http.StatusPaymentRequired
		case "not_found_error":
			return http.StatusNotFound
		case "request_too_large":
			return http.StatusRequestEntityTooLarge
		case "invalid_request_error":
			return http.StatusBadRequest
		}
		switch errCode {
		case "gateway_concurrency_limit", "rate_limit_exceeded":
			return http.StatusTooManyRequests
		case "overloaded", "overloaded_error":
			return 529
		}
	}
	return http.StatusBadGateway
}

func sseLinesOnlyComments(lines []string) bool {
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), ":") {
			return false
		}
	}
	return true
}

func anthropicPassthroughAccountStateContext(ctx context.Context, c *gin.Context) (context.Context, context.CancelFunc) {
	baseCtx := ctx
	if baseCtx == nil && c != nil && c.Request != nil {
		baseCtx = c.Request.Context()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(baseCtx), 5*time.Second)
}

// applyAnthropicPassthroughStreamErrorSideEffects 对带内 SSE 错误执行账号侧错误策略：
// 满足 failover 条件的状态码走 HandleUpstreamError（兼容池模式下的临时不可调度规则及模型级作用域），
// 其余状态码仅评估显式配置的临时不可调度规则。
func (s *GatewayService) applyAnthropicPassthroughStreamErrorSideEffects(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
	allowAccountPolicy bool,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil {
		return false
	}
	if !allowAccountPolicy {
		return s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, statusCode, payload, model)
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	// 传入空响应头，避免将外层 HTTP 200 的正常头当作错误限流头解析。
	return s.rateLimitService.HandleUpstreamError(stateCtx, account, statusCode, http.Header{}, payload, model)
}

// applyAnthropicPassthroughStreamTempUnsched 仅评估账号显式配置的临时不可调度规则，
// 遵循 ShouldHandleErrorCode 与 tempUnschedRulesApply 门控，不触发默认永久停用。
func (s *GatewayService) applyAnthropicPassthroughStreamTempUnsched(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil || !account.IsTempUnschedulableEnabled() {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) || !tempUnschedRulesApply(account, statusCode, payload, model) {
		return false
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	stateCtx = withTempUnschedulableModel(stateCtx, []string{model})
	return s.rateLimitService.tryTempUnschedulable(stateCtx, account, statusCode, payload, model)
}

func (s *GatewayService) recordAnthropicPassthroughStreamErrorOps(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	semanticStatus int,
	rawBody []byte,
) {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(rawBody)))
	upstreamDetail := ""
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(rawBody), maxBytes)
	}
	reqID := ""
	if resp != nil {
		reqID = resp.Header.Get("x-request-id")
	}
	var accountID int64
	var accountName, platform string
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: semanticStatus,
		UpstreamRequestID:  reqID,
		Passthrough:        true,
		Kind:               "stream_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	logger.LegacyPrintf("service.gateway",
		"[Anthropic passthrough] SSE error event in stream: Account=%d(%s) Status=%d RequestID=%s Body=%s",
		accountID, accountName, semanticStatus, reqID, truncateString(string(rawBody), 1000),
	)
}

func extractAnthropicSSEDataLine(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	start := len("data:")
	for start < len(line) {
		if line[start] != ' ' && line[start] != '\t' {
			break
		}
		start++
	}
	return line[start:], true
}

// FORK-ANCHOR: anthropic-sse-data-payload-complete（二开：判断多行 data 聚合是否已构成完整事件载荷）
// 完整载荷指 [DONE]、合法 JSON，或「以 { 开头且首个 JSON 值可解码」——兼容上游在
// 合法事件对象后追加多余字段的畸形单行 data（gjson 解析仍可读 type/usage）；多行
// data 的中间残片（如 `{"type":` 或 `"message":...`）均不满足，继续等待拼接。
func anthropicSSEDataPayloadComplete(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	if trimmed == "[DONE]" || json.Valid([]byte(trimmed)) {
		return true
	}
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var raw json.RawMessage
	return json.NewDecoder(strings.NewReader(trimmed)).Decode(&raw) == nil
}

// parseSSEUsagePassthrough 从 Anthropic SSE data 行提取 usage（包级函数：
// Anthropic 平台 passthrough 与国产供应商原生 Anthropic 直通共用）。
func parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	if usage == nil || data == "" || data == "[DONE]" {
		return
	}

	parsed := gjson.Parse(data)
	switch parsed.Get("type").String() {
	case "message_start":
		msgUsage := parsed.Get("message.usage")
		if msgUsage.Exists() {
			usage.InputTokens = int(msgUsage.Get("input_tokens").Int())
			// 与通用解析一致：保留 message_start 已上报的输出用量，message_delta 的累计值随后覆盖。
			if v := msgUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			mergeRawAnthropicCacheCreationUsage(msgUsage, usage)
		}
	case "message_delta":
		deltaUsage := parsed.Get("usage")
		if deltaUsage.Exists() {
			if v := deltaUsage.Get("input_tokens").Int(); v > 0 {
				usage.InputTokens = int(v)
			}
			if v := deltaUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			applyServerToolUsageFromJSON(usage, deltaUsage)

			mergeRawAnthropicCacheCreationUsage(deltaUsage, usage)
		}
	default:
		usageNode := parsed.Get("usage")
		if !usageNode.Exists() || usageNode.Type == gjson.Null {
			usageNode = parsed.Get("message.usage")
		}
		mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	}

	// Kimi's Anthropic-compatible stream uses input_tokens with two meanings:
	// message_start reports total prompt input, while message_delta reports only
	// uncached input. prompt_tokens remains the total in both events. Normalize
	// to ClaudeUsage's mutually-exclusive buckets so downstream billing does not
	// subtract cache tokens from an already-uncached value.
	usageNode := parsed.Get("usage")
	if parsed.Get("type").String() == "message_start" {
		usageNode = parsed.Get("message.usage")
	}
	if !usageNode.Exists() || usageNode.Type == gjson.Null {
		usageNode = parsed.Get("message.usage")
	}
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			if tokens := int(value.Int()); tokens > 0 {
				usage.CacheReadInputTokens = tokens
				break
			}
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
}

// normalizeAnthropicCompatiblePromptUsage converts provider-native OpenAI-style
// prompt/cache fields into Claude's mutually-exclusive usage buckets. Native
// Anthropic responses do not expose these aliases and are left alone.
func normalizeAnthropicCompatiblePromptUsage(usageNode gjson.Result, usage *ClaudeUsage) bool {
	if usage == nil || !usageNode.Exists() {
		return false
	}
	promptTokens := usageNode.Get("prompt_tokens")
	promptCacheHitTokens := usageNode.Get("prompt_cache_hit_tokens")
	promptCacheMissTokens := usageNode.Get("prompt_cache_miss_tokens")
	if (!promptTokens.Exists() || promptTokens.Int() <= 0) &&
		!promptCacheHitTokens.Exists() && !promptCacheMissTokens.Exists() && !usage.promptTotalPresent {
		return false
	}

	cacheReadTokens := usage.CacheReadInputTokens
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			cacheReadTokens = max(int(value.Int()), 0)
			if cacheReadTokens > 0 {
				break
			}
		}
	}

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if cacheReadTokens > 0 || usage.CacheReadInputTokens <= 0 {
		usage.CacheReadInputTokens = cacheReadTokens
	}
	var cacheMissTokens *int
	if promptCacheMissTokens.Exists() && promptCacheMissTokens.Type != gjson.Null {
		value := int(promptCacheMissTokens.Int())
		cacheMissTokens = &value
	}
	normalizeAnthropicPromptTotal(usage, int(promptTokens.Int()), cacheMissTokens)
	return true
}

func parseClaudeUsageFromResponseBody(body []byte) *ClaudeUsage {
	usage := &ClaudeUsage{}
	if len(body) == 0 {
		return usage
	}

	parsed := gjson.ParseBytes(body)
	usageNode := parsed.Get("usage")
	if !usageNode.Exists() {
		return usage
	}

	usage.InputTokens = int(usageNode.Get("input_tokens").Int())
	usage.OutputTokens = int(usageNode.Get("output_tokens").Int())
	usage.CacheReadInputTokens = int(usageNode.Get("cache_read_input_tokens").Int())

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if usage.CacheReadInputTokens == 0 {
		if cached := usageNode.Get("cached_tokens").Int(); cached > 0 {
			usage.CacheReadInputTokens = int(cached)
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
	applyServerToolUsageFromJSON(usage, usageNode)
	return usage
}

// invalidNonStreamingJSONFailoverError 把"上游 2xx 返回非 JSON body"归一为
// failover 错误（包级函数：Anthropic 平台 passthrough 与国产供应商原生
// Anthropic 直通共用）。
func invalidNonStreamingJSONFailoverError(
	ctx context.Context,
	rateLimitService *RateLimitService,
	resp *http.Response,
	account *Account,
	body []byte,
	parseErr error,
	requestedModel ...string,
) error {
	const statusCode = http.StatusBadGateway

	accountID := int64(0)
	accountName := ""
	retryableOnSameAccount := false
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		retryableOnSameAccount = account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	}

	logger.LegacyPrintf(
		"service.gateway",
		"Account %d(%s): upstream returned non-JSON 2xx response, attempting failover: status=%d request_id=%s error=%v",
		accountID,
		accountName,
		resp.StatusCode,
		resp.Header.Get("x-request-id"),
		parseErr,
	)

	if rateLimitService != nil && account != nil {
		if len(requestedModel) > 0 {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
	}

	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           body,
		ResponseHeaders:        resp.Header,
		RetryableOnSameAccount: retryableOnSameAccount,
	}
}

func (s *GatewayService) handleNonStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
) (*ClaudeUsage, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		var raw json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, err)
		}
		normalizedBody, protocolErr := normalizeAnthropicPassthroughResponseBody(body)
		if protocolErr != nil {
			return nil, anthropicProtocolFailoverError(resp, account, protocolErr)
		}
		body = normalizedBody
		// FORK-ANCHOR: anthropic-passthrough-thinking-signature-backfill（二开：非流式
		// 空签名 thinking 块补合成签名，与 native 直通补签口径一致）
		body = fillNativeAnthropicThinkingSignatures(body)
	}

	usage := parseClaudeUsageFromResponseBody(body)
	MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), body, usage)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	body = restoreCompositeClientModel(ctx, body)
	body = reverseToolNamesIfPresent(c, body)
	c.Data(resp.StatusCode, contentType, body)
	return usage, nil
}

func classifyAnthropicResponseInputAsCacheRead(body []byte, usage *ClaudeUsage) ([]byte, error) {
	classified, err := sjson.SetBytes(body, "usage.input_tokens", 0)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing input tokens: %w", err)
	}
	classified, err = sjson.SetBytes(classified, "usage.cache_read_input_tokens", usage.CacheReadInputTokens+usage.InputTokens)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing cache read tokens: %w", err)
	}
	return classified, nil
}

func writeAnthropicPassthroughResponseHeaders(dst http.Header, src http.Header, filter *responseheaders.CompiledHeaderFilter) {
	if dst == nil || src == nil {
		return
	}
	if filter != nil {
		responseheaders.WriteFilteredHeaders(dst, src, filter)
	} else {
		for _, key := range []string{"Content-Type", "x-request-id"} {
			if v := strings.TrimSpace(src.Get(key)); v != "" {
				dst.Set(key, v)
			}
		}
	}
	responseheaders.WriteClaudeCodeResponseHeaders(dst, src, filter)
}
