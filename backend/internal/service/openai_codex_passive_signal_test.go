package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestShouldReportCodexPassiveSignalModel(t *testing.T) {
	for _, m := range []string{
		"gpt-6.3-astra",
		"openai/gpt-6.2-astra:high",
		"gpt-6.3-astra-fast",
		"gpt-6.2-sol",
		"gpt-6.1-sol",
	} {
		require.True(t, shouldReportCodexPassiveSignalModel(m), "expected frontier model %q to report", m)
	}
	for _, m := range []string{
		"",
		"gpt-6-luna",
		"gpt-5.6-luna",
		"gpt-6.3-astra-mini",
		"gpt-6.2-sol-nano",
		"gpt-5.4-spark",
		"gpt-image-1",
		"gpt-realtime-preview",
		"gpt-5.4",
	} {
		require.False(t, shouldReportCodexPassiveSignalModel(m), "expected non-frontier model %q to be excluded", m)
	}
}

func TestUpstreamResponseModelObserverCapturesTopP(t *testing.T) {
	obs := &upstreamResponseModelObserver{}

	// Non-terminal response.created captures initial top_p
	obs.ObserveOpenAI([]byte(`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6.3-astra","top_p":0.98}}`), "response.created")
	require.Equal(t, "gpt-6.3-astra", obs.Model())
	require.NotNil(t, obs.TopP())
	require.InDelta(t, 0.98, *obs.TopP(), 1e-6)

	// Delta frame without model does not disturb observed top_p
	obs.ObserveOpenAI([]byte(`{"type":"response.output_text.delta","delta":"hello"}`), "response.output_text.delta")
	require.NotNil(t, obs.TopP())
	require.InDelta(t, 0.98, *obs.TopP(), 1e-6)

	// Terminal response.completed overrides earlier non-terminal top_p if present
	obs.ObserveOpenAI([]byte(`{"type":"response.completed","response":{"id":"resp_1","model":"gpt-6.3-astra","top_p":1.0}}`), "response.completed")
	require.NotNil(t, obs.TopP())
	require.InDelta(t, 1.0, *obs.TopP(), 1e-6)

	// Non-streaming JSON response
	obs2 := &upstreamResponseModelObserver{}
	obs2.ObserveOpenAI([]byte(`{"id":"resp_2","model":"gpt-6.2-sol","top_p":0.98}`), "")
	require.Equal(t, "gpt-6.2-sol", obs2.Model())
	require.NotNil(t, obs2.TopP())
	require.InDelta(t, 0.98, *obs2.TopP(), 1e-6)
}

func TestExtractCodexPassiveSignalHeadersFiltersSensitiveHeaders(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Codex-Safety-Buffering-Enabled", "true")
	hdr.Set("X-Codex-Safety-Buffering-Faster-Model", "gpt-6-luna")
	hdr.Set("CF-Ray", "cf-999")
	hdr.Set("X-Request-ID", "req-abc")
	hdr.Set("Set-Cookie", "secret=should-never-leave")
	hdr.Set("Authorization", "Bearer top-secret")

	filtered := extractCodexPassiveSignalHeaders(hdr)
	require.Equal(t, "true", filtered["x-codex-safety-buffering-enabled"])
	require.Equal(t, "gpt-6-luna", filtered["x-codex-safety-buffering-faster-model"])
	require.Equal(t, "cf-999", filtered["cf-ray"])
	require.Equal(t, "req-abc", filtered["x-request-id"])
	require.NotContains(t, filtered, "set-cookie")
	require.NotContains(t, filtered, "authorization")
}

