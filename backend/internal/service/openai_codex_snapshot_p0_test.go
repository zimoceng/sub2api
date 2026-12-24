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
	updateExtraPanic  atomic.Bool
	getByIDErrByID    map[int64]error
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
	if err, ok := r.getByIDErrByID[id]; ok && err != nil {
		return nil, err
	}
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
	if r.updateExtraPanic.Swap(false) {
		panic("simulated repo panic during UpdateExtra")
	}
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
func (r *codexP0AccountRepoStub) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.accounts[id]; ok {
		a.Schedulable = schedulable
	}
	return nil
}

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

	t.Run("L-2 canceled context returns false without warning or ok=true", func(t *testing.T) {
		acc := makeAcc(53006, true, nil)
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(ctx, acc)
		require.False(t, ok)
		require.Nil(t, latest)
		require.Equal(t, "context_canceled", reason)
		require.Zero(t, repo.getByIDCalls.Load(), "canceled context must fail closed immediately")
	})

	t.Run("L-2 spark shadow falls back to schedulerSnapshot when parent DB GetByID fails transiently", func(t *testing.T) {
		parentID := int64(53007)
		parent := makeAcc(parentID, true, nil)
		parent.Credentials = map[string]any{"access_token": "tok-parent"}
		shadow := makeAcc(53008, true, nil)
		shadow.ParentAccountID = &parentID
		shadow.QuotaDimension = QuotaDimensionSpark

		repo := newCodexP0AccountRepoStub(parent, shadow)
		repo.getByIDErrByID = map[int64]error{
			parentID: errors.New("transient pg connection reset"),
		}
		snapCache := &codexP0SchedulerCacheStub{
			accounts: map[int64]*Account{parentID: parent},
		}
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":100}`)
		svc.schedulerSnapshot = NewSchedulerSnapshotService(snapCache, nil, repo, nil, &config.Config{})

		latest, ok, reason := svc.RecheckOpenAIAccountSchedulableLatest(context.Background(), shadow)
		require.True(t, ok, "healthy spark shadow must fall back to schedulerSnapshot on transient parent DB error, got reason=%q", reason)
		require.NotNil(t, latest)
		require.Empty(t, reason)
	})

	t.Run("Low-2 parentAccountLookup returns nil when GetByID returns (nil, nil) without stale cache fallback", func(t *testing.T) {
		parentID := int64(53009)
		staleCachedParent := makeAcc(parentID, true, nil)
		staleCachedParent.Credentials = map[string]any{"access_token": "tok-parent"}
		repo := &codexP0NilAccountRepoStub{}
		snapCache := &codexP0SchedulerCacheStub{
			accounts: map[int64]*Account{parentID: staleCachedParent},
		}
		svc := newP0CodexGatewayService(t, newCodexP0AccountRepoStub(), nil, `{"openai":100}`)
		svc.accountRepo = repo
		svc.schedulerSnapshot = NewSchedulerSnapshotService(snapCache, nil, repo, nil, &config.Config{})

		got := svc.parentAccountLookup(context.Background())(parentID)
		require.Nil(t, got, "GetByID returning (nil, nil) must not fall back to stale schedulerSnapshot")
	})
}

type codexP0NilAccountRepoStub struct {
	AccountRepository
}

func (*codexP0NilAccountRepoStub) GetByID(context.Context, int64) (*Account, error) {
	return nil, nil
}

type codexP0SchedulerCacheStub struct {
	SchedulerCache
	accounts map[int64]*Account
}

func (c *codexP0SchedulerCacheStub) GetAccount(_ context.Context, accountID int64) (*Account, error) {
	if a, ok := c.accounts[accountID]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, nil
}

