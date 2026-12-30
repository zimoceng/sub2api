package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/tidwall/gjson"
)

const (
	defaultCodexPassiveSignalTimeoutSec    = 3
	defaultCodexPassiveSignalQueueSize     = 256
	maxCodexPassiveSignalQueueSize         = 4096
	openAICodexPassiveSignalWorkers        = 4
	openAICodexPassiveSignalCloseDrainWait = 2 * time.Second
)

var codexPassiveSignalExcludedTokens = map[string]struct{}{
	"luna":       {},
	"image":      {},
	"dall":       {},
	"mini":       {},
	"nano":       {},
	"spark":      {},
	"audio":      {},
	"realtime":   {},
	"transcribe": {},
	"tts":        {},
	"whisper":    {},
	"embedding":  {},
}

var codexPassiveSignalAllowedHeaders = []string{
	"x-codex-safety-buffering-enabled",
	"x-codex-safety-buffering-faster-model",
	"x-codex-transport",
	"x-codex-upstream-transport",
	"x-tap-turn-timing",
	"x-codex-plan-type",
	"x-codex-turn-state",
	"x-codex-primary-used-percent",
	"x-codex-secondary-used-percent",
	"x-oai-request-id",
	"openai-processing-ms",
	"openai-organization",
	"x-envoy-upstream-service-time",
	"x-request-id",
	"cf-ray",
}

// openAICodexPassiveSignalPayload matches account-checker's
// POST /api/passive-signals/codex request contract.
type openAICodexPassiveSignalPayload struct {
	AccountID            int64             `json:"account_id"`
	Model                string            `json:"model"`
	ResponseHeaders      map[string]string `json:"response_headers,omitempty"`
	ObservedTopP         *float64          `json:"observed_top_p,omitempty"`
	ResponseModel        string            `json:"response_model,omitempty"`
	RequestSpecifiedTopP bool              `json:"request_specified_top_p"`
	Transport            string            `json:"transport,omitempty"`
	RequestID            string            `json:"request_id,omitempty"`
	Source               string            `json:"source"`
}

// shouldReportCodexPassiveSignalModel mirrors account-checker's zero-false-positive
// frontier model classification so non-applicable models (luna, mini/nano/spark,
// image, audio, etc.) never generate unnecessary webhook traffic.
func shouldReportCodexPassiveSignalModel(model string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if trimmed == "" {
		return false
	}
	trimmed = strings.TrimPrefix(trimmed, "openai/")
	if idx := strings.IndexByte(trimmed, ':'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	trimmed = strings.TrimSuffix(trimmed, "-fast")

	hasFrontier := false
	for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '/'
	}) {
		if seg == "" {
			continue
		}
		if _, excluded := codexPassiveSignalExcludedTokens[seg]; excluded {
			return false
		}
		if seg == "astra" || seg == "sol" {
			hasFrontier = true
		}
	}
	return hasFrontier
}

func extractCodexPassiveSignalHeaders(headers http.Header) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, 6)
	for _, key := range codexPassiveSignalAllowedHeaders {
		if val := strings.TrimSpace(headers.Get(key)); val != "" {
			out[key] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func requestBodyExplicitlySpecifiesTopP(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	val := gjson.GetBytes(body, "top_p")
	return val.Exists() && val.Type != gjson.Null
}

type openAICodexPassiveSignalReporter struct {
	endpointURL string
	token       string
	client      *http.Client

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	drainTimeout   time.Duration

	queue     chan openAICodexPassiveSignalPayload
	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func isCodexPassiveSignalCompactPath(rawPath string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(rawPath), "/")
	if trimmed == "" {
		return false
	}
	idx := strings.LastIndex(trimmed, "/responses")
	if idx < 0 {
		return false
	}
	suffix := trimmed[idx+len("/responses"):]
	return suffix == "/compact" || strings.HasPrefix(suffix, "/compact/")
}

func newOpenAICodexPassiveSignalReporter(cfg config.GatewayOpenAICodexPassiveSignalConfig) *openAICodexPassiveSignalReporter {
	endpointURL := strings.TrimSpace(cfg.EndpointURL)
	if !cfg.Enabled || endpointURL == "" {
		return nil
	}
	timeoutSec := cfg.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultCodexPassiveSignalTimeoutSec
	}
	if timeoutSec > 30 {
		timeoutSec = 30
	}
	queueSize := cfg.QueueSize
	if queueSize <= 0 {
		queueSize = defaultCodexPassiveSignalQueueSize
	}
	if queueSize > maxCodexPassiveSignalQueueSize {
		queueSize = maxCodexPassiveSignalQueueSize
	}
	transport := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	r := &openAICodexPassiveSignalReporter{
		endpointURL: endpointURL,
		token:       strings.TrimSpace(cfg.Token),
		client: &http.Client{
			Timeout:   time.Duration(timeoutSec) * time.Second,
			Transport: transport,
		},
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
		drainTimeout:   openAICodexPassiveSignalCloseDrainWait,
		queue:          make(chan openAICodexPassiveSignalPayload, queueSize),
	}
	for i := 0; i < openAICodexPassiveSignalWorkers; i++ {
		r.wg.Add(1)
		go r.worker()
	}
	return r
}

func (r *openAICodexPassiveSignalReporter) Enqueue(payload openAICodexPassiveSignalPayload) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return false
	}
	select {
	case r.queue <- payload:
		return true
	default:
		// Non-blocking drop on queue saturation: never back-pressure production forwarding.
		return false
	}
}

