package service

import (
	"context"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Embed IANA timezone DB for minimal Linux containers and Windows.
)

const (
	// openAIRequestTimezoneExtraKey allows per-account IANA timezone override.
	openAIRequestTimezoneExtraKey = "openai_request_timezone"

	// DefaultOpenAIRequestTimezone is the fallback timezone used before the
	// first proxy probe populates ProxyLatencyCache (US East Ashburn default).
	DefaultOpenAIRequestTimezone = "America/New_York"

	directEgressProxyID int64 = -1

	openAIRequestTimezoneCacheTTL         = 10 * time.Minute
	openAIRequestTimezoneNegativeCacheTTL = 30 * time.Second
)

// OpenAIRequestTimezone returns the account-level IANA timezone override from
// account.Extra["openai_request_timezone"], or empty string if unset/invalid.
func (a *Account) OpenAIRequestTimezone() string {
	if a == nil || !a.IsOpenAI() || a.Extra == nil {
		return ""
	}
	raw, _ := a.Extra[openAIRequestTimezoneExtraKey].(string)
	return NormalizeOpenAIRequestTimezone(raw)
}

// NormalizeOpenAIRequestTimezone trims and validates an IANA timezone name.
// Returns empty string for empty or invalid names.
func NormalizeOpenAIRequestTimezone(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}

// OpenAIRequestTimezoneResolution describes the resolved timezone and its source.
type OpenAIRequestTimezoneResolution struct {
	Timezone string
	Source   string // "override", "proxy", "direct", or "fallback"
	Fallback bool
}

type openAIRequestTimezoneCacheEntry struct {
	timezone  string
	expiresAt time.Time
}

// OpenAIRequestTimezoneResolver resolves the outbound timezone for an OpenAI
// account with a 10-minute in-memory cache over ProxyLatencyCache, per-account
// extra["openai_request_timezone"] override, and DefaultOpenAIRequestTimezone
// fallback ("America/New_York").
type OpenAIRequestTimezoneResolver struct {
	latencyCache    ProxyLatencyCache
	defaultTimezone string
	memCache        sync.Map // int64(cacheKey) -> openAIRequestTimezoneCacheEntry
	now             func() time.Time
}

func NewOpenAIRequestTimezoneResolver(latencyCache ProxyLatencyCache, defaultTimezone string) *OpenAIRequestTimezoneResolver {
	if NormalizeOpenAIRequestTimezone(defaultTimezone) == "" {
		defaultTimezone = DefaultOpenAIRequestTimezone
	}
	return &OpenAIRequestTimezoneResolver{
		latencyCache:    latencyCache,
		defaultTimezone: defaultTimezone,
		now:             time.Now,
	}
}

// Resolve selects the outbound timezone in priority order:
// 1. account.Extra["openai_request_timezone"]
// 2. 10-minute in-memory cache / ProxyLatencyCache[proxyID or direct]
// 3. fallback default ("America/New_York")
func (r *OpenAIRequestTimezoneResolver) Resolve(ctx context.Context, account *Account) OpenAIRequestTimezoneResolution {
	defaultTZ := DefaultOpenAIRequestTimezone
	if r != nil && r.defaultTimezone != "" {
		defaultTZ = r.defaultTimezone
	}
	if account == nil || !account.IsOpenAI() {
		return OpenAIRequestTimezoneResolution{Timezone: defaultTZ, Source: "fallback", Fallback: true}
	}
	if override := account.OpenAIRequestTimezone(); override != "" {
		return OpenAIRequestTimezoneResolution{Timezone: override, Source: "override"}
	}
	if r == nil || r.latencyCache == nil {
		return OpenAIRequestTimezoneResolution{Timezone: defaultTZ, Source: "fallback", Fallback: true}
	}

	cacheKey := directEgressProxyID
	source := "direct"
	if account.ProxyID != nil && *account.ProxyID > 0 {
		cacheKey = *account.ProxyID
		source = "proxy"
	}

	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	if cached, ok := r.memCache.Load(cacheKey); ok {
		if entry, ok := cached.(openAIRequestTimezoneCacheEntry); ok && now.Before(entry.expiresAt) {
			if entry.timezone != "" {
				return OpenAIRequestTimezoneResolution{Timezone: entry.timezone, Source: source}
			}
			return OpenAIRequestTimezoneResolution{Timezone: defaultTZ, Source: "fallback", Fallback: true}
		}
	}

	lookupCtx := ctx
	if lookupCtx == nil {
		lookupCtx = context.Background()
	}
	latencies, err := r.latencyCache.GetProxyLatencies(lookupCtx, []int64{cacheKey})
	if err == nil {
		if info := latencies[cacheKey]; info != nil {
			if tz := NormalizeOpenAIRequestTimezone(info.Timezone); tz != "" {
				r.memCache.Store(cacheKey, openAIRequestTimezoneCacheEntry{
					timezone:  tz,
					expiresAt: now.Add(openAIRequestTimezoneCacheTTL),
				})
				return OpenAIRequestTimezoneResolution{Timezone: tz, Source: source}
			}
		}
	}

	r.memCache.Store(cacheKey, openAIRequestTimezoneCacheEntry{
		timezone:  "",
		expiresAt: now.Add(openAIRequestTimezoneNegativeCacheTTL),
	})
	return OpenAIRequestTimezoneResolution{Timezone: defaultTZ, Source: "fallback", Fallback: true}
}