func TestCodexSnapshotThrottle_H3MonotonicMergeAndResetAtGuard(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	reset5hV1 := t0.Add(3 * time.Hour)
	reset5hV2 := t0.Add(8 * time.Hour)
	reset7dV1 := t0.Add(5 * 24 * time.Hour)

	makeUpdates := func(u5h float64, r5h time.Time, u7d float64, r7d time.Time, at time.Time) map[string]any {
		return map[string]any{
			"codex_5h_used_percent":             u5h,
			"codex_5h_reset_at":                 r5h.Format(time.RFC3339),
			"codex_5h_window_minutes":           300,
			"codex_secondary_used_percent":      u5h,
			"codex_secondary_window_minutes":    300,
			"codex_7d_used_percent":             u7d,
			"codex_7d_reset_at":                 r7d.Format(time.RFC3339),
			"codex_7d_window_minutes":           10080,
			"codex_primary_used_percent":        u7d,
			"codex_primary_window_minutes":      10080,
			"codex_usage_updated_at":            at.Format(time.RFC3339),
		}
	}
	makeMetrics := func(u5h float64, r5h time.Time, u7d float64, r7d time.Time) codexSnapshotMetrics {
		return codexSnapshotMetrics{
			has5h:     true,
			used5h:    u5h,
			resetAt5h: r5h,
			has7d:     true,
			used7d:    u7d,
			resetAt7d: r7d,
			thresh5h:  65,
			thresh7d:  85,
		}
	}

	t.Run("same-window >=20% drop is rejected while genuine resetAt rollover penetrates", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 54001

		m1 := makeMetrics(80, reset5hV1, 30, reset7dV1)
		j1 := &codexSnapshotPersistJob{accountID: accID, metrics: m1, now: t0, updates: makeUpdates(80, reset5hV1, 30, reset7dV1, t0)}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, m1, j1)
		require.True(t, accepted)
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, j1, nil))

		// Late out-of-order response from the SAME 5h window (jitter 30s <= 1m) with -25% drop must NOT bypass.
		mLate := makeMetrics(55, reset5hV1.Add(30*time.Second), 30, reset7dV1)
		jLate := &codexSnapshotPersistJob{accountID: accID, metrics: mLate, now: t0.Add(2 * time.Second)}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jLate.now, mLate, jLate)
		require.False(t, accepted, "same-window >=20% drop must NOT be treated as reset")
		require.False(t, startWorker)

		// Genuine rollover (resetAt advanced by +5h > 1m) with drop 80 -> 5 MUST penetrate.
		mReset := makeMetrics(5, reset5hV2, 30, reset7dV1)
		jReset := &codexSnapshotPersistJob{accountID: accID, metrics: mReset, now: t0.Add(3 * time.Second), updates: makeUpdates(5, reset5hV2, 30, reset7dV1, t0.Add(3*time.Second))}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jReset.now, mReset, jReset)
		require.True(t, accepted, "genuine window reset with resetAt advanced >1m must penetrate")
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, jReset, nil))
	})

	t.Run("pending merge preserves 5h high watermark when late 5h=62% arrives with 7d +6% spike", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 54002

		// Job 1 in-flight at 5h=50%, 7d=30%.
		m1 := makeMetrics(50, reset5hV1, 30, reset7dV1)
		j1 := &codexSnapshotPersistJob{accountID: accID, metrics: m1, now: t0, updates: makeUpdates(50, reset5hV1, 30, reset7dV1, t0)}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, m1, j1)
		require.True(t, accepted)
		require.True(t, startWorker)

		// Job 2 coalesces into pending with 5h=80%, 7d=30% (breached!).
		m2 := makeMetrics(80, reset5hV1, 30, reset7dV1)
		j2 := &codexSnapshotPersistJob{
			accountID:         accID,
			metrics:           m2,
			now:               t0.Add(1 * time.Second),
			updates:           makeUpdates(80, reset5hV1, 30, reset7dV1, t0.Add(1*time.Second)),
			thresholdBreached: true,
		}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, j2.now, m2, j2)
		require.True(t, accepted)
		require.False(t, startWorker)

		// Job 3 arrives out-of-order with SAME-WINDOW lower 5h=62% and rising 7d=36% (+6% spike!).
		m3 := makeMetrics(62, reset5hV1, 36, reset7dV1)
		j3 := &codexSnapshotPersistJob{
			accountID: accID,
			metrics:   m3,
			now:       t0.Add(2 * time.Second),
			updates:   makeUpdates(62, reset5hV1, 36, reset7dV1, t0.Add(2*time.Second)),
		}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, j3.now, m3, j3)
		require.True(t, accepted)
		require.False(t, startWorker)

		// Popping pending after j1 finishes must retain 5h=80% (canonical + secondary raw) AND absorb 7d=36% (canonical + primary raw).
		next := throttle.FinishCodexSnapshot(accID, j1, nil)
		require.NotNil(t, next)
		require.Equal(t, 80.0, next.metrics.used5h)
		require.Equal(t, 36.0, next.metrics.used7d)
		require.Equal(t, 80.0, next.updates["codex_5h_used_percent"])
		require.Equal(t, 80.0, next.updates["codex_secondary_used_percent"])
		require.Equal(t, 36.0, next.updates["codex_7d_used_percent"])
		require.Equal(t, 36.0, next.updates["codex_primary_used_percent"])
		require.True(t, next.thresholdBreached, "preserved 5h=80% breach must remain true")

		// Now a genuine 5h reset (resetAt advanced +5h) coalesces into pending and replaces 5h=80% with 2%.
		mReset := makeMetrics(2, reset5hV2, 36, reset7dV1)
		jReset := &codexSnapshotPersistJob{
			accountID: accID,
			metrics:   mReset,
			now:       t0.Add(3 * time.Second),
			updates:   makeUpdates(2, reset5hV2, 36, reset7dV1, t0.Add(3*time.Second)),
		}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jReset.now, mReset, jReset)
		require.True(t, accepted)
		require.False(t, startWorker)

		afterReset := throttle.FinishCodexSnapshot(accID, next, nil)
		require.NotNil(t, afterReset)
		require.Equal(t, 2.0, afterReset.metrics.used5h)
		require.Equal(t, 2.0, afterReset.updates["codex_5h_used_percent"])
		require.Equal(t, 2.0, afterReset.updates["codex_secondary_used_percent"])
		require.Nil(t, throttle.FinishCodexSnapshot(accID, afterReset, nil))
	})

	t.Run("first pending sanitizes regressed 5h against inFlight high watermark", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 54003

		m1 := makeMetrics(80, reset5hV1, 30, reset7dV1)
		j1 := &codexSnapshotPersistJob{accountID: accID, metrics: m1, now: t0, updates: makeUpdates(80, reset5hV1, 30, reset7dV1, t0)}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, m1, j1)
		require.True(t, accepted)
		require.True(t, startWorker)

		// First pending arrives with stale same-window 5h=62% and rising 7d=36%.
		m2 := makeMetrics(62, reset5hV1, 36, reset7dV1)
		j2 := &codexSnapshotPersistJob{accountID: accID, metrics: m2, now: t0.Add(1 * time.Second), updates: makeUpdates(62, reset5hV1, 36, reset7dV1, t0.Add(1*time.Second))}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, j2.now, m2, j2)
		require.True(t, accepted)
		require.False(t, startWorker)

		next := throttle.FinishCodexSnapshot(accID, j1, nil)
		require.NotNil(t, next)
		require.NotContains(t, next.updates, "codex_5h_used_percent", "regressed 5h keys must be stripped so DB high watermark is not overwritten")
		require.NotContains(t, next.updates, "codex_secondary_used_percent")
		require.Equal(t, 36.0, next.updates["codex_7d_used_percent"])
		require.False(t, next.metrics.has5h, "stripped window must clear has5h instead of forging baseline")
		require.Zero(t, next.metrics.used5h)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, next, nil))
		throttle.mu.Lock()
		require.Equal(t, 80.0, throttle.codexByID[accID].last5h, "committed 5h watermark from j1 must remain intact")
		require.Equal(t, 36.0, throttle.codexByID[accID].last7d)
		throttle.mu.Unlock()
	})

	t.Run("L-2 evict throttles >4096 map scans by minimum interval", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		staleAt := t0.Add(-10 * time.Minute)
		for i := int64(1); i <= 4097; i++ {
			throttle.codexByID[i] = &codexSnapshotThrottleEntry{
				hasLast:         true,
				lastPersistTime: staleAt,
			}
		}
		// Trigger first evict at t0.
		m := makeMetrics(10, reset5hV1, 10, reset7dV1)
		j := &codexSnapshotPersistJob{accountID: 99999, metrics: m, now: t0}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(99999, t0, m, j)
		require.True(t, accepted)
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(99999, j, nil))
		require.Equal(t, t0, throttle.lastCodexEvictAt)
		require.Less(t, len(throttle.codexByID), 10)

		// Repopulate >4096 stale entries and invoke again 5s later (< 30s): evict must be throttled!
		for i := int64(1); i <= 4097; i++ {
			throttle.codexByID[i] = &codexSnapshotThrottleEntry{
				hasLast:         true,
				lastPersistTime: staleAt,
			}
		}
		j2 := &codexSnapshotPersistJob{accountID: 99998, metrics: m, now: t0.Add(5 * time.Second)}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(99998, j2.now, m, j2)
		require.True(t, accepted)
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(99998, j2, nil))
		require.Greater(t, len(throttle.codexByID), 4096, "evict scan must be throttled within 30s")
	})
}

