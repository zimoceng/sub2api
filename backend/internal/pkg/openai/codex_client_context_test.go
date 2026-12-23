package openai

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodexRefreshReasonContext(t *testing.T) {
	require.Equal(t, "", CodexRefreshReasonFromContext(nil))
	require.Equal(t, "", CodexRefreshReasonFromContext(context.Background()))

	for _, reason := range []string{"unauthorized_recovery", "proactive_expiry", "scheduled", "forced"} {
		ctx := WithCodexRefreshReason(context.Background(), reason)
		require.Equal(t, reason, CodexRefreshReasonFromContext(ctx))
	}

	// Nil base context is accepted safely.
	ctxFromNil := WithCodexRefreshReason(nil, "scheduled")
	require.Equal(t, "scheduled", CodexRefreshReasonFromContext(ctxFromNil))

	// Invalid values are ignored and do not overwrite existing valid reason.
	existing := WithCodexRefreshReason(context.Background(), "proactive_expiry")
	require.Equal(t, "proactive_expiry", CodexRefreshReasonFromContext(WithCodexRefreshReason(existing, "invalid_reason")))
	require.Equal(t, "", CodexRefreshReasonFromContext(WithCodexRefreshReason(context.Background(), "invalid_reason")))
}

func TestCodexUserAgentContext(t *testing.T) {
	require.Equal(t, "", CodexUserAgentFromContext(nil))
	require.Equal(t, "", CodexUserAgentFromContext(context.Background()))

	wantUA := "codex_cli_rs/0.179.0 (Mac OS 15.3.1; arm64) iTerm.app"
	ctx := WithCodexUserAgent(context.Background(), "  "+wantUA+"  ")
	require.Equal(t, wantUA, CodexUserAgentFromContext(ctx))

	// Nil base context is accepted safely.
	require.Equal(t, wantUA, CodexUserAgentFromContext(WithCodexUserAgent(nil, wantUA)))

	// Invalid CRLF/control values are rejected and do not overwrite existing valid UA.
	require.Equal(t, wantUA, CodexUserAgentFromContext(WithCodexUserAgent(ctx, wantUA+"\r\nX-Evil: 1")))
	require.Equal(t, "", CodexUserAgentFromContext(WithCodexUserAgent(context.Background(), "bad\nua")))
	require.Equal(t, "", CodexUserAgentFromContext(WithCodexUserAgent(context.Background(), "   ")))
}
