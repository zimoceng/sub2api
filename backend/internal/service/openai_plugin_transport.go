package service

import "net/http"

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if s.pluginManager != nil {
		pluginCtx := withOpenAIBridgeAccountID(request.Context(), account)
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(pluginCtx, request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	defaultCompression := s.cfg != nil && s.cfg.Gateway.OpenAICodexRequestCompressionDefault
	if err := applyCodexRequestCompressionWithDefault(request, account, defaultCompression); err != nil {
		return nil, err
	}
	// Spark shadow accounts share their parent credential account's upstream
	// identity, so unify their Rust TLS bridge pool & CookieJar onto the parent ID
	// without cloning request (preserving GetBody replay semantics on connection reset).
	return s.httpUpstream.Do(request, proxyURL, openAICredentialBridgeAccountID(account), account.Concurrency)
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		pluginCtx := withOpenAIBridgeAccountID(request.Context(), account)
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(pluginCtx, request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	credID := openAICredentialBridgeAccountID(account)
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			credID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, credID, account.Concurrency)
}
