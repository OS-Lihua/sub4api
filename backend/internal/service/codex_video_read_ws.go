package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openaivideo"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// One hosted inspection owns one lease across MCP calls. Never publish its
// internal response IDs to the client's ordinary Responses affinity store.
type videoWSInspection struct {
	service            *OpenAIGatewayService
	account            *Account
	decision           OpenAIWSProtocolDecision
	lease              *openAIWSConnLease
	headers            http.Header
	previousID, callID string
	// Only a fully consumed successful terminal event makes the socket reusable.
	clean bool
}

func (s *OpenAIGatewayService) newVideoWSInspection(account *Account) *videoWSInspection {
	if s.cfg == nil || account == nil || account.Type != AccountTypeOAuth {
		return nil
	}
	decision := s.getOpenAIWSProtocolResolver().Resolve(account)
	if decision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		return nil
	}
	cfg := s.cfg.Gateway.OpenAIWS
	if cfg.ModeRouterV2Enabled {
		switch account.ResolveOpenAIResponsesWebSocketV2Mode(cfg.IngressModeDefault) {
		case OpenAIWSIngressModeCtxPool, OpenAIWSIngressModeShared, OpenAIWSIngressModeDedicated:
			// Shared and dedicated are legacy aliases for ctx_pool.
		default:
			return nil
		}
	}
	return &videoWSInspection{service: s, account: account, decision: decision}
}

func (w *videoWSInspection) release() {
	if w == nil || w.lease == nil {
		return
	}
	if !w.clean {
		w.lease.MarkBroken()
	}
	w.lease.Release()
	w.lease = nil
}

// The full, validated HTTP request remains available for replay. The only
// input appended by openaivideo.Run after replaying model output is the tool
// result followed by an optional user message containing newly sampled frames.
func (w *videoWSInspection) createPayload(body []byte) ([]byte, error) {
	root := gjson.Parse(openAIWSPayloadStringView(body))
	fields := make(map[string]any)
	root.ForEach(func(key, value gjson.Result) bool {
		fields[key.String()] = openAIWSRawMessageFromResult(body, value)
		return true
	})
	if w.previousID != "" && w.callID != "" {
		input := root.Get("input").Array()
		i := len(input) - 1
		if i >= 0 && input[i].Get("role").String() == "user" {
			i--
		}
		if i < 0 || input[i].Get("type").String() != "function_call_output" || input[i].Get("call_id").String() != w.callID {
			return nil, errors.New("video_read: missing continuation tool result")
		}
		delta := make([]json.RawMessage, 0, len(input)-i)
		for _, item := range input[i:] {
			delta = append(delta, openAIWSRawMessageFromResult(body, item))
		}
		fields["input"] = delta
		fields["previous_response_id"] = w.previousID
	}
	payload := w.service.buildOpenAIWSCreatePayload(fields, w.account)
	payload["stream"] = true
	payload["store"] = false
	delete(payload, "generate")
	wire, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	wire, _, err = normalizeCodexRequestMetadata(wire, w.headers, w.account, false)
	projectCodexOutboundHeaders(w.headers, true)
	return wire, err
}

func (w *videoWSInspection) completed(turn []byte) {
	w.previousID, w.callID = "", ""
	root := gjson.Parse(openAIWSPayloadStringView(turn))
	if status := root.Get("status").String(); status != "" && status != "completed" {
		return
	}
	w.clean = true
	w.previousID = strings.Clone(strings.TrimSpace(root.Get("id").String()))
	w.callID = strings.Clone(root.Get(`output.#(type=="function_call").call_id`).String())
}

