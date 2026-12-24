package repository

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/imroc/req/v3"
)

// EnvOpenAIPrivacyKeepFirefox keeps Firefox browser impersonation on non-wham
// ChatGPT privacy/account endpoints even when GATEWAY_OPENAI_RUST_TLS_BRIDGE_URL
// is configured. /backend-api/wham/* calls still route cleanly through the Rust
// TLS bridge without Firefox headers.
const EnvOpenAIPrivacyKeepFirefox = "GATEWAY_OPENAI_PRIVACY_KEEP_FIREFOX"

// reqClientOptions 定义 req 客户端的构建参数
type reqClientOptions struct {
	ProxyURL             string        // 代理 URL（支持 http/https/socks5）
	Timeout              time.Duration // 请求超时时间
	Impersonate          bool          // 是否模拟浏览器指纹（当前为 Firefox，Chrome 伪装会被 chatgpt.com 的 Cloudflare 质询）
	ForceHTTP2           bool          // 是否强制使用 HTTP/2
	RustTLSBridge        bool          // 是否按 Rust TLS Bridge 规则路由匹配请求
	KeepFirefoxNonWham   bool          // 开启 RustTLSBridge 且保留 Firefox 伪装时，仅 /backend-api/wham/* 走桥接
	OmitDefaultUserAgent bool          // 禁止 req/v3 与 Go http.Transport 注入默认 User-Agent
}

// sharedReqClients 存储按配置参数缓存的 req 客户端实例
//
// 性能优化说明：
// 原实现在每次 OAuth 刷新时都创建新的 req.Client：
// 1. claude_oauth_service.go: 每次刷新创建新客户端
// 2. openai_oauth_service.go: 每次刷新创建新客户端
// 3. gemini_oauth_client.go: 每次刷新创建新客户端
//
// 新实现使用 sync.Map 缓存客户端：
// 1. 相同配置（代理+超时+模拟设置）复用同一客户端
// 2. 复用底层连接池，减少 TLS 握手开销
// 3. LoadOrStore 保证并发安全，避免重复创建
var sharedReqClients sync.Map

// getSharedReqClient 获取共享的 req 客户端实例
// 性能优化：相同配置复用同一客户端，避免重复创建
func getSharedReqClient(opts reqClientOptions) (*req.Client, error) {
	key := buildReqClientKey(opts)
	if cached, ok := sharedReqClients.Load(key); ok {
		if c, ok := cached.(*req.Client); ok {
			return c, nil
		}
	}

	// Always disable imroc/req's shared CookieJar so sibling accounts sharing a
	// pooled *req.Client can never leak Cloudflare/session cookies across accounts.
	client := req.C().SetTimeout(opts.Timeout).SetCookieJar(nil)
	if opts.ForceHTTP2 {
		client = client.EnableForceHTTP2()
	}
	if opts.Impersonate {
		// chatgpt.com 的 Cloudflare 会对 req 内置的 Chrome 伪装（UA 固定为 Chrome/120，
		// 与 sec-ch-ua 等 Client Hints 一起已明显过时）直接返回 403 cf-mitigated=challenge，
		// 导致 accounts/check、subscriptions、隐私设置等 backend-api 调用全部失败，
		// 订阅到期时间因此长期不更新（见 issue #4825）。Firefox 伪装的 UA/头部组合
		// 在同一出口 IP 下稳定通过，故改用 Firefox 指纹。
		client = client.ImpersonateFirefox()
	}
	if opts.OmitDefaultUserAgent {
		client = client.SetUserAgent("")
	}
	trimmed, _, err := proxyurl.Parse(opts.ProxyURL)
	if err != nil {
		return nil, err
	}
	if trimmed != "" {
		client.SetProxyURL(trimmed)
	}
	if opts.OmitDefaultUserAgent {
		client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
				if r != nil && r.Header != nil {
					ua := strings.TrimSpace(r.Header.Get("User-Agent"))
					if ua == "" || strings.HasPrefix(ua, "req/v3") {
						cloned := r.Clone(r.Context())
						for k := range cloned.Header {
							if strings.EqualFold(k, "User-Agent") {
								delete(cloned.Header, k)
							}
						}
						cloned.Header["User-Agent"] = []string{""}
						return rt.RoundTrip(cloned)
					}
				}
				return rt.RoundTrip(r)
			}
		})
	}
	if opts.RustTLSBridge {
		// Never follow upstream 3xx redirects out of the Rust TLS bridge prefix.
		client = client.SetRedirectPolicy(req.NoRedirectPolicy())
		proxyForBridge := trimmed
		timeout := opts.Timeout
		keepFirefoxNonWham := opts.KeepFirefoxNonWham
		client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
				if keepFirefoxNonWham && (r == nil || r.URL == nil || (!strings.HasPrefix(r.URL.Path, "/backend-api/wham") && !strings.HasPrefix(r.URL.Path, "/backend-api/referrals"))) {
					return rt.RoundTrip(r)
				}
				bridgeReq, handled, bridgeErr := httpclient.PrepareRustTLSBridgeRequest(r, proxyForBridge)
				if !handled {
					return rt.RoundTrip(r)
				}
				if bridgeErr != nil {
					return nil, bridgeErr
				}
				sanitizePrivacyBridgeRequestHeaders(bridgeReq.Header, r.Context())
				httpclient.ApplyRustTLSBridgeHeaderOrder(bridgeReq.Header, r.URL.Path)
				resp, rtErr := httpclient.GetRustTLSBridgeTransport(timeout).RoundTrip(bridgeReq)
				if rtErr != nil || resp == nil {
					return resp, rtErr
				}
				if err := unwrapGzipResponseBody(resp); err != nil {
					_ = resp.Body.Close()
					return nil, err
				}
				return resp, nil
			}
		})
	}
	client = instrumentReqClient(client)

	actual, _ := sharedReqClients.LoadOrStore(key, client)
	if c, ok := actual.(*req.Client); ok {
		return c, nil
	}
	return client, nil
}