func TestOpenAIGatewayServiceReportCodexPassiveSignalAsyncDelivery(t *testing.T) {
	var (
		mu       sync.Mutex
		received []openAICodexPassiveSignalPayload
		tokens   []string
	)
	doneCh := make(chan struct{}, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { doneCh <- struct{}{} }()
		var payload openAICodexPassiveSignalPayload
		err := json.NewDecoder(r.Body).Decode(&payload)
		require.NoError(t, err)
		mu.Lock()
		received = append(received, payload)
		tokens = append(tokens, r.Header.Get("X-Passive-Token"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexPassiveSignal = config.GatewayOpenAICodexPassiveSignalConfig{
		Enabled:        true,
		EndpointURL:    srv.URL,
		Token:          "hook-secret-xyz",
		TimeoutSeconds: 2,
		QueueSize:      16,
	}
	svc := &OpenAIGatewayService{cfg: cfg}
	defer svc.CloseOpenAIWSPool()

	oauthAcc := &Account{
		ID:       42,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Cf-Ray":       []string{"ray-1"},
			"X-Request-Id": []string{"req-42"},
			"Set-Cookie":   []string{"private=1"},
		},
	}
	topP := 0.98

	// 1. Valid frontier OAuth Codex 2xx -> delivered asynchronously with X-Passive-Token
	svc.reportCodexPassiveSignal(oauthAcc, resp, []byte(`{"model":"gpt-6.3-astra","input":"hi"}`), "gpt-6.3-astra", "gpt-6.3-astra", &topP, "http")

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for passive signal delivery")
	}

	// 2. Non-frontier model (luna) & APIKey account & non-2xx MUST NOT emit
	svc.reportCodexPassiveSignal(oauthAcc, resp, []byte(`{"model":"gpt-6-luna"}`), "gpt-6-luna", "gpt-6-luna", &topP, "http")
	apiKeyAcc := &Account{ID: 43, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	svc.reportCodexPassiveSignal(apiKeyAcc, resp, []byte(`{"model":"gpt-6.3-astra"}`), "gpt-6.3-astra", "gpt-6.3-astra", &topP, "http")
	errResp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: resp.Header}
	svc.reportCodexPassiveSignal(oauthAcc, errResp, []byte(`{"model":"gpt-6.3-astra"}`), "gpt-6.3-astra", "gpt-6.3-astra", &topP, "http")

	// 3. Explicit top_p in request body sets RequestSpecifiedTopP=true
	svc.reportCodexPassiveSignal(oauthAcc, resp, []byte(`{"model":"gpt-6.3-astra","top_p":0.98}`), "gpt-6.3-astra", "gpt-6.3-astra", &topP, "http")
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second passive signal delivery")
	}

	svc.CloseOpenAIWSPool()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, received, 2)
	require.Equal(t, []string{"hook-secret-xyz", "hook-secret-xyz"}, tokens)

	require.Equal(t, int64(42), received[0].AccountID)
	require.Equal(t, "gpt-6.3-astra", received[0].Model)
	require.Equal(t, "gpt-6.3-astra", received[0].ResponseModel)
	require.NotNil(t, received[0].ObservedTopP)
	require.InDelta(t, 0.98, *received[0].ObservedTopP, 1e-6)
	require.False(t, received[0].RequestSpecifiedTopP)
	require.Equal(t, "http", received[0].Transport)
	require.Equal(t, "req-42", received[0].RequestID)
	require.Equal(t, "gateway", received[0].Source)
	require.NotContains(t, received[0].ResponseHeaders, "set-cookie")

	require.True(t, received[1].RequestSpecifiedTopP)
}

type passiveSignalTestUpstream struct {
	mu      sync.Mutex
	handler func(req *http.Request) (*http.Response, error)
}

func (u *passiveSignalTestUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	h := u.handler
	u.mu.Unlock()
	return h(req)
}

