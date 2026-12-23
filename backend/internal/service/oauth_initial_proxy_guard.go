package service

import (
	"context"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const OAuthInitialProxyRequiredExtraKey = "oauth_initial_proxy_required"

// blockedInitialProxyURL is a deliberately malformed non-empty proxy URL that
// proxyurl.Parse always rejects before any network socket is opened. Never use
// an empty string (which means direct) or a loopback listener as a blocked route.
const blockedInitialProxyURL = "http://[oauth-initial-proxy-unavailable"

var ErrOAuthInitialProxyUnavailable = infraerrors.ServiceUnavailable(
	"OAUTH_INITIAL_PROXY_UNAVAILABLE",
	"The required bound proxy is unavailable; direct fallback is disabled",
)

// IsValidBoundOAuthProxy reports whether a bound proxy is active, unexpired,
// does not allow direct fallback, and has a valid host (IP or domain) and port.
func IsValidBoundOAuthProxy(p *Proxy, now time.Time) bool {
	return p != nil &&
		p.IsActive() &&
		!p.IsExpired(now) &&
		p.FallbackMode != FallbackModeDirect &&
		strings.TrimSpace(p.Host) != "" &&
		p.Port >= 1 && p.Port <= 65535
}

// RequireInitialProxy reports whether this account must fail closed whenever
// its bound proxy is missing, inactive, expired, or configured for direct
// fallback. Applies by default to ALL OpenAI OAuth-like accounts with ProxyID != nil.
func (a *Account) RequireInitialProxy() bool {
	if a == nil {
		return false
	}
	if required, _ := a.Extra[OAuthInitialProxyRequiredExtraKey].(bool); required {
		return true
	}
	return a.IsOpenAIOAuthLike() && a.ProxyID != nil
}

// ValidateInitialProxy verifies that a proxy-bound account has an eligible,
// hydrated proxy matching ProxyID.
func (a *Account) ValidateInitialProxy() error {
	if !a.RequireInitialProxy() {
		return nil
	}
	if a.ProxyID == nil || a.Proxy == nil || a.Proxy.ID != *a.ProxyID || !IsValidBoundOAuthProxy(a.Proxy, time.Now()) {
		return ErrOAuthInitialProxyUnavailable
	}
	return nil
}

// GuardInitialProxy runs after repository hydration. It clones the hydrated
// proxy before setting RequireValid = true so sibling accounts sharing a Proxy
// pointer are not mutated. When the bound proxy is missing, inactive, expired,
// or direct-fallback, account.Proxy.URL() returns blockedInitialProxyURL, which
// proxyurl.Parse rejects fail-closed instead of falling back to direct egress.
func (a *Account) GuardInitialProxy() {
	if !a.RequireInitialProxy() {
		return
	}
	p := Proxy{}
	if a.ProxyID != nil && a.Proxy != nil && a.Proxy.ID == *a.ProxyID {
		p = *a.Proxy
	}
	p.RequireValid = true
	a.Proxy = &p
	if a.ProxyID == nil {
		blockedID := int64(0)
		a.ProxyID = &blockedID
	}
}

// BoundProxyURL returns the proxy URL to pass to upstream HTTP clients.
// For proxy-bound OpenAI OAuth-like accounts, returns blockedInitialProxyURL
// whenever the bound proxy is missing or invalid so callers can never fall back
// to direct egress (proxyURL == "").
func (a *Account) BoundProxyURL() string {
	if a == nil {
		return ""
	}
	if a.RequireInitialProxy() {
		if a.Proxy == nil || a.ProxyID == nil || a.Proxy.ID != *a.ProxyID || !IsValidBoundOAuthProxy(a.Proxy, time.Now()) {
			return blockedInitialProxyURL
		}
		return a.Proxy.URL()
	}
	if a.ProxyID != nil && a.Proxy != nil {
		return a.Proxy.URL()
	}
	return ""
}

// resolveAccountBoundProxyURL resolves the proxy URL for background services
// (OAuth refresh, quota query, privacy opt-out). For accounts requiring a bound
// proxy, a missing/failed lookup or invalid proxy returns ErrOAuthInitialProxyUnavailable
// rather than falling back to direct ("").
func resolveAccountBoundProxyURL(ctx context.Context, a *Account, repo ProxyRepository) (string, error) {
	if a == nil {
		return "", nil
	}
	if !a.RequireInitialProxy() {
		if a.ProxyID == nil {
			return "", nil
		}
		if a.Proxy != nil && a.Proxy.ID == *a.ProxyID {
			return a.Proxy.URL(), nil
		}
		if repo != nil {
			if p, err := repo.GetByID(ctx, *a.ProxyID); err == nil && p != nil {
				return p.URL(), nil
			}
		}
		return "", nil
	}
	if a.ProxyID == nil {
		return "", ErrOAuthInitialProxyUnavailable
	}
	if repo != nil {
		p, err := repo.GetByID(ctx, *a.ProxyID)
		if err != nil || p == nil || p.ID != *a.ProxyID || !IsValidBoundOAuthProxy(p, time.Now()) {
			return "", ErrOAuthInitialProxyUnavailable
		}
		return p.URL(), nil
	}
	if a.Proxy != nil && a.Proxy.ID == *a.ProxyID && IsValidBoundOAuthProxy(a.Proxy, time.Now()) {
		return a.Proxy.URL(), nil
	}
	return "", ErrOAuthInitialProxyUnavailable
}
