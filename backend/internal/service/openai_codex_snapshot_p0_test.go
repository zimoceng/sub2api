//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexSnapshotThrottle_StateAwareRules(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	throttle := newAccountWriteThrottle(30 * time.Second)
	accountID := int64(42001)

	metrics := func(u5h, u7d float64) codexSnapshotMetrics {
		return codexSnapshotMetrics{
			has5h:    true,
			used5h:   u5h,
			has7d:    true,
			used7d:   u7d,
			thresh5h: 65,
			thresh7d: 85,
		}
	}
	beginAndCommit := func(now time.Time, m codexSnapshotMetrics) bool {
		job := &codexSnapshotPersistJob{accountID: accountID, metrics: m, now: now}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accountID, now, m, job)
		if accepted && startWorker {
			next := throttle.FinishCodexSnapshot(accountID, job, nil)
			require.Nil(t, next)
		}
		return accepted
	}

	// 1. First write always passes.
	require.True(t, beginAndCommit(t0, metrics(42, 30)), "first snapshot must persist")

	// 2. Identical watermark within 30s is throttled (no DB write storm).
	require.False(t, beginAndCommit(t0.Add(5*time.Second), metrics(42, 30)), "identical watermark within 30s must be throttled")

	// 3. Sub-spike (+4%) below threshold is throttled.
	require.False(t, beginAndCommit(t0.Add(6*time.Second), metrics(46, 30)), "+4% below threshold must be throttled")

	// 4. Cumulative spike vs last committed (+6% >= 5%) penetrates immediately.
	require.True(t, beginAndCommit(t0.Add(7*time.Second), metrics(48, 30)), "+6% over committed baseline must penetrate")

	// 5. Direct >=5% spike (48 -> 53) penetrates immediately.
	require.True(t, beginAndCommit(t0.Add(8*time.Second), metrics(53, 30)), "+5% spike must penetrate")

	// 6. Regular 30s interval passes even when watermark is unchanged.
	require.True(t, beginAndCommit(t0.Add(39*time.Second), metrics(53, 30)), "30s elapsed must refresh snapshot")

	// 7. Advance to 62% (+9% spike).
	require.True(t, beginAndCommit(t0.Add(40*time.Second), metrics(62, 30)))

	// 8. Crossing effective threshold (62 -> 66, delta=4 < 5, threshold=65) penetrates immediately.
	require.True(t, beginAndCommit(t0.Add(41*time.Second), metrics(66, 30)), "crossing threshold 65 must penetrate")

	// 9. Identical watermark while above threshold (66 -> 66) is throttled (prevents write storm).
	require.False(t, beginAndCommit(t0.Add(42*time.Second), metrics(66, 30)), "flat watermark above threshold must not cause write storm")

	// 10. Rising further in danger zone (66 -> 67, delta=1, both >= 65) penetrates immediately.
	require.True(t, beginAndCommit(t0.Add(43*time.Second), metrics(67, 30)), "rising watermark in danger zone must penetrate")
	require.True(t, beginAndCommit(t0.Add(44*time.Second), metrics(72, 30)), "continuing rise in danger zone must penetrate")

	// 11. Stale lower reading (72 -> 70, drop=2 < 20) does NOT overwrite higher committed watermark.
	require.False(t, beginAndCommit(t0.Add(45*time.Second), metrics(70, 30)), "small downward jitter must be throttled")

	// 12. DB failure must NOT pollute committed baseline: next identical reading penetrates immediately.
	failMetrics := metrics(75, 30)
	failJob := &codexSnapshotPersistJob{accountID: accountID, metrics: failMetrics, now: t0.Add(46 * time.Second)}
	accepted, startWorker := throttle.TryBeginCodexSnapshot(accountID, failJob.now, failMetrics, failJob)
	require.True(t, accepted)
	require.True(t, startWorker)
	require.Nil(t, throttle.FinishCodexSnapshot(accountID, failJob, errors.New("db timeout")))
	// Because 75 failed to commit, committed baseline is still 72 -> 75 penetrates again!
	require.True(t, beginAndCommit(t0.Add(47*time.Second), metrics(75, 30)), "failed DB write must not poison lastPersisted")

	// 13. Window reset drop >= 20% (75 -> 0) penetrates immediately.
	require.True(t, beginAndCommit(t0.Add(48*time.Second), metrics(0, 30)), "window reset drop >=20% must penetrate immediately")

	// 14. In-flight coalescing: concurrent identical reading ignored, urgent higher reading coalesced sequentially.
	job1 := &codexSnapshotPersistJob{accountID: accountID, metrics: metrics(58, 30), now: t0.Add(49 * time.Second), updates: map[string]any{"codex_5h_used_percent": 58.0}}
	accepted, startWorker = throttle.TryBeginCodexSnapshot(accountID, job1.now, job1.metrics, job1)
	require.True(t, accepted)
	require.True(t, startWorker)

	// Identical reading while job1 is in-flight -> deduplicated.
	dupJob := &codexSnapshotPersistJob{accountID: accountID, metrics: metrics(58, 30), now: t0.Add(50 * time.Second)}
	accepted, startWorker = throttle.TryBeginCodexSnapshot(accountID, dupJob.now, dupJob.metrics, dupJob)
	require.False(t, accepted)
	require.False(t, startWorker)

	// Threshold crossing while job1 is in-flight -> accepted & coalesced into pending (no concurrent DB writer).
	job2 := &codexSnapshotPersistJob{accountID: accountID, metrics: metrics(66, 30), now: t0.Add(51 * time.Second), updates: map[string]any{"codex_5h_used_percent": 66.0}, thresholdBreached: true}
	accepted, startWorker = throttle.TryBeginCodexSnapshot(accountID, job2.now, job2.metrics, job2)
	require.True(t, accepted)
	require.False(t, startWorker, "must coalesce into single per-account worker to prevent out-of-order DB writes")

	// Finishing job1 pops job2 next.
	next := throttle.FinishCodexSnapshot(accountID, job1, nil)
	require.NotNil(t, next)
	require.Equal(t, 66.0, next.metrics.used5h)
	require.True(t, next.thresholdBreached)
	require.Nil(t, throttle.FinishCodexSnapshot(accountID, next, nil))
}