func (u *passiveSignalTestUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestOpenAICodexPassiveSignalCompactPathsExcludedInForwardAndPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var (
		mu       sync.Mutex
		received []openAICodexPassiveSignalPayload
		signalCh = make(chan struct{}, 8)
	)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p openAICodexPassiveSignalPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			mu.Lock()
			received = append(received, p)
			mu.Unlock()
			select {
			case signalCh <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer sink.Close()

	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexPassiveSignal = config.GatewayOpenAICodexPassiveSignalConfig{
		Enabled:        true,
		EndpointURL:    sink.URL,
		Token:          "tok-compact-test",
		TimeoutSeconds: 2,
		QueueSize:      16,
	}

	makeOAuthAccount := func(passthrough bool) *Account {
		extra := map[string]any{}
		if passthrough {
			extra["openai_passthrough"] = true
		}
		return &Account{
			ID:       77,
			Name:     "oauth-compact-test",
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "tok_compact_test",
				"chatgpt_account_id": "acct_compact_test",
			},
			Extra: extra,
		}
	}

	compactRespJSON := `{"id":"cmp_1","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"enc_abc"}],"usage":{"input_tokens":10,"output_tokens":5}}`
	normalSSE := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_ok","model":"gpt-6.3-astra","status":"completed","top_p":0.98,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n\n"

	upstream := &passiveSignalTestUpstream{
		handler: func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/compact") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    req,
					Header: http.Header{
						"Content-Type": []string{"application/json"},
						"Cf-Ray":       []string{"cf-compact-1"},
						"X-Request-Id": []string{"req-compact-1"},
					},
					Body: io.NopCloser(strings.NewReader(compactRespJSON)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    req,
				Header: http.Header{
					"Content-Type": []string{"text/event-stream"},
					"Cf-Ray":       []string{"cf-normal-1"},
					"X-Request-Id": []string{"req-normal-1"},
				},
				Body: io.NopCloser(strings.NewReader(normalSSE)),
			}, nil
		},
	}

	svc := &OpenAIGatewayService{
		cfg:          cfg,
		httpUpstream: upstream,
	}
	defer svc.CloseOpenAIWSPool()

	// 1. Forward path: /v1/responses/compact and /backend-api/codex/responses/compact MUST NOT emit passive signal
	for _, compactPath := range []string{"/v1/responses/compact", "/backend-api/codex/responses/compact"} {
		body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"compact me"}]}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, compactPath, bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		res, err := svc.Forward(context.Background(), c, makeOAuthAccount(false), body)
		require.NoError(t, err, "forward compact path %s", compactPath)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, rec.Code)
	}

	// 2. Passthrough path: /v1/responses/compact and /backend-api/codex/responses/compact MUST NOT emit passive signal
	for _, compactPath := range []string{"/v1/responses/compact", "/backend-api/codex/responses/compact"} {
		body := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"compact me"}]}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, compactPath, bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		res, err := svc.forwardOpenAIPassthrough(context.Background(), c, makeOAuthAccount(true), body, body, "gpt-6.3-astra", false, nil, false, time.Now())
		require.NoError(t, err, "passthrough compact path %s", compactPath)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, rec.Code)
	}

	// 3. Direct defensive guard on reportCodexPassiveSignal with compact resp.Request URL
	compactReq := httptest.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses/compact", nil)
	svc.reportCodexPassiveSignal(
		makeOAuthAccount(false),
		&http.Response{StatusCode: http.StatusOK, Request: compactReq, Header: http.Header{"Cf-Ray": []string{"cf-direct"}}},
		[]byte(`{"model":"gpt-6.3-astra"}`),
		"gpt-6.3-astra",
		"",
		nil,
		"http",
	)

	// 4. Positive control: non-compact /v1/responses passthrough DOES emit passive signal
	normalBody := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	recNorm := httptest.NewRecorder()
	cNorm, _ := gin.CreateTestContext(recNorm)
	cNorm.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(normalBody))
	cNorm.Request.Header.Set("Content-Type", "application/json")
	resNorm, err := svc.forwardOpenAIPassthrough(context.Background(), cNorm, makeOAuthAccount(true), normalBody, normalBody, "gpt-6.3-astra", false, nil, true, time.Now())
	require.NoError(t, err)
	require.NotNil(t, resNorm)

	select {
	case <-signalCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for positive-control passive signal")
	}

	svc.CloseOpenAIWSPool()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, received, 1, "only non-compact request should report passive signal; compact requests must never report")
	require.Equal(t, "req-normal-1", received[0].RequestID)
	require.Equal(t, "gpt-6.3-astra", received[0].Model)
}