type gzipReadCloser struct {
	reader *gzip.Reader
	body   io.ReadCloser
}

func (g *gzipReadCloser) Read(p []byte) (int, error) {
	return g.reader.Read(p)
}

func (g *gzipReadCloser) Close() error {
	rErr := g.reader.Close()
	bErr := g.body.Close()
	if rErr != nil {
		return rErr
	}
	return bErr
}

func unwrapGzipResponseBody(resp *http.Response) error {
	if resp == nil || resp.Body == nil || resp.ContentLength == 0 ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if ce != "gzip" && ce != "x-gzip" {
		return nil
	}
	gr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	resp.Body = &gzipReadCloser{reader: gr, body: resp.Body}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

func sanitizePrivacyBridgeRequestHeaders(h http.Header, ctx context.Context) {
	if h == nil {
		return
	}
	deleteHeaderCaseInsensitive := func(name string) {
		for k := range h {
			if strings.EqualFold(k, name) {
				delete(h, k)
			}
		}
	}
	getHeaderCaseInsensitive := func(name string) string {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return v
		}
		for k, vals := range h {
			if strings.EqualFold(k, name) {
				for _, v := range vals {
					if trimmed := strings.TrimSpace(v); trimmed != "" {
						return trimmed
					}
				}
			}
		}
		return ""
	}
	for _, name := range []string{
		"Accept-Encoding",
		"Cookie",
		"Accept",
		"Accept-Language",
		"Sec-Fetch-Site",
		"Sec-Fetch-Mode",
		"Sec-Fetch-Dest",
		"Sec-Fetch-User",
		"Upgrade-Insecure-Requests",
		"Priority",
		"Te",
		"Origin",
		"Referer",
		"Dnt",
	} {
		deleteHeaderCaseInsensitive(name)
	}

	existingUA := getHeaderCaseInsensitive("User-Agent")
	candidateUA := openai.CodexUserAgentFromContext(ctx)
	if candidateUA == "" && existingUA != "" && !strings.HasPrefix(existingUA, "req/v3") && !strings.HasPrefix(existingUA, "Mozilla/") {
		candidateUA = existingUA
	}
	resolvedUA, resolvedOriginator := service.ResolveCodexAuthIdentity(candidateUA)
	if existingUA == "" || strings.HasPrefix(existingUA, "req/v3") || strings.HasPrefix(existingUA, "Mozilla/") {
		deleteHeaderCaseInsensitive("User-Agent")
		h.Set("User-Agent", resolvedUA)
	}
	if getHeaderCaseInsensitive("Originator") == "" && resolvedOriginator != "" {
		deleteHeaderCaseInsensitive("Originator")
		h.Set("Originator", resolvedOriginator)
	}
	h.Set("Accept", "application/json")
	if getHeaderCaseInsensitive("ChatGPT-Account-ID") == "" {
		if accountID := openai.CodexChatGPTAccountIDFromContext(ctx); accountID != "" {
			deleteHeaderCaseInsensitive("ChatGPT-Account-ID")
			h.Set("ChatGPT-Account-ID", accountID)
		}
	}
}

func instrumentReqClient(client *req.Client) *req.Client {
	if client == nil {
		return nil
	}
	client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
		timed := servertiming.WrapRoundTripper(rt)
		return timed.RoundTrip
	})
	return client
}

func buildReqClientKey(opts reqClientOptions) string {
	base := fmt.Sprintf("%s|%s|%t|%t",
		strings.TrimSpace(opts.ProxyURL),
		opts.Timeout.String(),
		opts.Impersonate,
		opts.ForceHTTP2,
	)
	if !opts.RustTLSBridge && !opts.KeepFirefoxNonWham && !opts.OmitDefaultUserAgent {
		return base
	}
	return fmt.Sprintf("%s|bridge=%t|keepff=%t|noua=%t",
		base,
		opts.RustTLSBridge,
		opts.KeepFirefoxNonWham,
		opts.OmitDefaultUserAgent,
	)
}

// CreatePrivacyReqClient creates an HTTP client for OpenAI privacy/account/wham API calls.
// When GATEWAY_OPENAI_RUST_TLS_BRIDGE_URL is configured (and GATEWAY_OPENAI_PRIVACY_KEEP_FIREFOX
// is not "true"), builds a clean client without Firefox impersonation and dispatches matching
// requests through the local Rust TLS bridge so wham/accounts/subscriptions/settings share the
// exact Codex CLI TLS and header fingerprint.
func CreatePrivacyReqClient(proxyURL string) (*req.Client, error) {
	bridgeEnabled := strings.TrimSpace(os.Getenv(httpclient.EnvOpenAIRustTLSBridgeURL)) != ""
	keepFirefox := strings.EqualFold(strings.TrimSpace(os.Getenv(EnvOpenAIPrivacyKeepFirefox)), "true")
	if bridgeEnabled {
		return getSharedReqClient(reqClientOptions{
			ProxyURL:           proxyURL,
			Timeout:            30 * time.Second,
			Impersonate:        keepFirefox,
			RustTLSBridge:      true,
			KeepFirefoxNonWham: keepFirefox,
		})
	}
	return getSharedReqClient(reqClientOptions{
		ProxyURL:    proxyURL,
		Timeout:     30 * time.Second,
		Impersonate: true, // Enable browser TLS fingerprint impersonation (Firefox, see getSharedReqClient)
	})
}