type codexP0AccountRepoStub struct {
	AccountRepository
	mu                sync.Mutex
	accounts          map[int64]*Account
	updateExtraErrSeq []error
	updateExtraCh     chan map[string]any
	tempUnschedCh     chan time.Time
	tempUnschedReason string
	updateExtraCalls  atomic.Int64
	tempUnschedCalls  atomic.Int64
	getByIDCalls      atomic.Int64
}

func newCodexP0AccountRepoStub(accounts ...*Account) *codexP0AccountRepoStub {
	m := make(map[int64]*Account, len(accounts))
	for _, a := range accounts {
		cp := *a
		if a.Extra != nil {
			cp.Extra = make(map[string]any, len(a.Extra))
			for k, v := range a.Extra {
				cp.Extra[k] = v
			}
		}
		m[a.ID] = &cp
	}
	return &codexP0AccountRepoStub{
		accounts:      m,
		updateExtraCh: make(chan map[string]any, 16),
		tempUnschedCh: make(chan time.Time, 16),
	}
}

func (r *codexP0AccountRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	r.getByIDCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	cp := *a
	if a.Extra != nil {
		cp.Extra = make(map[string]any, len(a.Extra))
		for k, v := range a.Extra {
			cp.Extra[k] = v
		}
	}
	return &cp, nil
}

func (r *codexP0AccountRepoStub) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.updateExtraCalls.Add(1)
	r.mu.Lock()
	var err error
	if len(r.updateExtraErrSeq) > 0 {
		err = r.updateExtraErrSeq[0]
		r.updateExtraErrSeq = r.updateExtraErrSeq[1:]
	}
	if err == nil {
		if a, ok := r.accounts[id]; ok {
			if a.Extra == nil {
				a.Extra = make(map[string]any, len(updates))
			}
			for k, v := range updates {
				a.Extra[k] = v
			}
		}
	}
	r.mu.Unlock()

	cp := make(map[string]any, len(updates))
	for k, v := range updates {
		cp[k] = v
	}
	if err == nil {
		r.updateExtraCh <- cp
	}
	return err
}