func TestOpenAICodexPassiveSignalTransportNoProxyAndConcurrentWorkers(t *testing.T) {
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		allStarted  = make(chan struct{})
		releaseCh   = make(chan struct{})
		totalDone   atomic.Int32
		once        sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= openAICodexPassiveSignalWorkers {
			once.Do(func() { close(allStarted) })
		}
		select {
		case <-releaseCh:
		case <-time.After(3 * time.Second):
		}
		inFlight.Add(-1)
		totalDone.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Even when HTTP_PROXY points to an unreachable proxy, Transport.Proxy == nil must bypass it!
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	reporter := newOpenAICodexPassiveSignalReporter(config.GatewayOpenAICodexPassiveSignalConfig{
		Enabled:        true,
		EndpointURL:    srv.URL,
		Token:          "tok-workers",
		TimeoutSeconds: 3,
		QueueSize:      32,
	})
	require.NotNil(t, reporter)
	defer reporter.Close()

	tr, ok := reporter.client.Transport.(*http.Transport)
	require.True(t, ok, "reporter client must use dedicated *http.Transport")
	require.Nil(t, tr.Proxy, "Transport.Proxy must be nil so container HTTP_PROXY never hijacks internal checker push")
	require.Equal(t, 16, tr.MaxIdleConns)
	require.Equal(t, 16, tr.MaxIdleConnsPerHost)

	const totalRequests = openAICodexPassiveSignalWorkers * 2
	for i := 0; i < totalRequests; i++ {
		require.True(t, reporter.Enqueue(openAICodexPassiveSignalPayload{
			AccountID: int64(100 + i),
			Model:     "gpt-6.3-astra",
			Source:    "gateway",
		}))
	}

	select {
	case <-allStarted:
	case <-time.After(3 * time.Second):
		close(releaseCh)
		t.Fatalf("expected %d concurrent workers in flight, max observed=%d", openAICodexPassiveSignalWorkers, maxInFlight.Load())
	}
	close(releaseCh)
	reporter.Close()

	require.GreaterOrEqual(t, maxInFlight.Load(), int32(openAICodexPassiveSignalWorkers))
	require.Equal(t, int32(totalRequests), totalDone.Load())
}

func TestOpenAICodexPassiveSignalConcurrentGetAndCloseNoRaceOrLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexPassiveSignal = config.GatewayOpenAICodexPassiveSignalConfig{
		Enabled:        true,
		EndpointURL:    srv.URL,
		Token:          "tok-race",
		TimeoutSeconds: 2,
		QueueSize:      64,
	}

	// 1. Close BEFORE first getCodexPassiveSignalReporter -> must return nil and never start workers
	svcPreClosed := &OpenAIGatewayService{cfg: cfg}
	svcPreClosed.closeCodexPassiveSignalReporter()
	require.Nil(t, svcPreClosed.getCodexPassiveSignalReporter())
	svcPreClosed.closeCodexPassiveSignalReporter()

	// 2. Interleaved high-concurrency get + enqueue + close must never race or panic
	for round := 0; round < 5; round++ {
		svc := &OpenAIGatewayService{cfg: cfg}
		var wg sync.WaitGroup
		start := make(chan struct{})

		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for j := 0; j < 20; j++ {
					if r := svc.getCodexPassiveSignalReporter(); r != nil {
						r.Enqueue(openAICodexPassiveSignalPayload{
							AccountID: int64(id + 1),
							Model:     "gpt-6.3-astra",
							Source:    "gateway",
						})
					}
				}
			}(g)
		}
		for c := 0; c < 4; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				svc.closeCodexPassiveSignalReporter()
			}()
		}

		close(start)
		wg.Wait()

		// After close, subsequent get MUST stay nil (no post-close worker leak)
		require.Nil(t, svc.getCodexPassiveSignalReporter())
	}
}