func (r *openAICodexPassiveSignalReporter) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.queue)
		r.mu.Unlock()

		done := make(chan struct{})
		go func() {
			r.wg.Wait()
			close(done)
		}()

		drainWait := r.drainTimeout
		if drainWait <= 0 {
			drainWait = openAICodexPassiveSignalCloseDrainWait
		}
		timer := time.NewTimer(drainWait)
		defer timer.Stop()

		select {
		case <-done:
			r.shutdownCancel()
		case <-timer.C:
			r.shutdownCancel()
			<-done
		}

		if r.client != nil {
			if tr, ok := r.client.Transport.(*http.Transport); ok && tr != nil {
				tr.CloseIdleConnections()
			}
		}
	})
}

func (r *openAICodexPassiveSignalReporter) worker() {
	defer r.wg.Done()
	for payload := range r.queue {
		if r.shutdownCtx.Err() != nil {
			return
		}
		r.sendOne(payload)
	}
}

func (r *openAICodexPassiveSignalReporter) sendOne(payload openAICodexPassiveSignalPayload) {
	if r.shutdownCtx.Err() != nil {
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	reqTimeout := r.client.Timeout
	if reqTimeout <= 0 {
		reqTimeout = defaultCodexPassiveSignalTimeoutSec * time.Second
	}
	ctx, cancel := context.WithTimeout(r.shutdownCtx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpointURL, bytes.NewReader(encoded))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set("X-Passive-Token", r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		logger.LegacyPrintf("service.openai_gateway", "[CodexPassiveSignal] report failed account_id=%d model=%s err=%v", payload.AccountID, payload.Model, err)
		return
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 400 {
		logger.LegacyPrintf("service.openai_gateway", "[CodexPassiveSignal] checker rejected signal account_id=%d model=%s status=%d", payload.AccountID, payload.Model, resp.StatusCode)
	}
}

func (s *OpenAIGatewayService) getCodexPassiveSignalReporter() *openAICodexPassiveSignalReporter {
	if s == nil || s.cfg == nil {
		return nil
	}
	passiveCfg := s.cfg.Gateway.OpenAICodexPassiveSignal
	if !passiveCfg.Enabled || strings.TrimSpace(passiveCfg.EndpointURL) == "" {
		return nil
	}
	s.openaiCodexPassiveSignalMu.Lock()
	defer s.openaiCodexPassiveSignalMu.Unlock()
	if s.openaiCodexPassiveSignalClosed {
		return nil
	}
	if s.openaiCodexPassiveSignal == nil {
		s.openaiCodexPassiveSignal = newOpenAICodexPassiveSignalReporter(passiveCfg)
	}
	return s.openaiCodexPassiveSignal
}

func (s *OpenAIGatewayService) closeCodexPassiveSignalReporter() {
	if s == nil {
		return
	}
	s.openaiCodexPassiveSignalMu.Lock()
	s.openaiCodexPassiveSignalClosed = true
	reporter := s.openaiCodexPassiveSignal
	s.openaiCodexPassiveSignal = nil
	s.openaiCodexPassiveSignalMu.Unlock()
	if reporter != nil {
		reporter.Close()
	}
}

// reportCodexPassiveSignal emits a non-blocking passive degradation observation
// for one completed 2xx OpenAI OAuth Codex turn. Safe to call on hot paths:
// immediately no-ops when disabled, non-Codex OAuth, shadow account, or
// non-frontier model.
func (s *OpenAIGatewayService) reportCodexPassiveSignal(
	account *Account,
	resp *http.Response,
	requestBody []byte,
	upstreamModel string,
	responseModel string,
	observedTopP *float64,
	transport string,
) {
	if s == nil || account == nil || resp == nil {
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	if resp.Request != nil && resp.Request.URL != nil && isCodexPassiveSignalCompactPath(resp.Request.URL.Path) {
		return
	}
	if !account.UsesOpenAICodexProtocol() || account.IsShadow() || account.ID <= 0 {
		return
	}
	reporter := s.getCodexPassiveSignalReporter()
	if reporter == nil {
		return
	}
	model := strings.TrimSpace(upstreamModel)
	if model == "" {
		model = strings.TrimSpace(responseModel)
	}
	if !shouldReportCodexPassiveSignalModel(model) {
		return
	}

	var topP *float64
	if observedTopP != nil && !math.IsNaN(*observedTopP) && !math.IsInf(*observedTopP, 0) {
		val := *observedTopP
		topP = &val
	}

	hdrs := extractCodexPassiveSignalHeaders(resp.Header)
	reqID := strings.TrimSpace(resp.Header.Get("x-request-id"))
	if reqID == "" {
		reqID = strings.TrimSpace(resp.Header.Get("x-oai-request-id"))
	}

	reporter.Enqueue(openAICodexPassiveSignalPayload{
		AccountID:            account.ID,
		Model:                model,
		ResponseHeaders:      hdrs,
		ObservedTopP:         topP,
		ResponseModel:        strings.TrimSpace(responseModel),
		RequestSpecifiedTopP: requestBodyExplicitlySpecifiesTopP(requestBody),
		Transport:            strings.TrimSpace(transport),
		RequestID:            reqID,
		Source:               "gateway",
	})
}