func (r *codexP0AccountRepoStub) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	r.tempUnschedCalls.Add(1)
	r.mu.Lock()
	if a, ok := r.accounts[id]; ok {
		u := until
		a.TempUnschedulableUntil = &u
		a.TempUnschedulableReason = reason
	}
	r.tempUnschedReason = reason
	r.mu.Unlock()
	r.tempUnschedCh <- until
	return nil
}

func (r *codexP0AccountRepoStub) SetRateLimited(context.Context, int64, time.Time) error { return nil }
func (r *codexP0AccountRepoStub) SetError(context.Context, int64, string) error          { return nil }
func (r *codexP0AccountRepoStub) ClearRateLimit(context.Context, int64) error            { return nil }
func (r *codexP0AccountRepoStub) SetOverloaded(context.Context, int64, time.Time) error  { return nil }

func makeCodexLimitHeaders(used5h, used7d string) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	h.Set("x-codex-secondary-used-percent", used5h)
	h.Set("x-codex-secondary-window-minutes", "300")
	h.Set("x-codex-secondary-reset-after-seconds", "7200")
	h.Set("x-codex-primary-used-percent", used7d)
	h.Set("x-codex-primary-window-minutes", "10080")
	h.Set("x-codex-primary-reset-after-seconds", "432000")
	return h
}

func newP0CodexGatewayService(t *testing.T, repo *codexP0AccountRepoStub, upstream HTTPUpstream, globalThresholdJSON string) *OpenAIGatewayService {
	t.Helper()
	accountSchedulingThresholdsSF.Forget(SettingKeyAccountSchedulingThresholds)
	accountSchedulingThresholdsCache.Store(&cachedAccountSchedulingThresholds{})

	settingsRepo := newMockSettingRepo()
	if globalThresholdJSON != "" {
		settingsRepo.data[SettingKeyAccountSchedulingThresholds] = globalThresholdJSON
	}
	cfg := &config.Config{}
	settingSvc := NewSettingService(settingsRepo, cfg)
	rl := NewRateLimitService(repo, nil, cfg, nil, nil)
	rl.SetSettingService(settingSvc)

	svc := &OpenAIGatewayService{
		accountRepo:           repo,
		cfg:                   cfg,
		rateLimitService:      rl,
		settingService:        settingSvc,
		httpUpstream:          upstream,
		codexSnapshotThrottle: newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval),
	}
	rl.SetAccountRuntimeBlocker(svc)
	return svc
}