func (w *videoWSInspection) acquireRequest(ctx context.Context, c *gin.Context,
	token, proxyURL, promptCacheKey, model, tier string, isCodexCLI bool,
) (openAIWSAcquireRequest, error) {
	wsURL, err := w.service.buildOpenAIResponsesWSURL(w.account)
	if err != nil || wsURL != strings.Replace(chatgptCodexURL, "https://", "wss://", 1) {
		return openAIWSAcquireRequest{}, openaivideo.ErrUnsupported
	}
	headers, _, ticket, err := w.service.buildOpenAIWSHeadersWithTicket(
		ctx, c, w.account, token, w.decision, isCodexCLI, "", "", promptCacheKey, model, tier,
	)
	if err != nil {
		return openAIWSAcquireRequest{}, err
	}
	headers.Del(responsesLiteHeaderKey)
	headers.Del(openAIWSTurnStateHeader)
	if headers.Get("Authorization") != "Bearer "+token ||
		headers.Get("ChatGPT-Account-ID") != strings.TrimSpace(w.account.GetChatGPTAccountID()) ||
		(headers.Get("X-OpenAI-FedRAMP") == "true") != w.account.IsChatGPTAccountFedRAMP() {
		return openAIWSAcquireRequest{}, openaivideo.ErrUnsupported
	}
	// Pin the credential that uploaded the file, even if a concurrent
	// reauthorization changes this account's normal pooled connections.
	w.headers = headers
	scope := sha256.Sum256([]byte(strings.Join([]string{
		token, headers.Get("ChatGPT-Account-ID"), headers.Get("X-OpenAI-FedRAMP"),
		proxyURL, strconv.FormatInt(getAPIKeyIDFromContext(c), 10),
	}, "\x00")))
	return openAIWSAcquireRequest{
		Account:                 w.account,
		WSURL:                   wsURL,
		Headers:                 headers,
		ProxyURL:                proxyURL,
		IsolationKey:            string(scope[:]),
		PreserveSessionAffinity: true,
		ObserveHandshake:        w.service.codexTicketHandshakeObserver(ctx, ticket),
	}, nil
}

// tryTurn returns nil, nil only when it is safe to send the untouched full
// history over HTTP on the same credential. Never retry ambiguous writes,
// partial generations, policy failures or billable errors.
func (w *videoWSInspection) tryTurn(ctx context.Context, c *gin.Context,
	body []byte, token, proxyURL, promptCacheKey string, isCodexCLI bool,
) (*http.Response, error) {
	s, account := w.service, w.account
	memory := openaivideo.WorkingLeaseFromContext(ctx)
	fallback := func(reason string) (*http.Response, error) {
		w.release()
		if memory != nil {
			_ = memory.SetTransformBytes(int64(len(body)))
		}
		if c != nil {
			c.Set("openai_ws_transport_decision", string(OpenAIUpstreamTransportHTTPSSE))
			c.Set("openai_ws_transport_reason", "video_read_"+reason)
		}
		logOpenAIWSModeInfo("video_read_http_fallback account_id=%d reason=%s", account.ID, reason)
		return nil, nil
	}
	pool := s.getOpenAIWSConnPool()
	var req openAIWSAcquireRequest
	model := gjson.GetBytes(body, "model").String()
	if w.lease == nil {
		var err error
		tier := gjson.GetBytes(body, "service_tier").String()
		req, err = w.acquireRequest(ctx, c, token, proxyURL, promptCacheKey, model, tier, isCodexCLI)
		if err != nil {
			return nil, err
		}
	} else if w.lease.conn.isClosed() || w.lease.conn.isUnusable() || w.lease.conn.readerLoopPending() || pool.isConnExpired(w.lease.conn, time.Now()) {
		w.clean = false
		return fallback("socket_lost")
	}

	if memory != nil {
		// Full replay body, encoded WS payload and metadata/write scratch.
		if err := memory.SetTransformBytes(3*int64(len(body)) + 64<<10); err != nil {
			return fallback("memory_budget")
		}
	}
	wire, err := w.createPayload(body)
	if err != nil {
		return nil, err
	}
	if w.lease == nil {
		acquireCtx, cancel := context.WithTimeout(ctx, s.openAIWSAcquireTimeout())
		w.lease, err = pool.Acquire(WithHTTPUpstreamRedirectsDisabled(acquireCtx), req)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var dial *openAIWSDialError
			if errors.As(err, &dial) && dial.StatusCode >= 300 && dial.StatusCode != http.StatusUpgradeRequired {
				s.handleOpenAIWSDialTransientFailure(ctx, account, model, err)
				if dial.StatusCode == http.StatusTooManyRequests {
					s.persistOpenAIWSRateLimitSignal(ctx, account, dial.ResponseHeaders, nil, "rate_limit_exceeded", "rate_limit_error", "", model)
				}
				if dial.StatusCode < 400 {
					return nil, openaivideo.NewPostUploadStatusError(http.StatusBadGateway)
				}
				return nil, openaivideo.NewPostUploadStatusError(dial.StatusCode)
			}
			return fallback(classifyOpenAIWSAcquireError(err))
		}
		w.clean = true
		if c != nil {
			SetOpsLatencyMs(c, OpsOpenAIWSConnPickMsKey, w.lease.ConnPickDuration().Milliseconds())
			SetOpsLatencyMs(c, OpsOpenAIWSQueueWaitMsKey, w.lease.QueueWaitDuration().Milliseconds())
			c.Set(OpsOpenAIWSConnReusedKey, w.lease.Reused())
		}
	}
	// wsjson.Write uses json.Encoder, which appends a newline.
	if limit, err := strconv.ParseUint(w.lease.HandshakeHeader("x-codex-websocket-max-message-bytes"), 10, 64); err == nil && uint64(len(wire))+1 > limit {
		return fallback("message_too_big")
	}
	// The drain context may outlive the caller. Do not start a new generation
	// after a disconnect while waiting for a pool slot.
	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		return nil, c.Request.Context().Err()
	}
	if c != nil {
		c.Set("openai_ws_transport_decision", string(w.decision.Transport))
		c.Set("openai_ws_transport_reason", "video_read_ctx_pool")
	}
	w.clean = false
	if err := w.lease.WriteJSONWithContextTimeout(ctx, json.RawMessage(wire), s.openAIWSWriteTimeout()); err != nil {
		return nil, err
	}
	reader := &videoWSEventReader{
		ctx:         ctx,
		lease:       w.lease,
		timeout:     s.openAIWSReadTimeout(),
		limit:       resolveOpenAIVideoTurnResponseReadLimit(s.cfg),
		memory:      memory,
		replayBytes: int64(len(body)),
	}
	reason, err := reader.next(true)
	if err != nil {
		if classifyOpenAIWSReadFallbackReason(err) == "message_too_big" {
			return fallback("message_too_big")
		}
		return nil, err
	}
	if reason != "" {
		return fallback(reason)
	}
	// Never use the socket handshake request ID for billing: it can be
	// shared by multiple unrelated inspections.
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(reader),
	}, nil
}