func TestUpdateCodexUsageSnapshot_H1AutoResetPenetrationAndL2DisabledNoFallback(t *testing.T) {
	now := time.Now().UTC()

	t.Run("H-1 auto_reset_credit threshold penetrates 30s throttle even when ordinary auto_pause is disabled", func(t *testing.T) {
		acc := &Account{
			ID:          55001,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				"auto_pause_5h_disabled":                 true,
				"auto_pause_7d_disabled":                 true,
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
				OpenAIAutoResetCreditStateExtraKey: map[string]any{
					"status":          OpenAIAutoResetStatusAvailable,
					"available_count": 2,
					"checked_at":      now.Format(time.RFC3339),
				},
			},
		}
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":100}`)

		t5h, t7d := svc.resolveEffectiveCodexSnapshotThresholds(context.Background(), acc, now)
		require.Equal(t, 90.0, t5h)
		require.Equal(t, 95.0, t7d)

		// First persist at 88%.
		svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("88", "40")), now)
		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 88.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial 88% persist")
		}

		// Crossing 90% (+2% < 5% spike) within 5s must penetrate throttle immediately.
		svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("90", "40")), now.Add(5*time.Second))
		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 90.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			t.Fatal("crossing auto-reset credit threshold 90% must penetrate 30s throttle")
		}
	})

	t.Run("L-2 when admin disables all thresholds and auto_reset is off, resolveEffectiveCodexSnapshotThresholds returns 0", func(t *testing.T) {
		acc := &Account{
			ID:          55002,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
		}
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":100}`)

		t5h, t7d := svc.resolveEffectiveCodexSnapshotThresholds(context.Background(), acc, now)
		require.Equal(t, 0.0, t5h, "disabled thresholds must not fabricate hardcoded 65 fallback")
		require.Equal(t, 0.0, t7d, "disabled thresholds must not fabricate hardcoded 85 fallback")
	})
}

func TestUpdateCodexUsageSnapshot_H2ShortBridgeLockAndFreshDBReload(t *testing.T) {
	t.Run("DB failure only holds <=10s bridge lock and never a multi-hour ghost lock", func(t *testing.T) {
		acc := &Account{
			ID:          56001,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra:       map[string]any{"auto_pause_5h_threshold": 0.65},
		}
		repo := newCodexP0AccountRepoStub(acc)
		repo.updateExtraErrSeq = []error{errors.New("pg down")}
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		before := time.Now()
		svc.updateCodexUsageSnapshotForAccount(context.Background(), acc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40")))

		require.Eventually(t, func() bool {
			return repo.updateExtraCalls.Load() == 1
		}, 2*time.Second, 10*time.Millisecond)

		rawUntil, ok := svc.openaiAccountRuntimeBlockUntil.Load(acc.ID)
		require.True(t, ok, "short bridge lock should be present immediately")
		blockUntil, ok := rawUntil.(time.Time)
		require.True(t, ok)
		require.True(t, blockUntil.After(before), "bridge lock should be in the future")
		require.LessOrEqual(t, blockUntil.Sub(before), openAICodexThresholdBridgeBlockDuration+2*time.Second,
			"bridge lock must stay <=10s and NEVER lock for 5h/7d reset window")
		require.Zero(t, repo.tempUnschedCalls.Load(), "DB failure must not call SetTempUnschedulable")
	})

	t.Run("async GetByID observes admin raised threshold from 0.65 to 0.90 and skips TempUnschedulable + clears bridge lock", func(t *testing.T) {
		staleCallerAcc := &Account{
			ID:          56002,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra:       map[string]any{"auto_pause_5h_threshold": 0.65},
		}
		freshDBAcc := &Account{
			ID:          56002,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			Extra:       map[string]any{"auto_pause_5h_threshold": 0.90},
		}
		repo := newCodexP0AccountRepoStub(freshDBAcc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

		svc.updateCodexUsageSnapshotForAccount(context.Background(), staleCallerAcc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40")))

		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 66.0, updates["codex_5h_used_percent"])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for UpdateExtra")
		}
		require.Eventually(t, func() bool {
			return repo.getByIDCalls.Load() >= 1 && !svc.isOpenAIAccountRuntimeBlocked(staleCallerAcc)
		}, 2*time.Second, 10*time.Millisecond, "worker must reload DB via GetByID, skip TempUnschedulable, and clear short bridge lock")
		require.Zero(t, repo.tempUnschedCalls.Load(), "admin raised threshold to 0.90 so 66% must NOT persist TempUnschedulable")
	})

	t.Run("admin SetAccountSchedulable(true) clears runtime bridge block", func(t *testing.T) {
		acc := &Account{
			ID:          56003,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: false,
		}
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)
		svc.BlockAccountScheduling(acc, time.Now().Add(openAICodexThresholdBridgeBlockDuration), "account_scheduling_threshold_bridge")
		require.True(t, svc.isOpenAIAccountRuntimeBlocked(acc))

		admin := &adminServiceImpl{accountRepo: repo, runtimeBlocker: svc}
		updated, err := admin.SetAccountSchedulable(context.Background(), acc.ID, true)
		require.NoError(t, err)
		require.True(t, updated.Schedulable)
		require.False(t, svc.isOpenAIAccountRuntimeBlocked(acc), "SetAccountSchedulable(true) must clear runtime bridge lock")
	})
}