func TestUpdateCodexUsageSnapshot_ThresholdBreachProactivelyLocksAndSurvivesCancel(t *testing.T) {
	account := &Account{
		ID:          51001,
		Name:        "plus-51001",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":       "tok-51001",
			"chatgpt_account_id": "acct-51001",
		},
		Extra: map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
		},
	}
	repo := newCodexP0AccountRepoStub(account)
	svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

	// 1. 7d=68% with 5h=30%: must persist snapshot, must NOT falsely lock 7d under global 65 (P0-3).
	snapSafe := ParseCodexRateLimitHeaders(makeCodexLimitHeaders("30", "68"))
	svc.updateCodexUsageSnapshotForAccount(context.Background(), account, snapSafe)
	select {
	case updates := <-repo.updateExtraCh:
		require.Equal(t, 30.0, updates["codex_5h_used_percent"])
		require.Equal(t, 68.0, updates["codex_7d_used_percent"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial UpdateExtra")
	}
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "7d=68% below per-window 85% must not runtime-block")
	require.Zero(t, repo.tempUnschedCalls.Load(), "7d=68% below per-window 85% must not set temp_unschedulable")

	// 2. 5h crosses 65% -> 66% within 30s with a parent ctx that is immediately cancelled:
	//    - must penetrate 30s throttle immediately
	//    - must synchronously runtime-block in memory
	//    - must persist UpdateExtra + proactively trigger ApplyAccountSchedulingThreshold -> SetTempUnschedulable
	reqCtx, cancel := context.WithCancel(context.Background())
	snapBreach := ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "68"))
	svc.updateCodexUsageSnapshotForAccount(reqCtx, account, snapBreach)
	cancel()

	require.True(t, svc.isOpenAIAccountRuntimeBlocked(account), "breaching 5h threshold must synchronously runtime-block account")

	select {
	case updates := <-repo.updateExtraCh:
		require.Equal(t, 66.0, updates["codex_5h_used_percent"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for breach UpdateExtra despite cancelled parent ctx")
	}

	select {
	case until := <-repo.tempUnschedCh:
		require.True(t, until.After(time.Now().Add(time.Hour)), "temp_unschedulable_until should reflect 5h reset window")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proactive ApplyAccountSchedulingThreshold -> SetTempUnschedulable")
	}
	require.Equal(t, int64(1), repo.tempUnschedCalls.Load())
}

func TestUpdateCodexUsageSnapshot_DBFailureDoesNotPoisonThrottle(t *testing.T) {
	account := &Account{
		ID:          51002,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Extra:       map[string]any{"auto_pause_5h_threshold": 0.65},
	}
	repo := newCodexP0AccountRepoStub(account)
	repo.updateExtraErrSeq = []error{errors.New("transient pg timeout")}
	svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

	snap := ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40"))
	svc.updateCodexUsageSnapshotForAccount(context.Background(), account, snap)

	// Wait until the failed first UpdateExtra finishes.
	require.Eventually(t, func() bool {
		return repo.updateExtraCalls.Load() == 1
	}, 2*time.Second, 10*time.Millisecond)
	// Ensure throttle worker finished releasing inFlight.
	require.Eventually(t, func() bool {
		svc.codexSnapshotThrottle.mu.Lock()
		defer svc.codexSnapshotThrottle.mu.Unlock()
		e := svc.codexSnapshotThrottle.codexByID[account.ID]
		return e != nil && !e.inFlight && !e.hasLast
	}, 2*time.Second, 10*time.Millisecond)

	// Next call with identical 66% must NOT be throttled and must succeed + trigger temp_unschedulable.
	svc.updateCodexUsageSnapshotForAccount(context.Background(), account, snap)
	select {
	case updates := <-repo.updateExtraCh:
		require.Equal(t, 66.0, updates["codex_5h_used_percent"])
	case <-time.After(2 * time.Second):
		t.Fatal("retry after DB error should penetrate throttle and succeed")
	}
	select {
	case <-repo.tempUnschedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("retry should trigger proactive ApplyAccountSchedulingThreshold")
	}
}

type blockingStreamHTTPUpstream struct {
	headers http.Header
	body    io.ReadCloser
}

func (u *blockingStreamHTTPUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     u.headers.Clone(),
		Body:       u.body,
	}, nil
}

func (u *blockingStreamHTTPUpstream) DoWithTLS(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(nil, "", 0, 0)
}

