package openai

import (
	"context"
	"strings"
)

type (
	codexRefreshReasonContextKey struct{}
	codexUserAgentContextKey     struct{}
)

// WithCodexRefreshReason records the OAuth token refresh trigger in ctx.
// Allowed values match official Codex CLI RefreshReason variants:
// "unauthorized_recovery", "proactive_expiry", "scheduled", "forced".
func WithCodexRefreshReason(ctx context.Context, reason string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	switch reason {
	case "unauthorized_recovery", "proactive_expiry", "scheduled", "forced":
		return context.WithValue(ctx, codexRefreshReasonContextKey{}, reason)
	default:
		return ctx
	}
}

// CodexRefreshReasonFromContext returns the recorded refresh reason, or empty
// string if none was set on ctx.
func CodexRefreshReasonFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value, ok := ctx.Value(codexRefreshReasonContextKey{}).(string); ok {
		return value
	}
	return ""
}

// WithCodexUserAgent records the account-scoped Codex User-Agent in ctx so
// downstream OAuth refresh, privacy, and account-check surfaces emit the exact
// same OS/terminal persona as inference requests.
func WithCodexUserAgent(ctx context.Context, userAgent string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !validCodexUserAgentValue(userAgent) {
		return ctx
	}
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		return ctx
	}
	return context.WithValue(ctx, codexUserAgentContextKey{}, ua)
}

// CodexUserAgentFromContext returns the account-scoped Codex User-Agent from
// ctx, or empty string if none was set.
func CodexUserAgentFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if value, ok := ctx.Value(codexUserAgentContextKey{}).(string); ok {
		return value
	}
	return ""
}
