package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubDistributedHeavySessionGatewayCache struct {
	service.GatewayCache
}

func (*stubDistributedHeavySessionGatewayCache) TouchActiveHeavySession(context.Context, int64, string, time.Duration, time.Time) error {
	return nil
}

func (*stubDistributedHeavySessionGatewayCache) ReleaseActiveHeavySession(context.Context, int64, string) error {
	return nil
}

func (*stubDistributedHeavySessionGatewayCache) BatchCountActiveHeavySessionsExcluding(context.Context, []int64, string, time.Time) (map[int64]int, error) {
	return map[int64]int{}, nil
}

func TestOpsHandler_GetOpenAISessionContinuityMetrics_JSONAndPrometheus(t *testing.T) {
	gin.SetMode(gin.TestMode)

	openAISvc := &service.OpenAIGatewayService{}
	openAISvc.RecordOpenAISwitchColdStartTokens(12345)
	openAISvc.RecordOpenAIProactiveEncryptedContentStrip(2)
	openAISvc.RecordOpenAIEncryptedContentStrip(3)
	openAISvc.RecordOpenAIDrainTokens(999)
	openAISvc.RecordOpenAIAccountSwitch()
	openAISvc.RecordOpenAIHandoffCheckpointGenerated()
	openAISvc.RecordOpenAIHandoffCheckpointGenerated()
	openAISvc.RecordOpenAIHandoffCheckpointInjected()
	openAISvc.RecordOpenAIHandoffCheckpointFailed()

	opsSvc := service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, openAISvc, nil, nil, nil)
	h := NewOpsHandler(opsSvc)

	t.Run("default JSON response", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/ops/openai-scheduler/continuity", nil)

		h.GetOpenAISessionContinuityMetrics(c)
		require.Equal(t, http.StatusOK, rec.Code)

		var envelope struct {
			Code int                                            `json:"code"`
			Data service.OpenAISessionContinuityMetricsSnapshot `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.Equal(t, 0, envelope.Code)
		require.False(t, envelope.Data.Enabled)
		require.InDelta(t, 0.40, envelope.Data.SoftDrain5hThreshold, 1e-9)
		require.InDelta(t, 0.70, envelope.Data.SoftDrain7dThreshold, 1e-9)
		require.Equal(t, int64(12345), envelope.Data.CacheColdStartTokensOnSwitch)
		require.Equal(t, int64(1), envelope.Data.SwitchObservedResponses)
		require.Equal(t, int64(2), envelope.Data.EncryptedStripEventsTotal)
		require.Equal(t, int64(5), envelope.Data.EncryptedStripItemsTotal)
		require.Equal(t, int64(1), envelope.Data.ProactiveEncryptedStripEventsTotal)
		require.Equal(t, int64(2), envelope.Data.ProactiveEncryptedStripItemsTotal)
		require.Equal(t, int64(1), envelope.Data.ReactiveEncryptedStripEventsTotal)
		require.Equal(t, int64(3), envelope.Data.ReactiveEncryptedStripItemsTotal)
		require.Equal(t, int64(999), envelope.Data.DrainCompletedTokens)
		require.Equal(t, int64(1), envelope.Data.FailoverSwitchTotal)
		require.Equal(t, "memory", envelope.Data.HeavySessionStoreBackend)
		require.False(t, envelope.Data.HandoffCheckpointEnabled)
		require.InDelta(t, 0.55, envelope.Data.HandoffWarn5hThreshold, 1e-9)
		require.Equal(t, int64(2), envelope.Data.HandoffCheckpointGeneratedTotal)
		require.Equal(t, int64(1), envelope.Data.HandoffCheckpointInjectedTotal)
		require.Equal(t, int64(1), envelope.Data.HandoffCheckpointFailedTotal)
	})

	t.Run("prometheus exposition format", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/ops/openai-scheduler/continuity?format=prometheus", nil)

		h.GetOpenAISessionContinuityMetrics(c)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "text/plain; version=0.0.4; charset=utf-8", rec.Header().Get("Content-Type"))

		body := rec.Body.String()
		require.Contains(t, body, "# TYPE sub2api_openai_session_continuity_enabled gauge")
		require.Contains(t, body, "sub2api_openai_session_continuity_soft_drain_5h_threshold 0.4")
		require.Contains(t, body, "sub2api_openai_session_continuity_soft_drain_7d_threshold 0.7")
		require.Contains(t, body, "sub2api_openai_session_continuity_cache_cold_start_tokens_on_switch_total 12345")
		require.Contains(t, body, "sub2api_openai_session_continuity_encrypted_strip_events_total 2")
		require.Contains(t, body, "sub2api_openai_session_continuity_encrypted_strip_items_total 5")
		require.Contains(t, body, "sub2api_openai_session_continuity_proactive_encrypted_strip_events_total 1")
		require.Contains(t, body, "sub2api_openai_session_continuity_proactive_encrypted_strip_items_total 2")
		require.Contains(t, body, "sub2api_openai_session_continuity_reactive_encrypted_strip_events_total 1")
		require.Contains(t, body, "sub2api_openai_session_continuity_reactive_encrypted_strip_items_total 3")
		require.Contains(t, body, "sub2api_openai_session_continuity_drain_completed_tokens_total 999")
		require.Contains(t, body, "sub2api_openai_session_continuity_failover_switch_total 1")
		require.Contains(t, body, "sub2api_openai_session_continuity_heavy_session_store_redis 0")
		require.Contains(t, body, "sub2api_openai_session_continuity_handoff_checkpoint_enabled 0")
		require.Contains(t, body, "sub2api_openai_session_continuity_handoff_warn_5h_threshold 0.55")
		require.Contains(t, body, "sub2api_openai_session_continuity_handoff_checkpoint_generated_total 2")
		require.Contains(t, body, "sub2api_openai_session_continuity_handoff_checkpoint_injected_total 1")
		require.Contains(t, body, "sub2api_openai_session_continuity_handoff_checkpoint_failed_total 1")
	})

	t.Run("distributed redis heavy session store reports redis backend and gauge 1", func(t *testing.T) {
		redisOpenAISvc := service.NewOpenAIGatewayService(
			nil, nil, nil, nil, nil, nil,
			&stubDistributedHeavySessionGatewayCache{},
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		)
		redisOpsSvc := service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, redisOpenAISvc, nil, nil, nil)
		redisHandler := NewOpsHandler(redisOpsSvc)

		recJSON := httptest.NewRecorder()
		cJSON, _ := gin.CreateTestContext(recJSON)
		cJSON.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/ops/openai-scheduler/continuity", nil)
		redisHandler.GetOpenAISessionContinuityMetrics(cJSON)
		require.Equal(t, http.StatusOK, recJSON.Code)

		var envelope struct {
			Code int                                            `json:"code"`
			Data service.OpenAISessionContinuityMetricsSnapshot `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recJSON.Body.Bytes(), &envelope))
		require.Equal(t, "redis", envelope.Data.HeavySessionStoreBackend)

		recProm := httptest.NewRecorder()
		cProm, _ := gin.CreateTestContext(recProm)
		cProm.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/ops/openai-scheduler/continuity?format=prometheus", nil)
		redisHandler.GetOpenAISessionContinuityMetrics(cProm)
		require.Equal(t, http.StatusOK, recProm.Code)
		require.Contains(t, recProm.Body.String(), "sub2api_openai_session_continuity_heavy_session_store_redis 1")
	})

	t.Run("nil opsService returns 503", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/ops/openai-scheduler/continuity", nil)

		NewOpsHandler(nil).GetOpenAISessionContinuityMetrics(c)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})
}