func TestOpenAIHTTP200HeadersUpdateSnapshotBeforeStreamCompletes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const sseDonePayload = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_p0_1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\ndata: [DONE]\n\n"

	newTestAccount := func(id int64, passthrough bool) *Account {
		extra := map[string]any{
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
		}
		if passthrough {
			extra["openai_oauth_passthrough"] = true
		}
		return &Account{
			ID:          id,
			Name:        "codex-oauth-p0",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Credentials: map[string]any{
				"access_token":       "tok-p0",
				"chatgpt_account_id": "acct-p0",
			},
			Extra: extra,
		}
	}

	t.Run("Forward updates snapshot and locks account before SSE body finishes", func(t *testing.T) {
		pr, pw := io.Pipe()
		account := newTestAccount(52001, false)
		repo := newCodexP0AccountRepoStub(account)
		upstream := &blockingStreamHTTPUpstream{
			headers: makeCodexLimitHeaders("66", "40"),
			body:    pr,
		}
		svc := newP0CodexGatewayService(t, repo, upstream, `{"openai":65}`)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		reqBody := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello"}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
		c.Request.Header.Set("Content-Type", "application/json")

		doneCh := make(chan error, 1)
		go func() {
			_, err := svc.Forward(c.Request.Context(), c, account, reqBody)
			doneCh <- err
		}()

		// BEFORE a single SSE byte is written to pw, HTTP 200 headers must already
		// have persisted the snapshot AND locked the account!
		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 66.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("Forward did not persist codex snapshot upon HTTP 200 headers before stream ended")
		}
		select {
		case <-repo.tempUnschedCh:
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("Forward did not trigger ApplyAccountSchedulingThreshold upon HTTP 200 headers")
		}
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))

		// Stream is still blocked — Forward must not have returned yet.
		select {
		case err := <-doneCh:
			t.Fatalf("Forward returned unexpectedly before pipe closed: err=%v", err)
		default:
		}

		// Now finish the stream and confirm clean completion with no duplicate writes.
		_, err := io.WriteString(pw, sseDonePayload)
		require.NoError(t, err)
		require.NoError(t, pw.Close())

		select {
		case err := <-doneCh:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("Forward did not finish after stream closed")
		}
		require.Equal(t, int64(1), repo.updateExtraCalls.Load(), "must not duplicate UpdateExtra after stream ends")
	})

	t.Run("Passthrough updates snapshot and locks account before SSE body finishes", func(t *testing.T) {
		pr, pw := io.Pipe()
		account := newTestAccount(52002, true)
		repo := newCodexP0AccountRepoStub(account)
		upstream := &blockingStreamHTTPUpstream{
			headers: makeCodexLimitHeaders("67", "42"),
			body:    pr,
		}
		svc := newP0CodexGatewayService(t, repo, upstream, `{"openai":65}`)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		reqBody := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello"}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
		c.Request.Header.Set("Content-Type", "application/json")

		doneCh := make(chan error, 1)
		go func() {
			_, err := svc.Forward(c.Request.Context(), c, account, reqBody)
			doneCh <- err
		}()

		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 67.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("Passthrough did not persist codex snapshot upon HTTP 200 headers before stream ended")
		}
		select {
		case <-repo.tempUnschedCh:
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("Passthrough did not trigger ApplyAccountSchedulingThreshold upon HTTP 200 headers")
		}
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))

		_, err := io.WriteString(pw, sseDonePayload)
		require.NoError(t, err)
		require.NoError(t, pw.Close())

		select {
		case err := <-doneCh:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("Passthrough did not finish after stream closed")
		}
		require.Equal(t, int64(1), repo.updateExtraCalls.Load())
	})

	t.Run("WS HTTP bridge updates snapshot and locks account before SSE body finishes", func(t *testing.T) {
		pr, pw := io.Pipe()
		account := newTestAccount(52003, false)
		repo := newCodexP0AccountRepoStub(account)
		upstream := &blockingStreamHTTPUpstream{
			headers: makeCodexLimitHeaders("68", "44"),
			body:    pr,
		}
		svc := newP0CodexGatewayService(t, repo, upstream, `{"openai":65}`)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/openai/v1/responses", nil)
		payload := []byte(`{"type":"response.create","model":"gpt-5.4","input":"hello"}`)

		doneCh := make(chan error, 1)
		go func() {
			_, err := svc.proxyOpenAIWSHTTPBridgeTurn(
				c.Request.Context(), c, account, "tok-p0",
				payload, len(payload), "gpt-5.4", "", "", "", "", 1, nil,
				func([]byte) error { return nil },
			)
			doneCh <- err
		}()

		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 68.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("WS HTTP bridge did not persist codex snapshot upon HTTP 200 headers before stream ended")
		}
		select {
		case <-repo.tempUnschedCh:
		case <-time.After(2 * time.Second):
			_ = pw.Close()
			t.Fatal("WS HTTP bridge did not trigger ApplyAccountSchedulingThreshold upon HTTP 200 headers")
		}
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))

		_, err := io.WriteString(pw, sseDonePayload)
		require.NoError(t, err)
		require.NoError(t, pw.Close())

		select {
		case err := <-doneCh:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("WS HTTP bridge did not finish after stream closed")
		}
		require.Equal(t, int64(1), repo.updateExtraCalls.Load())
	})
}

