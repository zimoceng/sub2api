package repository

import (
	"fmt"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// tryDoRustTLSBridge routes matching HTTPS upstream requests (by default
// chatgpt.com/backend-api/codex/*) through an env-gated local Rust TLS bridge
// sidecar when GATEWAY_OPENAI_RUST_TLS_BRIDGE_URL is configured.
//
// When disabled or when req does not match, it returns (nil, false, nil) with
// no mutation to req so the caller proceeds through the exact original path.
// When accountID > 0, it attaches a non-secret X-Bridge-Account-Id tag so the
// Rust bridge isolates connection pools per account even on shared proxies.
// Credentials in proxyURL and X-Bridge-Auth are never logged.
func (s *httpUpstreamService) tryDoRustTLSBridge(
	req *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
	profile service.HTTPUpstreamProfile,
) (*http.Response, bool, error) {
	accountTag := ""
	if req != nil {
		accountTag = httpclient.BridgeAccountIDFromContext(req.Context())
	}
	if accountTag == "" && accountID > 0 {
		accountTag = fmt.Sprintf("sub2api-%d", accountID)
	}
	bridgeReq, handled, err := httpclient.PrepareRustTLSBridgeRequestWithAccountTag(req, proxyURL, accountTag)
	if !handled {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}

	settings := s.resolvePoolSettings(s.getIsolationMode(), accountConcurrency)
	settings = s.applyProfilePoolSettings(settings, profile)
	client := httpclient.GetRustTLSBridgeClient(settings.responseHeaderTimeout)

	resp, err := doUpstreamRequest(client, bridgeReq, s.upstreamDrainTimeout())
	return resp, true, err
}