func TestUpdateCodexUsageSnapshot_L2WorkerPanicRecoveryReleasesInFlight(t *testing.T) {
	acc := &Account{
		ID:          57001,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Extra:       map[string]any{"auto_pause_5h_threshold": 0.65},
	}
	repo := newCodexP0AccountRepoStub(acc)
	repo.updateExtraPanic.Store(true)
	svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

	snap := ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40"))
	svc.updateCodexUsageSnapshotForAccount(context.Background(), acc, snap)

	require.Eventually(t, func() bool {
		svc.codexSnapshotThrottle.mu.Lock()
		defer svc.codexSnapshotThrottle.mu.Unlock()
		e := svc.codexSnapshotThrottle.codexByID[acc.ID]
		return e != nil && !e.inFlight && !e.hasLast
	}, 2*time.Second, 10*time.Millisecond, "worker panic must recover, release inFlight, and not commit last watermark")

	// Next call after panic recovery must persist cleanly without hanging.
	svc.updateCodexUsageSnapshotForAccount(context.Background(), acc, snap)
	select {
	case updates := <-repo.updateExtraCh:
		require.Equal(t, 66.0, updates["codex_5h_used_percent"])
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot write after worker panic recovery must succeed")
	}
}

func TestOpenAIPassthrough_M2APIKeyIgnoresCodexLimitHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	apiKeyAcc := &Account{
		ID:          58001,
		Name:        "openai-apikey-passthrough",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"api_key": "sk-test-passthrough",
		},
		Extra: map[string]any{
			"openai_passthrough": true,
		},
	}
	repo := newCodexP0AccountRepoStub(apiKeyAcc)
	upstream := &blockingStreamHTTPUpstream{
		headers: makeCodexLimitHeaders("95", "95"),
		body:    io.NopCloser(bytes.NewBufferString("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_apikey_1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\ndata: [DONE]\n\n")),
	}
	svc := newP0CodexGatewayService(t, repo, upstream, `{"openai":65}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello"}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	_, err := svc.Forward(c.Request.Context(), c, apiKeyAcc, reqBody)
	require.NoError(t, err)
	require.Zero(t, repo.updateExtraCalls.Load(), "APIKey passthrough must NOT write codex snapshot from upstream x-codex-* headers")
	require.Zero(t, repo.tempUnschedCalls.Load(), "APIKey passthrough must NOT be locked by upstream x-codex-* headers")
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(apiKeyAcc))
}

func TestCloneAccountWithCodexUpdates_M3ClearsStaleResetAfterSeconds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	account := &Account{
		ID:       59001,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra: map[string]any{
			"codex_usage_updated_at":       now.Add(-4 * time.Hour).Format(time.RFC3339),
			"codex_5h_used_percent":        80.0,
			"codex_5h_reset_at":            now.Add(-5 * time.Minute).Format(time.RFC3339),
			"codex_5h_reset_after_seconds": 7200,
		},
	}

	updates := map[string]any{
		"codex_usage_updated_at": now.Format(time.RFC3339),
		"codex_5h_used_percent":  70.0,
	}
	cloned := cloneAccountWithCodexUpdates(account, updates, now)
	require.NotNil(t, cloned)
	require.NotContains(t, cloned.Extra, "codex_5h_reset_at")
	require.NotContains(t, cloned.Extra, "codex_5h_reset_after_seconds")
	_, hasReset := openAICodexWindowResetAt(cloned.Extra, "5h")
	require.False(t, hasReset, "stale reset_after_seconds must not synthesize a fake future reset_at")
}

func TestUpdateCodexUsageSnapshot_High1_AutoResetPendingDefersHardLock(t *testing.T) {
	now := time.Now().UTC()

	for _, tc := range []struct {
		name  string
		state any
	}{
		{name: "nil credit state", state: nil},
		{
			name: "stale credit state",
			state: map[string]any{
				"status":          OpenAIAutoResetStatusAvailable,
				"available_count": 2,
				"checked_at":      now.Add(-2 * time.Hour).Format(time.RFC3339),
			},
		},
		{
			name: "checking credit state",
			state: map[string]any{
				"status":     OpenAIAutoResetStatusChecking,
				"checked_at": now.Add(-15 * time.Second).Format(time.RFC3339),
			},
		},
		{
			name: "failed credit state",
			state: map[string]any{
				"status":     OpenAIAutoResetStatusFailed,
				"checked_at": now.Add(-time.Minute).Format(time.RFC3339),
				"error_code": "RESET_CREDIT_QUERY_FAILED",
			},
		},
	} {
		t.Run("pending "+tc.name+" does not persist multi-hour TempUnschedulableUntil on 5h=66%", func(t *testing.T) {
			extra := map[string]any{
				"auto_pause_5h_threshold":                0.65,
				"auto_pause_7d_threshold":                0.85,
				OpenAIAutoResetCreditEnabledExtraKey:     true,
				OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
				OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
			}
			if tc.state != nil {
				extra[OpenAIAutoResetCreditStateExtraKey] = tc.state
			}
			acc := &Account{
				ID:          61001,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Extra:       extra,
			}
			repo := newCodexP0AccountRepoStub(acc)
			svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

			svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40")), now)
			select {
			case updates := <-repo.updateExtraCh:
				require.Equal(t, 66.0, updates["codex_5h_used_percent"])
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for UpdateExtra")
			}
			require.Eventually(t, func() bool {
				return repo.getByIDCalls.Load() >= 1
			}, 2*time.Second, 10*time.Millisecond)
			require.Zero(t, repo.tempUnschedCalls.Load(), "pending auto-reset state (%s) must NOT persist TempUnschedulableUntil", tc.name)
			// Reversible soft pause must still protect scheduling during credit check.
			latest, err := repo.GetByID(context.Background(), acc.ID)
			require.NoError(t, err)
			paused, pauseDec := shouldAutoPauseOpenAIAccountByQuota(context.Background(), latest)
			require.True(t, paused)
			require.Equal(t, "quota_auto_reset_credit_check_5h", pauseDec.reason)
		})
	}

	for _, tc := range []struct {
		name  string
		state map[string]any
	}{
		{
			name: "fresh no_credit",
			state: map[string]any{
				"status":          OpenAIAutoResetStatusNoCredit,
				"available_count": 0,
				"checked_at":      now.Add(-time.Minute).Format(time.RFC3339),
			},
		},
		{
			name: "fresh available with zero count",
			state: map[string]any{
				"status":          OpenAIAutoResetStatusAvailable,
				"available_count": 0,
				"checked_at":      now.Add(-time.Minute).Format(time.RFC3339),
			},
		},
	} {
		t.Run(tc.name+" immediately persists TempUnschedulableUntil on 5h=66%", func(t *testing.T) {
			acc := &Account{
				ID:          61002,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				Extra: map[string]any{
					"auto_pause_5h_threshold":                0.65,
					"auto_pause_7d_threshold":                0.85,
					OpenAIAutoResetCreditEnabledExtraKey:     true,
					OpenAIAutoResetCredit5hThresholdExtraKey: 0.90,
					OpenAIAutoResetCredit7dThresholdExtraKey: 0.95,
					OpenAIAutoResetCreditStateExtraKey:       tc.state,
				},
			}
			repo := newCodexP0AccountRepoStub(acc)
			svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

			svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40")), now)
			select {
			case <-repo.tempUnschedCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("expected TempUnschedulableUntil to be persisted immediately for %s", tc.name)
			}
			require.Equal(t, int64(1), repo.tempUnschedCalls.Load())
		})
	}
}

func TestCodexSnapshot_High2_CrossOrientationMergeAndDualShortStrip(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	reset5h := t0.Add(3 * time.Hour)
	reset7d := t0.Add(5 * 24 * time.Hour)

	t.Run("cross-orientation merge existing(primary=7d,secondary=5h) + incoming(primary=5h,secondary=7d)", func(t *testing.T) {
		t.Parallel()
		existing := &codexSnapshotPersistJob{
			accountID: 62001,
			now:       t0,
			metrics: codexSnapshotMetrics{
				has5h: true, used5h: 80, resetAt5h: reset5h,
				has7d: true, used7d: 30, resetAt7d: reset7d,
				thresh5h: 65, thresh7d: 85,
			},
			updates: map[string]any{
				"codex_5h_used_percent":                80.0,
				"codex_5h_reset_after_seconds":         7200,
				"codex_5h_window_minutes":              300,
				"codex_5h_reset_at":                    reset5h.Format(time.RFC3339),
				"codex_7d_used_percent":                30.0,
				"codex_7d_reset_after_seconds":         432000,
				"codex_7d_window_minutes":              10080,
				"codex_7d_reset_at":                    reset7d.Format(time.RFC3339),
				"codex_primary_used_percent":           30.0,
				"codex_primary_reset_after_seconds":    432000,
				"codex_primary_window_minutes":         10080,
				"codex_secondary_used_percent":         80.0,
				"codex_secondary_reset_after_seconds":  7200,
				"codex_secondary_window_minutes":       300,
				"codex_primary_over_secondary_percent": 37.5,
				"codex_usage_updated_at":               t0.Format(time.RFC3339),
			},
		}
		incoming := &codexSnapshotPersistJob{
			accountID: 62001,
			now:       t0.Add(2 * time.Second),
			metrics: codexSnapshotMetrics{
				has5h: true, used5h: 62, resetAt5h: reset5h,
				has7d: true, used7d: 42, resetAt7d: reset7d,
				thresh5h: 65, thresh7d: 85,
			},
			updates: map[string]any{
				"codex_5h_used_percent":                62.0,
				"codex_5h_reset_after_seconds":         7100,
				"codex_5h_window_minutes":              300,
				"codex_5h_reset_at":                    reset5h.Format(time.RFC3339),
				"codex_7d_used_percent":                42.0,
				"codex_7d_reset_after_seconds":         431900,
				"codex_7d_window_minutes":              10080,
				"codex_7d_reset_at":                    reset7d.Format(time.RFC3339),
				"codex_primary_used_percent":           62.0,
				"codex_primary_reset_after_seconds":    7100,
				"codex_primary_window_minutes":         300,
				"codex_secondary_used_percent":         42.0,
				"codex_secondary_reset_after_seconds":  431900,
				"codex_secondary_window_minutes":       10080,
				"codex_primary_over_secondary_percent": 147.6,
				"codex_usage_updated_at":               t0.Add(2 * time.Second).Format(time.RFC3339),
			},
		}

		// take5h=false (keep existing 5h=80), take7d=true (take incoming 7d=42).
		// Target orientation adopts incoming (primary=5h, secondary=7d).
		merged := mergeCodexSnapshotPersistJobs(existing, incoming)
		require.NotNil(t, merged)
		require.Equal(t, 80.0, merged.updates["codex_5h_used_percent"])
		require.Equal(t, 300, merged.updates["codex_5h_window_minutes"])
		require.Equal(t, 7200, merged.updates["codex_5h_reset_after_seconds"])
		require.Equal(t, 42.0, merged.updates["codex_7d_used_percent"])
		require.Equal(t, 10080, merged.updates["codex_7d_window_minutes"])
		require.Equal(t, 431900, merged.updates["codex_7d_reset_after_seconds"])

		// Primary slot must be remapped cleanly to existing's 5h=80, secondary slot to incoming's 7d=42.
		require.Equal(t, 80.0, merged.updates["codex_primary_used_percent"])
		require.Equal(t, 300, merged.updates["codex_primary_window_minutes"])
		require.Equal(t, 7200, merged.updates["codex_primary_reset_after_seconds"])
		require.Equal(t, 42.0, merged.updates["codex_secondary_used_percent"])
		require.Equal(t, 10080, merged.updates["codex_secondary_window_minutes"])
		require.Equal(t, 431900, merged.updates["codex_secondary_reset_after_seconds"])
		require.NotContains(t, merged.updates, "codex_primary_over_secondary_percent", "spliced windows must drop stale primary/secondary ratio")

		// Opposite take split (take5h=true, take7d=false) must also stay conflict-free.
		incomingHigher5h := *incoming
		incomingHigher5h.metrics.used5h = 88
		incomingHigher5h.metrics.used7d = 20
		incomingHigher5h.updates = map[string]any{
			"codex_5h_used_percent":                88.0,
			"codex_5h_reset_after_seconds":         7000,
			"codex_5h_window_minutes":              300,
			"codex_5h_reset_at":                    reset5h.Format(time.RFC3339),
			"codex_7d_used_percent":                20.0,
			"codex_7d_reset_after_seconds":         431800,
			"codex_7d_window_minutes":              10080,
			"codex_7d_reset_at":                    reset7d.Format(time.RFC3339),
			"codex_primary_used_percent":           88.0,
			"codex_primary_reset_after_seconds":    7000,
			"codex_primary_window_minutes":         300,
			"codex_secondary_used_percent":         20.0,
			"codex_secondary_reset_after_seconds":  431800,
			"codex_secondary_window_minutes":       10080,
			"codex_primary_over_secondary_percent": 440.0,
			"codex_usage_updated_at":               t0.Add(3 * time.Second).Format(time.RFC3339),
		}
		merged2 := mergeCodexSnapshotPersistJobs(existing, &incomingHigher5h)
		require.Equal(t, 88.0, merged2.updates["codex_5h_used_percent"])
		require.Equal(t, 88.0, merged2.updates["codex_primary_used_percent"])
		require.Equal(t, 300, merged2.updates["codex_primary_window_minutes"])
		require.Equal(t, 30.0, merged2.updates["codex_7d_used_percent"])
		require.Equal(t, 30.0, merged2.updates["codex_secondary_used_percent"])
		require.Equal(t, 10080, merged2.updates["codex_secondary_window_minutes"])
		require.Equal(t, 432000, merged2.updates["codex_secondary_reset_after_seconds"])
		require.NotContains(t, merged2.updates, "codex_primary_over_secondary_percent")
	})

	t.Run("dual short windows (120m/300m) stripped together leave zero primary/secondary/canonical remnants", func(t *testing.T) {
		t.Parallel()
		job := &codexSnapshotPersistJob{
			accountID: 62002,
			now:       t0,
			metrics: codexSnapshotMetrics{
				has5h: true, used5h: 40, resetAt5h: reset5h,
				has7d: true, used7d: 25, resetAt7d: reset7d,
			},
			updates: map[string]any{
				"codex_5h_used_percent":                40.0,
				"codex_5h_reset_after_seconds":         3600,
				"codex_5h_window_minutes":              120,
				"codex_5h_reset_at":                    reset5h.Format(time.RFC3339),
				"codex_7d_used_percent":                25.0,
				"codex_7d_reset_after_seconds":         7200,
				"codex_7d_window_minutes":              300,
				"codex_7d_reset_at":                    reset7d.Format(time.RFC3339),
				"codex_primary_used_percent":           40.0,
				"codex_primary_reset_after_seconds":    3600,
				"codex_primary_window_minutes":         120,
				"codex_secondary_used_percent":         25.0,
				"codex_secondary_reset_after_seconds":  7200,
				"codex_secondary_window_minutes":       300,
				"codex_primary_over_secondary_percent": 160.0,
				"codex_usage_updated_at":               t0.Format(time.RFC3339),
			},
		}

		sanitizeRegressedCodexWindowAgainstBase(job, true, 70, reset5h, true, 50, reset7d)

		require.False(t, job.metrics.has5h)
		require.False(t, job.metrics.has7d)
		require.Zero(t, job.metrics.used5h)
		require.Zero(t, job.metrics.used7d)
		for _, k := range []string{
			"codex_5h_used_percent", "codex_5h_reset_after_seconds", "codex_5h_window_minutes", "codex_5h_reset_at",
			"codex_7d_used_percent", "codex_7d_reset_after_seconds", "codex_7d_window_minutes", "codex_7d_reset_at",
			"codex_primary_used_percent", "codex_primary_reset_after_seconds", "codex_primary_window_minutes",
			"codex_secondary_used_percent", "codex_secondary_reset_after_seconds", "codex_secondary_window_minutes",
			"codex_primary_over_secondary_percent",
		} {
			require.NotContains(t, job.updates, k, "key %s must be completely removed when both dual-short windows are stripped", k)
		}
	})
}

func TestCodexSnapshotThrottle_High3_BaselineSanitizeAndNoFalseCommit(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	reset5h := t0.Add(3 * time.Hour)
	reset7d := t0.Add(5 * 24 * time.Hour)

	makeUpdates := func(u5h, u7d float64, at time.Time) map[string]any {
		return map[string]any{
			"codex_5h_used_percent":          u5h,
			"codex_5h_reset_at":              reset5h.Format(time.RFC3339),
			"codex_5h_window_minutes":        300,
			"codex_secondary_used_percent":   u5h,
			"codex_secondary_window_minutes": 300,
			"codex_7d_used_percent":          u7d,
			"codex_7d_reset_at":              reset7d.Format(time.RFC3339),
			"codex_7d_window_minutes":        10080,
			"codex_primary_used_percent":     u7d,
			"codex_primary_window_minutes":   10080,
			"codex_usage_updated_at":         at.Format(time.RFC3339),
		}
	}
	makeMetrics := func(u5h, u7d float64) codexSnapshotMetrics {
		return codexSnapshotMetrics{
			has5h: true, used5h: u5h, resetAt5h: reset5h,
			has7d: true, used7d: u7d, resetAt7d: reset7d,
			thresh5h: 65, thresh7d: 85,
		}
	}

	t.Run("path A: inFlight(5h=80,7d=30) + pending(7d-only=40) + incoming(5h=50,7d=46) never persists regressed 5h=50", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 63001

		mInFlight := makeMetrics(80, 30)
		jInFlight := &codexSnapshotPersistJob{accountID: accID, metrics: mInFlight, now: t0, updates: makeUpdates(80, 30, t0)}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, mInFlight, jInFlight)
		require.True(t, accepted)
		require.True(t, startWorker)

		// First pending has regressed 5h=55 and rising 7d=40 -> sanitized to 7d-only pending.
		mPend1 := makeMetrics(55, 40)
		jPend1 := &codexSnapshotPersistJob{accountID: accID, metrics: mPend1, now: t0.Add(time.Second), updates: makeUpdates(55, 40, t0.Add(time.Second))}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jPend1.now, mPend1, jPend1)
		require.True(t, accepted)
		require.False(t, startWorker)

		// Second incoming while pending!=nil has regressed 5h=50 (below inFlight 80!) and rising 7d=46.
		mPend2 := makeMetrics(50, 46)
		jPend2 := &codexSnapshotPersistJob{accountID: accID, metrics: mPend2, now: t0.Add(2 * time.Second), updates: makeUpdates(50, 46, t0.Add(2*time.Second))}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jPend2.now, mPend2, jPend2)
		require.True(t, accepted)
		require.False(t, startWorker)

		next := throttle.FinishCodexSnapshot(accID, jInFlight, nil)
		require.NotNil(t, next)
		require.False(t, next.metrics.has5h, "merged pending must not carry regressed 5h=50")
		require.NotContains(t, next.updates, "codex_5h_used_percent")
		require.NotContains(t, next.updates, "codex_secondary_used_percent")
		require.True(t, next.metrics.has7d)
		require.Equal(t, 46.0, next.metrics.used7d)
		require.Equal(t, 46.0, next.updates["codex_7d_used_percent"])
		require.Equal(t, 46.0, next.updates["codex_primary_used_percent"])
		require.Nil(t, throttle.FinishCodexSnapshot(accID, next, nil))
	})

	t.Run("path B: failed inFlight(5h=66) followed by succeeded sanitized pending(7d=30) preserves last5h=50 so real 5h=66 penetrates", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 63002

		// 1. Committed baseline in DB: 5h=50%, 7d=20%.
		mBase := makeMetrics(50, 20)
		jBase := &codexSnapshotPersistJob{accountID: accID, metrics: mBase, now: t0, updates: makeUpdates(50, 20, t0)}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, mBase, jBase)
		require.True(t, accepted)
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, jBase, nil))

		// 2. High-watermark inFlight: 5h=66%, 7d=20% (will later FAIL DB write).
		mHigh := makeMetrics(66, 20)
		jHigh := &codexSnapshotPersistJob{accountID: accID, metrics: mHigh, now: t0.Add(time.Second), updates: makeUpdates(66, 20, t0.Add(time.Second)), thresholdBreached: true}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jHigh.now, mHigh, jHigh)
		require.True(t, accepted)
		require.True(t, startWorker)

		// 3. While jHigh is inFlight, late 5h=52% + rising 7d=30% arrives -> sanitized to 7d-only pending.
		mPend := makeMetrics(52, 30)
		jPend := &codexSnapshotPersistJob{accountID: accID, metrics: mPend, now: t0.Add(2 * time.Second), updates: makeUpdates(52, 30, t0.Add(2*time.Second))}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jPend.now, mPend, jPend)
		require.True(t, accepted)
		require.False(t, startWorker)

		// 4. jHigh FAILS to persist; sanitized pending (7d=30 only) pops next and SUCCEEDS.
		next := throttle.FinishCodexSnapshot(accID, jHigh, errors.New("pg write failed"))
		require.NotNil(t, next)
		require.False(t, next.metrics.has5h)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, next, nil))

		// Verify committed baseline kept last5h=50 (NOT falsely committed as 66!).
		throttle.mu.Lock()
		entry := throttle.codexByID[accID]
		require.NotNil(t, entry)
		require.True(t, entry.hasLast5h)
		require.Equal(t, 50.0, entry.last5h, "sanitized 7d-only write must never falsely commit failed inFlight 5h=66")
		require.Equal(t, 30.0, entry.last7d)
		throttle.mu.Unlock()

		// 5. Real 5h=66% arrives immediately after -> must penetrate 30s throttle and persist!
		mRetry := makeMetrics(66, 30)
		jRetry := &codexSnapshotPersistJob{accountID: accID, metrics: mRetry, now: t0.Add(3 * time.Second), updates: makeUpdates(66, 30, t0.Add(3*time.Second)), thresholdBreached: true}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jRetry.now, mRetry, jRetry)
		require.True(t, accepted, "real 5h=66% must penetrate immediately because last5h stayed at 50%")
		require.True(t, startWorker)
		require.Equal(t, 66.0, jRetry.updates["codex_5h_used_percent"])
		require.Nil(t, throttle.FinishCodexSnapshot(accID, jRetry, nil))
	})
}

func TestCodexSnapshotThrottle_Medium1_FullyRegressedSnapshotAfter30sDropped(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	reset5h := t0.Add(3 * time.Hour)
	reset7d := t0.Add(5 * 24 * time.Hour)

	t.Run("TryBeginCodexSnapshot rejects fully regressed same-window snapshot even after >=30s", func(t *testing.T) {
		t.Parallel()
		throttle := newAccountWriteThrottle(30 * time.Second)
		const accID int64 = 64001

		mHigh := codexSnapshotMetrics{
			has5h: true, used5h: 80, resetAt5h: reset5h,
			has7d: true, used7d: 40, resetAt7d: reset7d,
			thresh5h: 65, thresh7d: 85,
		}
		jHigh := &codexSnapshotPersistJob{
			accountID: accID,
			metrics:   mHigh,
			now:       t0,
			updates: map[string]any{
				"codex_5h_used_percent":  80.0,
				"codex_7d_used_percent":  40.0,
				"codex_usage_updated_at": t0.Format(time.RFC3339),
			},
		}
		accepted, startWorker := throttle.TryBeginCodexSnapshot(accID, t0, mHigh, jHigh)
		require.True(t, accepted)
		require.True(t, startWorker)
		require.Nil(t, throttle.FinishCodexSnapshot(accID, jHigh, nil))

		// 40 seconds later (>=30s), a late same-window response with BOTH windows regressed arrives.
		mLate := codexSnapshotMetrics{
			has5h: true, used5h: 55, resetAt5h: reset5h,
			has7d: true, used7d: 35, resetAt7d: reset7d,
			thresh5h: 65, thresh7d: 85,
		}
		jLate := &codexSnapshotPersistJob{
			accountID: accID,
			metrics:   mLate,
			now:       t0.Add(40 * time.Second),
			updates: map[string]any{
				"codex_5h_used_percent":                55.0,
				"codex_secondary_used_percent":         55.0,
				"codex_secondary_window_minutes":       300,
				"codex_7d_used_percent":                35.0,
				"codex_primary_used_percent":           35.0,
				"codex_primary_window_minutes":         10080,
				"codex_primary_over_secondary_percent": 63.6,
				"codex_usage_updated_at":               t0.Add(40 * time.Second).Format(time.RFC3339),
			},
		}
		accepted, startWorker = throttle.TryBeginCodexSnapshot(accID, jLate.now, mLate, jLate)
		require.False(t, accepted, "fully regressed same-window snapshot must be dropped instead of refreshing codex_usage_updated_at")
		require.False(t, startWorker)
	})

	t.Run("end-to-end updateCodexUsageSnapshotAt does not call UpdateExtra on >=30s dual-regressed late snapshot", func(t *testing.T) {
		acc := &Account{
			ID:          64002,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
		}
		repo := newCodexP0AccountRepoStub(acc)
		svc := newP0CodexGatewayService(t, repo, nil, `{"openai":100}`)

		makeSnap := func(u5h, u7d float64, at time.Time) *OpenAICodexUsageSnapshot {
			r5h := int(reset5h.Sub(at).Seconds())
			r7d := int(reset7d.Sub(at).Seconds())
			w5h := 300
			w7d := 10080
			ratio := 50.0
			return &OpenAICodexUsageSnapshot{
				PrimaryUsedPercent:          &u7d,
				PrimaryResetAfterSeconds:    &r7d,
				PrimaryWindowMinutes:        &w7d,
				SecondaryUsedPercent:        &u5h,
				SecondaryResetAfterSeconds:  &r5h,
				SecondaryWindowMinutes:      &w5h,
				PrimaryOverSecondaryPercent: &ratio,
				UpdatedAt:                   at.Format(time.RFC3339),
			}
		}

		// Commit 5h=80%, 7d=40% at t0.
		svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, makeSnap(80, 40, t0), t0)
		select {
		case updates := <-repo.updateExtraCh:
			require.Equal(t, 80.0, updates["codex_5h_used_percent"])
			require.Equal(t, 40.0, updates["codex_7d_used_percent"])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial snapshot persist")
		}
		require.Eventually(t, func() bool {
			svc.codexSnapshotThrottle.mu.Lock()
			defer svc.codexSnapshotThrottle.mu.Unlock()
			e := svc.codexSnapshotThrottle.codexByID[acc.ID]
			return e != nil && !e.inFlight && e.hasLast5h && e.last5h == 80.0
		}, 2*time.Second, 10*time.Millisecond)

		// 45s later (>=30s), send same-window dual-regressed snapshot (5h=55%, 7d=35%):
		// must NOT call UpdateExtra to refresh codex_usage_updated_at!
		svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, makeSnap(55, 35, t0.Add(45*time.Second)), t0.Add(45*time.Second))
		require.Equal(t, int64(1), repo.updateExtraCalls.Load(), "fully regressed >=30s late snapshot must not call UpdateExtra")
		select {
		case unexpected := <-repo.updateExtraCh:
			t.Fatalf("unexpected UpdateExtra call for fully regressed snapshot: %#v", unexpected)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

func TestUpdateCodexUsageSnapshot_Low1_RejectedDuplicateDoesNotLeaveBridgeLock(t *testing.T) {
	now := time.Now().UTC()
	acc := &Account{
		ID:          65001,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Extra:       map[string]any{"auto_pause_5h_threshold": 0.65},
	}
	repo := newCodexP0AccountRepoStub(acc)
	svc := newP0CodexGatewayService(t, repo, nil, `{"openai":65}`)

	// 1. First 66% persists and locks.
	snap := ParseCodexRateLimitHeaders(makeCodexLimitHeaders("66", "40"))
	svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, snap, now)
	select {
	case <-repo.tempUnschedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial TempUnschedulable")
	}
	require.Eventually(t, func() bool {
		svc.codexSnapshotThrottle.mu.Lock()
		defer svc.codexSnapshotThrottle.mu.Unlock()
		e := svc.codexSnapshotThrottle.codexByID[acc.ID]
		return e != nil && !e.inFlight && e.hasLast5h
	}, 2*time.Second, 10*time.Millisecond)

	// Clear the runtime bridge block (e.g. admin reset) and send an identical throttled duplicate 2s later.
	svc.ClearAccountSchedulingBlock(acc.ID)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(acc))

	svc.updateCodexUsageSnapshotAt(context.Background(), acc.ID, acc, snap, now.Add(2*time.Second))
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(acc), "throttled duplicate snapshot must not install an orphaned 10s bridge lock")
	require.Equal(t, int64(1), repo.updateExtraCalls.Load())
}