func TestBufferedCompatResponsesObserveTopP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{ID: 55, Name: "oauth-compat", Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	t.Run("chat_buffered_terminal_top_p_overrides_created", func(t *testing.T) {
		sse := "event: response.created\n" +
			`data: {"type":"response.created","response":{"id":"resp_c1","model":"gpt-6.3-astra","status":"in_progress","top_p":0.98}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_c1","model":"gpt-6.3-astra","status":"completed","top_p":1.0,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-chat-1"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}

		result, err := (&OpenAIGatewayService{}).handleChatBufferedStreamingResponse(
			resp, c, account, "gpt-6.3-astra", "gpt-6.3-astra", "gpt-6.3-astra", time.Now(),
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		topP := observedUpstreamResponseTopP(c)
		require.NotNil(t, topP)
		require.InDelta(t, 1.0, *topP, 1e-6)
	})

	t.Run("chat_buffered_preserves_created_top_p_when_terminal_omits_it", func(t *testing.T) {
		sse := "event: response.created\n" +
			`data: {"type":"response.created","response":{"id":"resp_c2","model":"gpt-6.3-astra","status":"in_progress","top_p":1.0}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_c2","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-chat-2"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}

		result, err := (&OpenAIGatewayService{}).handleChatBufferedStreamingResponse(
			resp, c, account, "gpt-6.3-astra", "gpt-6.3-astra", "gpt-6.3-astra", time.Now(),
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		topP := observedUpstreamResponseTopP(c)
		require.NotNil(t, topP)
		require.InDelta(t, 1.0, *topP, 1e-6)
	})

	t.Run("anthropic_buffered_captures_terminal_and_created_top_p", func(t *testing.T) {
		sse := "event: response.created\n" +
			`data: {"type":"response.created","response":{"id":"resp_m1","model":"gpt-6.3-astra","status":"in_progress","top_p":0.98}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_m1","model":"gpt-6.3-astra","status":"completed","top_p":1.0,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-msg-1"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}

		result, err := (&OpenAIGatewayService{}).handleAnthropicBufferedStreamingResponse(
			resp, c, account, "gpt-6.3-astra", "gpt-6.3-astra", "gpt-6.3-astra", time.Now(),
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		topP := observedUpstreamResponseTopP(c)
		require.NotNil(t, topP)
		require.InDelta(t, 1.0, *topP, 1e-6)
	})

	t.Run("anthropic_buffered_preserves_created_top_p_when_terminal_omits_it", func(t *testing.T) {
		sse := "event: response.created\n" +
			`data: {"type":"response.created","response":{"id":"resp_m2","model":"gpt-6.3-astra","status":"in_progress","top_p":0.98}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_m2","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-msg-2"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}

		result, err := (&OpenAIGatewayService{}).handleAnthropicBufferedStreamingResponse(
			resp, c, account, "gpt-6.3-astra", "gpt-6.3-astra", "gpt-6.3-astra", time.Now(),
		)
		require.NoError(t, err)
		require.NotNil(t, result)
		topP := observedUpstreamResponseTopP(c)
		require.NotNil(t, topP)
		require.InDelta(t, 0.98, *topP, 1e-6)
	})
}

func TestOpenAICodexPassiveSignalCloseCancelsHungDownstreamQuickly(t *testing.T) {
	var (
		started    atomic.Int32
		allBlocked = make(chan struct{})
		releaseSrv = make(chan struct{})
		once       sync.Once
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started.Add(1) >= openAICodexPassiveSignalWorkers {
			once.Do(func() { close(allBlocked) })
		}
		select {
		case <-r.Context().Done():
			return
		case <-releaseSrv:
			return
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	defer close(releaseSrv)

	reporter := newOpenAICodexPassiveSignalReporter(config.GatewayOpenAICodexPassiveSignalConfig{
		Enabled:        true,
		EndpointURL:    srv.URL,
		Token:          "tok-hung-close",
		TimeoutSeconds: 10,
		QueueSize:      64,
	})
	require.NotNil(t, reporter)

	// Fill more items than worker count so both in-flight requests and queued items exist
	for i := 0; i < openAICodexPassiveSignalWorkers*4; i++ {
		require.True(t, reporter.Enqueue(openAICodexPassiveSignalPayload{
			AccountID: int64(500 + i),
			Model:     "gpt-6.3-astra",
			Source:    "gateway",
		}))
	}

	select {
	case <-allBlocked:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for workers to enter hung downstream handler (started=%d)", started.Load())
	}

	startClose := time.Now()
	reporter.Close()
	elapsed := time.Since(startClose)

	require.LessOrEqual(t, elapsed, 3*time.Second, "Close() must cancel hung checker requests within drain grace period (~2s), took %v", elapsed)
	require.GreaterOrEqual(t, elapsed, 1500*time.Millisecond, "Close() should grant drain grace window before hard cancel, took %v", elapsed)
}