func TestRecheckOpenAIAccountSchedulableLatest(t *testing.T) {
	now := time.Now().UTC()
	futureReset := now.Add(2 * time.Hour).Format(time.RFC3339)
	future7dReset := now.Add(5 * 24 * time.Hour).Format(time.RFC3339)

	makeAcc := func(id int64, schedulable bool, extra map[string]any) *Account {
		return &Account{
			ID:          id,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: schedulable,
			Extra:       extra,
		}
	}

	t.Run("rejects account disabled in DB since selection", func(t *testing.T) {
		staleSelected := makeAcc(53001, true, nil)
		dbDisabled := makeAcc(53001, false, nil)
		repo := newCodexP0AccountRepoStub(dbDisabled)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), staleSelected)
		require.False(t, ok)
		require.Nil(t, latest)
		require.Equal(t, "not_schedulable", reason)
	})

	t.Run("rejects account crossing 5h quota auto-pause in DB since selection", func(t *testing.T) {
		staleSelected := makeAcc(53002, true, map[string]any{"codex_5h_used_percent": 30.0, "auto_pause_5h_threshold": 0.65})
		dbOver := makeAcc(53002, true, map[string]any{
			"codex_usage_updated_at":  now.Format(time.RFC3339),
			"codex_5h_used_percent":   66.0,
			"codex_5h_reset_at":       futureReset,
			"auto_pause_5h_threshold": 0.65,
		})
		repo := newCodexP0AccountRepoStub(dbOver)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":100}`)

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), staleSelected)
		require.False(t, ok)
		require.Nil(t, latest)
		require.Equal(t, "quota_auto_pause_5h", reason)
	})

	t.Run("rejects account crossing scheduling threshold in DB and sets temp_unschedulable", func(t *testing.T) {
		staleSelected := makeAcc(53003, true, nil)
		dbOver := makeAcc(53003, true, map[string]any{
			"codex_usage_updated_at": now.Format(time.RFC3339),
			"codex_5h_used_percent":  66.0,
			"codex_5h_reset_at":      futureReset,
		})
		repo := newCodexP0AccountRepoStub(dbOver)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), staleSelected)
		require.False(t, ok)
		require.Nil(t, latest)
		require.Equal(t, "scheduling_threshold", reason)
		require.Equal(t, int64(1), repo.tempUnschedCalls.Load())
	})

	t.Run("allows 7d=68% when per-window auto_pause_7d_threshold=0.85 under global 65", func(t *testing.T) {
		dbHealthy := makeAcc(53004, true, map[string]any{
			"codex_usage_updated_at":  now.Format(time.RFC3339),
			"codex_5h_used_percent":   30.0,
			"codex_5h_reset_at":       futureReset,
			"codex_7d_used_percent":   68.0,
			"codex_7d_reset_at":       future7dReset,
			"auto_pause_5h_threshold": 0.65,
			"auto_pause_7d_threshold": 0.85,
		})
		repo := newCodexP0AccountRepoStub(dbHealthy)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), dbHealthy)
		require.True(t, ok)
		require.NotNil(t, latest)
		require.Empty(t, reason)
		require.Zero(t, repo.tempUnschedCalls.Load())
	})

	t.Run("rejects in-memory runtime-blocked account before DB refresh", func(t *testing.T) {
		acc := makeAcc(53005, true, nil)
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)
		svc.BlockAccountScheduling(acc, time.Now().Add(time.Minute), "account_scheduling_threshold")

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), acc)
		require.False(t, ok)
		require.Nil(t, latest)
		require.Equal(t, "runtime_blocked", reason)
		require.Zero(t, repo.getByIDCalls.Load(), "in-memory runtime block should short-circuit without DB query")
	})
}
