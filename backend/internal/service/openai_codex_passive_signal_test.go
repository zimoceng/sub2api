package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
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