// Adapt internal WS events to the bounded video SSE decoder. It already
// reconstructs missing output, merges partial usage, and checks policy errors.
type videoWSEventReader struct {
	ctx         context.Context
	lease       *openAIWSConnLease
	timeout     time.Duration
	limit       int64
	buf         bytes.Buffer
	terminal    bool
	memory      *openaivideo.WorkingLease
	replayBytes int64
}

func (r *videoWSEventReader) Read(p []byte) (int, error) {
	if r.buf.Len() == 0 && !r.terminal {
		if _, err := r.next(false); err != nil {
			return 0, err
		}
	}
	return r.buf.Read(p)
}

func (r *videoWSEventReader) next(first bool) (string, error) {
	message, err := r.lease.ReadMessageWithContextTimeout(r.ctx, r.timeout)
	if err != nil {
		return "", err
	}
	if int64(len(message)) > r.limit {
		return "", ErrUpstreamResponseBodyTooLarge
	}
	// The SSE decoder charges its own accumulated buffer. Also charge this
	// adapter's retained buffer and transient WS message against the turn.
	if r.memory != nil {
		peak := r.replayBytes + int64(r.buf.Cap()) + 3*int64(len(message)) + 1024
		if err := r.memory.SetTransformBytes(peak); err != nil {
			return "", err
		}
	}
	docs, split := splitOpenAIConcatenatedJSONDocuments(message)
	if !split {
		docs = [][]byte{message}
	}
	for _, doc := range docs {
		kind := gjson.GetBytes(doc, "type").String()
		if kind == "" || r.terminal {
			return "", errors.New("video_read: malformed WS response")
		}
		r.terminal = isOpenAIVideoTerminalSSEEvent(kind)
		r.buf.WriteString("data: ")
		if err := json.Compact(&r.buf, doc); err != nil {
			return "", err
		}
		r.buf.WriteString("\n\n")
		if first && !split && (kind == "error" || kind == "response.failed") {
			return videoWSReplayableRejection(doc), nil
		}
	}
	return "", nil
}

func videoWSReplayableRejection(doc []byte) string {
	if _, hasUsage := extractRawOpenAIUsageJSONObject(doc); hasUsage || gjson.GetBytes(doc, "response.output.0").Exists() {
		return ""
	}
	if blocked, _, _ := detectOpenAICyberPolicy(doc); blocked {
		return ""
	}
	code := firstNonEmpty(gjson.GetBytes(doc, "error.code").String(), gjson.GetBytes(doc, "response.error.code").String())
	switch code {
	case "previous_response_not_found", "websocket_connection_limit_reached", "websocket_message_too_large", "message_too_big":
		return code
	}
	return ""
}
