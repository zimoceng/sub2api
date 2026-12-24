use std::collections::HashSet;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use axum::body::{Body, HttpBody as _};
use axum::extract::State;
use axum::response::{IntoResponse, Response};
use axum::routing::{any, get};
use axum::Router;
use dashmap::DashMap;
use futures_util::TryStreamExt;
use http::header::{self, HeaderMap, HeaderName, HeaderValue};
use http::{Request, StatusCode};
use subtle::ConstantTimeEq;
use tokio::net::TcpListener;
use tracing::{debug, error, info, warn};
use url::Url;

const HEADER_BRIDGE_AUTH: &str = "x-bridge-auth";
const HEADER_BRIDGE_TARGET_URL: &str = "x-bridge-target-url";
const HEADER_BRIDGE_PROXY_URL: &str = "x-bridge-proxy-url";
const HEADER_BRIDGE_ACCOUNT_ID: &str = "x-bridge-account-id";
const HEADER_BRIDGE_HEADER_ORDER: &str = "x-bridge-header-order";
const HEADER_CHATGPT_ACCOUNT_ID: &str = "chatgpt-account-id";

const MAX_BRIDGE_HEADER_ORDER_ENTRIES: usize = 64;

const DEFAULT_LISTEN_ADDR: &str = "0.0.0.0:8090";
const DEFAULT_ALLOWED_HOSTS: &str = "chatgpt.com,api.openai.com,auth.openai.com";
const DEFAULT_MAX_CACHED_CLIENTS: usize = 1024;
const DEFAULT_CLIENT_IDLE_TTL_SECS: u64 = 1800; // 30 minutes
const DEFAULT_CLEANUP_INTERVAL_SECS: u64 = 300; // 5 minutes

const POOL_IDLE_TIMEOUT_SECS: u64 = 90;
const POOL_MAX_IDLE_PER_HOST: usize = 4;
const CONNECT_TIMEOUT_SECS: u64 = 20;
const HTTP2_KEEP_ALIVE_INTERVAL_SECS: u64 = 30;
const HTTP2_KEEP_ALIVE_TIMEOUT_SECS: u64 = 15;

struct CachedClient {
    client: reqwest::Client,
    last_used_secs: AtomicU64,
}

struct AppState {
    auth_token: Vec<u8>,
    allowed_hosts: HashSet<String>,
    direct_client: reqwest::Client,
    proxy_clients: DashMap<String, CachedClient>,
    max_cached_clients: usize,
    client_idle_ttl_secs: u64,
    started_at: Instant,
}

impl AppState {
    fn monotonic_secs(&self) -> u64 {
        self.started_at.elapsed().as_secs()
    }

    fn get_or_build_client(
        &self,
        account_tag: &str,
        normalized_proxy: Option<&str>,
        log_proxy: &str,
    ) -> Result<reqwest::Client, BridgeError> {
        if normalized_proxy.is_none() && account_tag == "anon" {
            return Ok(self.direct_client.clone());
        }

        let cache_key = build_pool_cache_key(account_tag, normalized_proxy);
        let now_secs = self.monotonic_secs();

        // Hot path: shared shard read lock + atomic timestamp update.
        if let Some(entry) = self.proxy_clients.get(&cache_key) {
            entry.last_used_secs.store(now_secs, Ordering::Relaxed);
            return Ok(entry.client.clone());
        }

        // Build client outside any DashMap shard lock.
        // Every identified account gets its own isolated in-memory Cloudflare Cookie Jar;
        // anonymous ("anon") callers keep cookie storage disabled to prevent cross-call bleed.
        let enable_cookie_store = account_tag != "anon";
        let client = build_reqwest_client(normalized_proxy, enable_cookie_store).map_err(|err| {
            warn!(
                error = %redact_credentials(&err.to_string()),
                "failed to build isolated reqwest client"
            );
            BridgeError::bad_request("invalid proxy configuration")
        })?;

        // Evict least-recently-used entries if cache is at capacity.
        // Drop iterator guard completely before calling remove() to avoid DashMap deadlocks.
        while self.proxy_clients.len() >= self.max_cached_clients {
            let oldest_key = self
                .proxy_clients
                .iter()
                .min_by_key(|entry| entry.value().last_used_secs.load(Ordering::Relaxed))
                .map(|entry| entry.key().clone());

            match oldest_key {
                Some(key) => {
                    self.proxy_clients.remove(&key);
                }
                None => break,
            }
        }

        let mut created = false;
        let client_out = {
            let cached = self.proxy_clients.entry(cache_key).or_insert_with(|| {
                created = true;
                CachedClient {
                    client,
                    last_used_secs: AtomicU64::new(now_secs),
                }
            });
            cached.last_used_secs.store(now_secs, Ordering::Relaxed);
            cached.client.clone()
        };
        if created {
            info!(
                acct = %format_account_tag_for_log(account_tag),
                proxy = %log_proxy,
                cookie_jar = enable_cookie_store,
                pools = self.proxy_clients.len(),
                "created per-account isolated TLS/H2 client pool"
            );
        }
        Ok(client_out)
    }

    fn evict_idle_clients(&self) -> (usize, usize) {
        let now_secs = self.monotonic_secs();
        let before = self.proxy_clients.len();
        self.proxy_clients.retain(|_, cached| {
            let last = cached.last_used_secs.load(Ordering::Relaxed);
            now_secs.saturating_sub(last) <= self.client_idle_ttl_secs
        });
        let after = self.proxy_clients.len();
        (before.saturating_sub(after), after)
    }
}

#[derive(Debug)]
struct BridgeError {
    status: StatusCode,
    message: &'static str,
}

impl BridgeError {
    fn unauthorized() -> Self {
        Self {
            status: StatusCode::UNAUTHORIZED,
            message: "unauthorized",
        }
    }

    fn forbidden(message: &'static str) -> Self {
        Self {
            status: StatusCode::FORBIDDEN,
            message,
        }
    }

    fn bad_request(message: &'static str) -> Self {
        Self {
            status: StatusCode::BAD_REQUEST,
            message,
        }
    }

    fn into_response(self) -> Response {
        json_error(self.status, self.message)
    }
}

enum SingleHeader<'a> {
    Missing,
    Value(&'a str),
    Invalid,
}

fn get_single_header_str<'a>(headers: &'a HeaderMap, name: &str) -> SingleHeader<'a> {
    let mut iter = headers.get_all(name).iter();
    let Some(first) = iter.next() else {
        return SingleHeader::Missing;
    };
    if iter.next().is_some() {
        return SingleHeader::Invalid;
    }
    match first.to_str() {
        Ok(val) => SingleHeader::Value(val),
        Err(_) => SingleHeader::Invalid,
    }
}

fn json_error(status: StatusCode, message: &'static str) -> Response {
    let body = format!(r#"{{"error":"{message}"}}"#);
    let mut resp = (status, body).into_response();
    resp.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("application/json"),
    );
    resp
}

fn verify_auth(headers: &HeaderMap, expected_token: &[u8]) -> bool {
    let mut values = headers.get_all(HEADER_BRIDGE_AUTH).iter();
    let Some(provided) = values.next() else {
        return false;
    };
    if values.next().is_some() {
        return false;
    }
    bool::from(provided.as_bytes().ct_eq(expected_token))
}

fn validate_target_url(
    raw_target: &str,
    allowed_hosts: &HashSet<String>,
) -> Result<Url, BridgeError> {
    let trimmed = raw_target.trim();
    if trimmed.is_empty() {
        return Err(BridgeError::bad_request("missing X-Bridge-Target-URL"));
    }

    let parsed = Url::parse(trimmed)
        .map_err(|_| BridgeError::bad_request("invalid X-Bridge-Target-URL"))?;

    if parsed.scheme() != "https" {
        return Err(BridgeError::forbidden("target URL scheme must be https"));
    }

    if !parsed.username().is_empty() || parsed.password().is_some() {
        return Err(BridgeError::bad_request(
            "target URL must not contain credentials",
        ));
    }

    if !matches!(parsed.port(), None | Some(443)) {
        return Err(BridgeError::forbidden("target port not allowed"));
    }

    let host = parsed
        .host_str()
        .map(|h| h.to_ascii_lowercase())
        .ok_or_else(|| BridgeError::bad_request("target URL missing host"))?;

    if !allowed_hosts.contains(&host) {
        return Err(BridgeError::forbidden("target host not allowed"));
    }

    Ok(parsed)
}

struct NormalizedProxy {
    url: String,
    log_label: String,
}

fn normalize_proxy_url(raw_proxy: &str) -> Result<NormalizedProxy, BridgeError> {
    let trimmed = raw_proxy.trim();
    let parsed = Url::parse(trimmed)
        .map_err(|_| BridgeError::bad_request("invalid X-Bridge-Proxy-URL"))?;

    let scheme = parsed.scheme();
    if !matches!(scheme, "socks5" | "socks5h" | "http" | "https") {
        return Err(BridgeError::bad_request("unsupported proxy URL scheme"));
    }

    if parsed.host_str().is_none() {
        return Err(BridgeError::bad_request("proxy URL missing host"));
    }

    // Force socks5:// -> socks5h:// so DNS resolution occurs on the remote SOCKS5 proxy
    // (zero VPS DNS leak, matching official codex_cli_rs behavior).
    let normalized = if scheme == "socks5" {
        let raw = parsed.as_str();
        let rewritten = raw
            .strip_prefix("socks5:")
            .map(|rest| format!("socks5h:{rest}"))
            .ok_or_else(|| BridgeError::bad_request("invalid X-Bridge-Proxy-URL"))?;
        Url::parse(&rewritten)
            .map_err(|_| BridgeError::bad_request("invalid X-Bridge-Proxy-URL"))?
    } else {
        parsed
    };

    let log_label = format_proxy_for_log(&normalized);
    Ok(NormalizedProxy {
        url: normalized.into(),
        log_label,
    })
}

fn fnv1a_64(seed: u64, bytes: &[u8]) -> u64 {
    let mut hash = seed;
    for &b in bytes {
        hash ^= b as u64;
        hash = hash.wrapping_mul(0x00000100000001B3);
    }
    hash
}

/// Derive a non-secret per-account isolation key so sibling accounts sharing the same
/// proxy IP NEVER share a TCP/TLS/HTTP2 socket (zero HTTP/2 connection coalescing).
fn extract_account_pool_tag(headers: &HeaderMap) -> String {
    if let SingleHeader::Value(raw) = get_single_header_str(headers, HEADER_BRIDGE_ACCOUNT_ID) {
        let trimmed = raw.trim();
        if !trimmed.is_empty() {
            return format!("aid:{}", trimmed.to_ascii_lowercase());
        }
    }
    if let SingleHeader::Value(raw) = get_single_header_str(headers, HEADER_CHATGPT_ACCOUNT_ID) {
        let trimmed = raw.trim();
        if !trimmed.is_empty() {
            return format!("cg:{}", trimmed.to_ascii_lowercase());
        }
    }
    if let Some(auth_val) = headers.get(header::AUTHORIZATION) {
        let bytes = auth_val.as_bytes();
        if !bytes.is_empty() {
            let h1 = fnv1a_64(0xcbf29ce484222325, bytes);
            let h2 = fnv1a_64(0x84222325cbf29ce4, bytes);
            return format!("auth:{h1:016x}{h2:016x}");
        }
    }
    "anon".to_owned()
}

fn build_pool_cache_key(account_tag: &str, normalized_proxy: Option<&str>) -> String {
    match normalized_proxy {
        Some(proxy_url) => format!("{account_tag}|{proxy_url}"),
        None => format!("{account_tag}|direct"),
    }
}

fn format_account_tag_for_log(tag: &str) -> String {
    if let Some((prefix, rest)) = tag.split_once(':') {
        let short: String = rest.chars().take(8).collect();
        format!("{prefix}:{short}")
    } else {
        tag.to_owned()
    }
}

fn format_proxy_for_log(url: &Url) -> String {
    let host = url.host_str().unwrap_or("unknown");
    match url.port() {
        Some(port) => format!("{}://{host}:{port}", url.scheme()),
        None => format!("{}://{host}", url.scheme()),
    }
}

/// Redact any `scheme://userinfo@host` credentials from error text before logging.
fn redact_credentials(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut rest = text;
    while let Some(scheme_sep) = rest.find("://") {
        let after_scheme = scheme_sep + 3;
        out.push_str(&rest[..after_scheme]);
        rest = &rest[after_scheme..];

        // Scan up to whitespace, double-quote, or URI path/query/fragment delimiters only.
        // Do NOT stop at `)` or `'` because RFC 3986 allows both literally inside userinfo
        // passwords; `rfind('@')` still preserves any trailing `)` or `'` after `host:port`.
        let authority_span_end = rest
            .find(|c: char| matches!(c, '/' | '?' | '#' | ' ' | '\t' | '\r' | '\n' | '"'))
            .unwrap_or(rest.len());
        let span = &rest[..authority_span_end];

        if let Some(at_pos) = span.rfind('@') {
            out.push_str("[REDACTED]@");
            out.push_str(&span[at_pos + 1..]);
        } else {
            out.push_str(span);
        }
        rest = &rest[authority_span_end..];
    }
    out.push_str(rest);
    out
}

fn extract_connection_tokens(headers: &HeaderMap) -> HashSet<String> {
    let mut tokens = HashSet::new();
    for val in headers.get_all(header::CONNECTION) {
        if let Ok(s) = val.to_str() {
            for token in s.split(',') {
                let trimmed = token.trim();
                if !trimmed.is_empty() {
                    tokens.insert(trimmed.to_ascii_lowercase());
                }
            }
        }
    }
    tokens
}

fn is_static_hop_by_hop(name_lower: &str) -> bool {
    matches!(
        name_lower,
        "connection"
            | "keep-alive"
            | "proxy-authenticate"
            | "proxy-authorization"
            | "proxy-connection"
            | "te"
            | "trailers"
            | "transfer-encoding"
            | "upgrade"
    )
}

fn is_allowed_forward_header(
    name: &HeaderName,
    strip_cookie: bool,
    has_transfer_encoding: bool,
    connection_tokens: &HashSet<String>,
) -> bool {
    let lower = name.as_str();
    !(lower == "host"
        || lower == "accept-encoding"
        || (strip_cookie && lower == "cookie")
        || lower.starts_with("x-bridge-")
        || is_static_hop_by_hop(lower)
        || connection_tokens.contains(lower)
        || (has_transfer_encoding && *name == header::CONTENT_LENGTH))
}

fn filter_request_headers(incoming: &HeaderMap, strip_cookie: bool) -> HeaderMap {
    let connection_tokens = extract_connection_tokens(incoming);
    let has_transfer_encoding = incoming.contains_key(header::TRANSFER_ENCODING);
    let mut out = HeaderMap::with_capacity(incoming.len());
    let mut emitted: HashSet<HeaderName> = HashSet::with_capacity(incoming.len());

    // 1. Honor X-Bridge-Header-Order hints (up to MAX_BRIDGE_HEADER_ORDER_ENTRIES valid names),
    //    strictly enforcing is_allowed_forward_header so forbidden headers can never be smuggled.
    if let Some(order_val) = incoming.get(HEADER_BRIDGE_HEADER_ORDER) {
        if let Ok(order_str) = order_val.to_str() {
            let mut processed = 0usize;
            for raw_name in order_str.split(',') {
                if processed >= MAX_BRIDGE_HEADER_ORDER_ENTRIES {
                    break;
                }
                let trimmed = raw_name.trim();
                if trimmed.is_empty() {
                    continue;
                }
                let lower = trimmed.to_ascii_lowercase();
                let Ok(hname) = HeaderName::from_bytes(lower.as_bytes()) else {
                    continue;
                };
                processed += 1;
                if !is_allowed_forward_header(
                    &hname,
                    strip_cookie,
                    has_transfer_encoding,
                    &connection_tokens,
                ) {
                    continue;
                }
                if !emitted.insert(hname.clone()) {
                    continue;
                }
                for value in incoming.get_all(&hname) {
                    out.append(hname.clone(), value.clone());
                }
            }
        }
    }

    // 2. Append all remaining allowed headers in deterministic ASCII lexicographical order
    //    so business headers are never dropped and header ordering stays deterministic even
    //    when X-Bridge-Header-Order is absent or truncated.
    let mut remaining: Vec<HeaderName> = incoming
        .keys()
        .filter(|name| {
            !emitted.contains(*name)
                && is_allowed_forward_header(
                    name,
                    strip_cookie,
                    has_transfer_encoding,
                    &connection_tokens,
                )
        })
        .cloned()
        .collect();
    remaining.sort_by(|a, b| a.as_str().cmp(b.as_str()));

    for name in remaining {
        for value in incoming.get_all(&name) {
            out.append(name.clone(), value.clone());
        }
    }

    out
}

fn copy_response_headers(upstream: &HeaderMap, dst: &mut HeaderMap, strip_set_cookie: bool) {
    let connection_tokens = extract_connection_tokens(upstream);
    let has_transfer_encoding = upstream.contains_key(header::TRANSFER_ENCODING);

    for (name, value) in upstream.iter() {
        let lower = name.as_str();
        if is_static_hop_by_hop(lower)
            || connection_tokens.contains(lower)
            || (strip_set_cookie && name == header::SET_COOKIE)
            || (has_transfer_encoding && name == header::CONTENT_LENGTH)
        {
            continue;
        }
        dst.append(name.clone(), value.clone());
    }
}

fn build_reqwest_client(
    proxy_url: Option<&str>,
    enable_cookie_store: bool,
) -> Result<reqwest::Client, reqwest::Error> {
    let mut builder = reqwest::Client::builder()
        .use_rustls_tls()
        .tcp_nodelay(true)
        .pool_idle_timeout(Duration::from_secs(POOL_IDLE_TIMEOUT_SECS))
        .pool_max_idle_per_host(POOL_MAX_IDLE_PER_HOST)
        .connect_timeout(Duration::from_secs(CONNECT_TIMEOUT_SECS))
        .redirect(reqwest::redirect::Policy::none())
        .http2_keep_alive_interval(Some(Duration::from_secs(HTTP2_KEEP_ALIVE_INTERVAL_SECS)))
        .http2_keep_alive_timeout(Duration::from_secs(HTTP2_KEEP_ALIVE_TIMEOUT_SECS))
        .http2_keep_alive_while_idle(true);

    if enable_cookie_store {
        builder = builder.cookie_store(true);
    }

    builder = match proxy_url {
        Some(url) => builder.proxy(reqwest::Proxy::all(url)?),
        None => builder.no_proxy(),
    };

    builder.build()
}

async fn health_handler(State(state): State<Arc<AppState>>) -> Response {
    let body = format!(
        r#"{{"status":"ok","engine":"reqwest-rustls-aws-lc-rs","accept_encoding":"gzip, zstd","cookie_jar":"per-account","isolated_pools":{},"max_pools":{}}}"#,
        state.proxy_clients.len(),
        state.max_cached_clients
    );
    let mut resp = (StatusCode::OK, body).into_response();
    resp.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("application/json"),
    );
    resp
}

async fn bridge_handler(State(state): State<Arc<AppState>>, req: Request<Body>) -> Response {
    let (parts, body) = req.into_parts();

    // 1. Constant-time auth verification.
    if !verify_auth(&parts.headers, &state.auth_token) {
        return BridgeError::unauthorized().into_response();
    }

    // 2. Parse and strictly validate target URL against allowed hosts.
    let target_url = match get_single_header_str(&parts.headers, HEADER_BRIDGE_TARGET_URL) {
        SingleHeader::Value(raw) => match validate_target_url(raw, &state.allowed_hosts) {
            Ok(url) => url,
            Err(err) => return err.into_response(),
        },
        SingleHeader::Missing => {
            return BridgeError::bad_request("missing X-Bridge-Target-URL").into_response();
        }
        SingleHeader::Invalid => {
            return BridgeError::bad_request("invalid X-Bridge-Target-URL").into_response();
        }
    };

    // 3. Parse optional per-account proxy URL (socks5:// -> socks5h://).
    let normalized_proxy = match get_single_header_str(&parts.headers, HEADER_BRIDGE_PROXY_URL) {
        SingleHeader::Missing => None,
        SingleHeader::Invalid => {
            return BridgeError::bad_request("invalid X-Bridge-Proxy-URL").into_response();
        }
        SingleHeader::Value(raw) if raw.trim().is_empty() => None,
        SingleHeader::Value(raw) => match normalize_proxy_url(raw) {
            Ok(proxy) => Some(proxy),
            Err(err) => return err.into_response(),
        },
    };

    let account_tag = extract_account_pool_tag(&parts.headers);
    let managed_cookie_jar = account_tag != "anon";
    let log_acct = format_account_tag_for_log(&account_tag);
    let log_host = target_url.host_str().unwrap_or("unknown").to_owned();
    let log_proxy = normalized_proxy
        .as_ref()
        .map(|p| p.log_label.clone())
        .unwrap_or_else(|| "direct".to_owned());

    // 4. Acquire per-account isolated reqwest::Client for (account_tag, proxy_url).
    let client = match state.get_or_build_client(
        &account_tag,
        normalized_proxy.as_ref().map(|p| p.url.as_str()),
        &log_proxy,
    ) {
        Ok(c) => c,
        Err(err) => return err.into_response(),
    };

    // 5. Forward headers in X-Bridge-Header-Order wire sequence (strip x-bridge-*,
    //    Accept-Encoding, hop-by-hop, and caller Cookie when Rust owns the per-account
    //    CookieJar so reqwest always emits native `accept-encoding: gzip, zstd` and
    //    isolated per-account cookies while preserving `content-encoding: zstd`).
    let forward_headers = filter_request_headers(&parts.headers, managed_cookie_jar);

    let method = parts.method;
    let log_method = method.clone();
    let mut upstream_req = client.request(method, target_url).headers(forward_headers);

    // 6. Stream request body directly without buffering; omit body on empty requests
    //    so GET/HEAD/empty calls send HTTP/2 END_STREAM on HEADERS cleanly.
    let is_empty_body = body.size_hint().exact() == Some(0) || body.is_end_stream();
    if !is_empty_body {
        upstream_req = upstream_req.body(reqwest::Body::wrap_stream(body.into_data_stream()));
    }

    // 7. Execute upstream request over rustls (aws-lc-rs) + HTTP/2.
    let upstream_resp = match upstream_req.send().await {
        Ok(resp) => resp,
        Err(err) => {
            let (status, client_msg) = if err.is_timeout() {
                (StatusCode::GATEWAY_TIMEOUT, "upstream timeout")
            } else if err.is_connect() {
                (StatusCode::BAD_GATEWAY, "upstream connect failed")
            } else {
                (StatusCode::BAD_GATEWAY, "upstream request failed")
            };
            warn!(
                method = %log_method,
                target_host = %log_host,
                proxy = %log_proxy,
                is_timeout = err.is_timeout(),
                is_connect = err.is_connect(),
                error = %redact_credentials(&err.to_string()),
                "upstream bridge request failed"
            );
            return json_error(status, client_msg);
        }
    };

    let status = upstream_resp.status();
    debug!(
        method = %log_method,
        acct = %log_acct,
        target_host = %log_host,
        proxy = %log_proxy,
        pools = state.proxy_clients.len(),
        status = status.as_u16(),
        version = ?upstream_resp.version(),
        "upstream response headers received"
    );

    // 8. Copy upstream status & headers (reqwest already strips Content-Encoding/Content-Length
    //    on auto-decompressed responses; strip Set-Cookie when Rust owns the per-account
    //    CookieJar so downstream callers cannot store or leak cookies across accounts).
    let mut resp_builder = Response::builder().status(status);
    if let Some(headers_mut) = resp_builder.headers_mut() {
        copy_response_headers(upstream_resp.headers(), headers_mut, managed_cookie_jar);
    }

    // 9. Stream transparently decompressed upstream response bytes directly back (zero-buffer SSE).
    let stream_host = log_host;
    let stream_proxy = log_proxy;
    let body_stream = upstream_resp.bytes_stream().inspect_err(move |err| {
        warn!(
            target_host = %stream_host,
            proxy = %stream_proxy,
            error = %redact_credentials(&err.to_string()),
            "upstream response stream interrupted"
        );
    });

    match resp_builder.body(Body::from_stream(body_stream)) {
        Ok(response) => response,
        Err(err) => {
            error!(error = %err, "failed to construct downstream response");
            json_error(StatusCode::INTERNAL_SERVER_ERROR, "response build error")
        }
    }
}

fn parse_allowed_hosts(raw: &str) -> HashSet<String> {
    raw.split(',')
        .map(str::trim)
        .filter(|h| !h.is_empty())
        .map(str::to_ascii_lowercase)
        .collect()
}

fn env_u64(key: &str, default: u64, min: u64) -> u64 {
    std::env::var(key)
        .ok()
        .and_then(|v| v.trim().parse::<u64>().ok())
        .map(|v| v.max(min))
        .unwrap_or(default)
}

fn env_usize(key: &str, default: usize, min: usize) -> usize {
    std::env::var(key)
        .ok()
        .and_then(|v| v.trim().parse::<usize>().ok())
        .map(|v| v.max(min))
        .unwrap_or(default)
}

async fn shutdown_signal() {
    let ctrl_c = async {
        if let Err(err) = tokio::signal::ctrl_c().await {
            error!(error = %err, "failed to install Ctrl+C signal handler");
        }
    };

    #[cfg(unix)]
    let terminate = async {
        match tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()) {
            Ok(mut signal) => {
                signal.recv().await;
            }
            Err(err) => {
                error!(error = %err, "failed to install SIGTERM signal handler");
                std::future::pending::<()>().await;
            }
        }
    };

    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        _ = ctrl_c => info!("received SIGINT, shutting down gracefully"),
        _ = terminate => info!("received SIGTERM, shutting down gracefully"),
    }
}

#[tokio::main]
async fn main() {
    let env_filter = tracing_subscriber::EnvFilter::try_from_default_env()
        .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("codex_tls_bridge=info"));
    tracing_subscriber::fmt()
        .with_env_filter(env_filter)
        .with_target(false)
        .compact()
        .init();

    // Install rustls aws-lc-rs CryptoProvider explicitly before constructing any reqwest::Client.
    if rustls::crypto::aws_lc_rs::default_provider()
        .install_default()
        .is_err()
    {
        warn!("rustls CryptoProvider was already installed prior to startup");
    }

    let auth_token = match std::env::var("BRIDGE_AUTH_TOKEN")
        .ok()
        .and_then(|val| {
            let trimmed = val.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(trimmed.as_bytes().to_vec())
            }
        }) {
        Some(bytes) => bytes,
        None => {
            error!("BRIDGE_AUTH_TOKEN environment variable is required and must not be empty");
            std::process::exit(1);
        }
    };

    let allowed_hosts_raw =
        std::env::var("BRIDGE_ALLOWED_HOSTS").unwrap_or_else(|_| DEFAULT_ALLOWED_HOSTS.to_owned());
    let allowed_hosts = parse_allowed_hosts(&allowed_hosts_raw);
    if allowed_hosts.is_empty() {
        error!("BRIDGE_ALLOWED_HOSTS must contain at least one allowed host");
        std::process::exit(1);
    }

    let listen_addr_raw =
        std::env::var("BRIDGE_LISTEN_ADDR").unwrap_or_else(|_| DEFAULT_LISTEN_ADDR.to_owned());
    let listen_addr: SocketAddr = match listen_addr_raw.trim().parse() {
        Ok(addr) => addr,
        Err(err) => {
            error!(
                listen_addr = %listen_addr_raw,
                error = %err,
                "invalid BRIDGE_LISTEN_ADDR"
            );
            std::process::exit(1);
        }
    };

    let max_cached_clients = env_usize("BRIDGE_MAX_CACHED_CLIENTS", DEFAULT_MAX_CACHED_CLIENTS, 1);
    let client_idle_ttl_secs = env_u64(
        "BRIDGE_CLIENT_IDLE_TTL_SECS",
        DEFAULT_CLIENT_IDLE_TTL_SECS,
        60,
    );
    let cleanup_interval_secs = env_u64(
        "BRIDGE_CLEANUP_INTERVAL_SECS",
        DEFAULT_CLEANUP_INTERVAL_SECS,
        30,
    );

    // Eagerly build the anonymous direct client on startup to verify rustls + aws-lc-rs initialization
    // (cookie store disabled so anonymous requests never bleed cookies across calls).
    let direct_client = match build_reqwest_client(None, false) {
        Ok(client) => client,
        Err(err) => {
            error!(error = %err, "failed to initialize direct reqwest rustls client");
            std::process::exit(1);
        }
    };

    let state = Arc::new(AppState {
        auth_token,
        allowed_hosts,
        direct_client,
        proxy_clients: DashMap::new(),
        max_cached_clients,
        client_idle_ttl_secs,
        started_at: Instant::now(),
    });

    // Background task evicting idle proxy clients every 5 minutes (default).
    let cleanup_state = Arc::clone(&state);
    tokio::spawn(async move {
        let mut ticker = tokio::time::interval(Duration::from_secs(cleanup_interval_secs));
        ticker.tick().await; // skip immediate tick at t=0
        loop {
            ticker.tick().await;
            let (evicted, remaining) = cleanup_state.evict_idle_clients();
            if evicted > 0 {
                info!(
                    evicted,
                    remaining, "evicted idle proxied reqwest clients from cache"
                );
            } else {
                debug!(remaining, "proxy client cache sweep complete");
            }
        }
    });

    let mut hosts_sorted: Vec<String> = state.allowed_hosts.iter().cloned().collect();
    hosts_sorted.sort_unstable();

    let app = Router::new()
        .route("/health", get(health_handler))
        .route("/", any(bridge_handler))
        .route("/*path", any(bridge_handler))
        .with_state(state);

    let listener = match TcpListener::bind(listen_addr).await {
        Ok(l) => l,
        Err(err) => {
            error!(listen_addr = %listen_addr, error = %err, "failed to bind TCP listener");
            std::process::exit(1);
        }
    };

    info!(
        listen_addr = %listen_addr,
        allowed_hosts = ?hosts_sorted,
        max_cached_clients,
        client_idle_ttl_secs,
        engine = "reqwest-rustls-aws-lc-rs",
        accept_encoding = "gzip, zstd",
        cookie_jar = "per-account",
        "codex-tls-bridge listening"
    );

    if let Err(err) = axum::serve(listener, app)
        .with_graceful_shutdown(shutdown_signal())
        .await
    {
        error!(error = %err, "HTTP server terminated with error");
        std::process::exit(1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn auth_constant_time_check() {
        let auth_hdr = HeaderName::from_static(HEADER_BRIDGE_AUTH);
        let mut headers = HeaderMap::new();
        assert!(!verify_auth(&headers, b"secret-token"));

        headers.insert(auth_hdr.clone(), HeaderValue::from_static("wrong-token"));
        assert!(!verify_auth(&headers, b"secret-token"));

        headers.insert(auth_hdr.clone(), HeaderValue::from_static("secret-token"));
        assert!(verify_auth(&headers, b"secret-token"));

        // Duplicate headers must be rejected.
        headers.append(auth_hdr, HeaderValue::from_static("secret-token"));
        assert!(!verify_auth(&headers, b"secret-token"));
    }

    #[test]
    fn target_url_validation_and_ssrf_guards() {
        let allowed = parse_allowed_hosts(DEFAULT_ALLOWED_HOSTS);

        assert!(validate_target_url("https://chatgpt.com/backend-api/codex/responses", &allowed).is_ok());
        assert!(validate_target_url("https://CHATGPT.COM:443/v1/test", &allowed).is_ok());
        assert!(validate_target_url("https://api.openai.com/v1/responses", &allowed).is_ok());
        assert!(validate_target_url("https://auth.openai.com/oauth/token", &allowed).is_ok());

        // Reject HTTP, unauthorized hosts, subdomain bypasses, trailing dots, non-443 ports, userinfo.
        assert!(validate_target_url("http://chatgpt.com/backend-api/codex/responses", &allowed).is_err());
        assert!(validate_target_url("https://evil.chatgpt.com/x", &allowed).is_err());
        assert!(validate_target_url("https://chatgpt.com.evil.com/x", &allowed).is_err());
        assert!(validate_target_url("https://chatgpt.com./x", &allowed).is_err());
        assert!(validate_target_url("https://chatgpt.com:8443/x", &allowed).is_err());
        assert!(validate_target_url("https://user@chatgpt.com/x", &allowed).is_err());
        assert!(validate_target_url("https://127.0.0.1/x", &allowed).is_err());
    }

    #[test]
    fn proxy_socks5_upgrades_to_socks5h_and_redacts_log() {
        let p = normalize_proxy_url("socks5://alice:s3cr3t@10.0.0.1:1080").unwrap();
        assert_eq!(p.url, "socks5h://alice:s3cr3t@10.0.0.1:1080");
        assert_eq!(p.log_label, "socks5h://10.0.0.1:1080");

        let p2 = normalize_proxy_url("http://user:pass@proxy.example:8080").unwrap();
        assert_eq!(p2.url, "http://user:pass@proxy.example:8080/");
        assert_eq!(p2.log_label, "http://proxy.example:8080");

        assert!(normalize_proxy_url("file:///etc/passwd").is_err());
    }

    #[test]
    fn credential_redaction_in_error_text() {
        let raw = "connect failed via socks5h://alice:p@ssword@1.2.3.4:1080/path (timeout)";
        assert_eq!(
            redact_credentials(raw),
            "connect failed via socks5h://[REDACTED]@1.2.3.4:1080/path (timeout)"
        );

        // Passwords containing `'`, `)`, and `@` inside wrapped error messages must still redact.
        assert_eq!(
            redact_credentials("(via socks5h://alice:my'sec)ret@1.2.3.4:1080)"),
            "(via socks5h://[REDACTED]@1.2.3.4:1080)"
        );
        assert_eq!(
            redact_credentials("(via socks5h://alice:my'secret)pw@1.2.3.4:1080)"),
            "(via socks5h://[REDACTED]@1.2.3.4:1080)"
        );
        assert_eq!(
            redact_credentials("(via socks5h://alice:my'sec)r@et@1.2.3.4:1080)"),
            "(via socks5h://[REDACTED]@1.2.3.4:1080)"
        );
        assert_eq!(
            redact_credentials("'socks5h://u:p'w@1.2.3.4:1080'"),
            "'socks5h://[REDACTED]@1.2.3.4:1080'"
        );
        assert_eq!(
            redact_credentials("https://chatgpt.com/v1 (ok)"),
            "https://chatgpt.com/v1 (ok)"
        );
        assert_eq!(
            redact_credentials(
                "proxy \"socks5h://u:my'p)w@1.2.3.4:1080\" failed for https://chatgpt.com/v1"
            ),
            "proxy \"socks5h://[REDACTED]@1.2.3.4:1080\" failed for https://chatgpt.com/v1"
        );
    }

    #[test]
    fn request_header_filtering_strips_bridge_and_hop_by_hop() {
        let mut incoming = HeaderMap::new();
        incoming.insert(header::HOST, HeaderValue::from_static("codex-tls-bridge:8090"));
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_AUTH),
            HeaderValue::from_static("top-secret"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_TARGET_URL),
            HeaderValue::from_static("https://chatgpt.com/backend-api/codex/responses"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_PROXY_URL),
            HeaderValue::from_static("socks5://u:p@1.2.3.4:1080"),
        );
        incoming.insert(
            HeaderName::from_static("x-bridge-extra"),
            HeaderValue::from_static("internal"),
        );
        incoming.insert(
            header::CONNECTION,
            HeaderValue::from_static("keep-alive, x-custom-hop"),
        );
        incoming.insert(
            HeaderName::from_static("x-custom-hop"),
            HeaderValue::from_static("drop-me"),
        );
        incoming.insert(
            header::USER_AGENT,
            HeaderValue::from_static("codex_cli_rs/0.114.0"),
        );
        incoming.insert(
            header::ACCEPT_ENCODING,
            HeaderValue::from_static("zstd, gzip, br"),
        );
        incoming.insert(
            header::COOKIE,
            HeaderValue::from_static("__cf_bm=explicit-cookie"),
        );
        incoming.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer tok"),
        );

        // Account-scoped mode (strip_cookie = true): strips incoming Cookie AND Accept-Encoding
        // so callers cannot override or contaminate reqwest's per-account CookieJar.
        let managed = filter_request_headers(&incoming, true);
        assert!(!managed.contains_key(header::HOST));
        assert!(!managed.contains_key(HEADER_BRIDGE_AUTH));
        assert!(!managed.contains_key(HEADER_BRIDGE_TARGET_URL));
        assert!(!managed.contains_key(HEADER_BRIDGE_PROXY_URL));
        assert!(!managed.contains_key("x-bridge-extra"));
        assert!(!managed.contains_key(header::CONNECTION));
        assert!(!managed.contains_key("x-custom-hop"));
        // Caller Accept-Encoding must be stripped so reqwest always emits native `gzip, zstd`.
        assert!(!managed.contains_key(header::ACCEPT_ENCODING));
        assert!(!managed.contains_key(header::COOKIE));
        assert_eq!(
            managed.get(header::USER_AGENT).unwrap(),
            "codex_cli_rs/0.114.0"
        );
        assert_eq!(managed.get(header::AUTHORIZATION).unwrap(), "Bearer tok");

        // Anonymous mode (strip_cookie = false): preserves explicit Cookie pass-through
        // while still stripping Accept-Encoding, x-bridge-*, and hop-by-hop headers.
        let anon = filter_request_headers(&incoming, false);
        assert!(!anon.contains_key(header::HOST));
        assert!(!anon.contains_key(HEADER_BRIDGE_AUTH));
        assert!(!anon.contains_key(HEADER_BRIDGE_TARGET_URL));
        assert!(!anon.contains_key(HEADER_BRIDGE_PROXY_URL));
        assert!(!anon.contains_key("x-bridge-extra"));
        assert!(!anon.contains_key(header::CONNECTION));
        assert!(!anon.contains_key("x-custom-hop"));
        assert!(!anon.contains_key(header::ACCEPT_ENCODING));
        assert_eq!(
            anon.get(header::COOKIE).unwrap(),
            "__cf_bm=explicit-cookie"
        );
        assert_eq!(
            anon.get(header::USER_AGENT).unwrap(),
            "codex_cli_rs/0.114.0"
        );
        assert_eq!(anon.get(header::AUTHORIZATION).unwrap(), "Bearer tok");
    }

    #[test]
    fn response_header_copy_preserves_multi_set_cookie_and_encoding() {
        let mut upstream = HeaderMap::new();
        upstream.insert(header::CONTENT_ENCODING, HeaderValue::from_static("zstd"));
        upstream.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("text/event-stream"),
        );
        upstream.insert(
            header::TRANSFER_ENCODING,
            HeaderValue::from_static("chunked"),
        );
        upstream.append(header::SET_COOKIE, HeaderValue::from_static("a=1; Path=/"));
        upstream.append(header::SET_COOKIE, HeaderValue::from_static("b=2; Path=/"));
        upstream.insert(
            HeaderName::from_static("x-codex-primary-used-percent"),
            HeaderValue::from_static("12"),
        );

        // Anonymous mode (strip_set_cookie = false): preserves multi-value Set-Cookie.
        let mut anon_dst = HeaderMap::new();
        copy_response_headers(&upstream, &mut anon_dst, false);

        assert!(!anon_dst.contains_key(header::TRANSFER_ENCODING));
        assert_eq!(anon_dst.get(header::CONTENT_ENCODING).unwrap(), "zstd");
        assert_eq!(
            anon_dst.get(header::CONTENT_TYPE).unwrap(),
            "text/event-stream"
        );
        assert_eq!(anon_dst.get_all(header::SET_COOKIE).iter().count(), 2);
        assert_eq!(anon_dst.get("x-codex-primary-used-percent").unwrap(), "12");

        // Account-scoped mode (strip_set_cookie = true): Rust CookieJar already stored
        // Set-Cookie, so strip it while preserving content-type, x-codex-*, etc.
        let mut managed_dst = HeaderMap::new();
        copy_response_headers(&upstream, &mut managed_dst, true);

        assert!(!managed_dst.contains_key(header::TRANSFER_ENCODING));
        assert!(!managed_dst.contains_key(header::SET_COOKIE));
        assert_eq!(managed_dst.get(header::CONTENT_ENCODING).unwrap(), "zstd");
        assert_eq!(
            managed_dst.get(header::CONTENT_TYPE).unwrap(),
            "text/event-stream"
        );
        assert_eq!(
            managed_dst.get("x-codex-primary-used-percent").unwrap(),
            "12"
        );
    }

    #[test]
    fn per_account_pool_isolation_separates_siblings_on_same_proxy() {
        let mut h_a = HeaderMap::new();
        h_a.insert(
            HeaderName::from_static(HEADER_CHATGPT_ACCOUNT_ID),
            HeaderValue::from_static("acct-1111-aaaa"),
        );
        let mut h_b = HeaderMap::new();
        h_b.insert(
            HeaderName::from_static(HEADER_CHATGPT_ACCOUNT_ID),
            HeaderValue::from_static("acct-2222-bbbb"),
        );
        let mut h_auth_only = HeaderMap::new();
        h_auth_only.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer super-secret-jwt-token"),
        );

        let tag_a = extract_account_pool_tag(&h_a);
        let tag_b = extract_account_pool_tag(&h_b);
        let tag_auth = extract_account_pool_tag(&h_auth_only);

        assert_eq!(tag_a, "cg:acct-1111-aaaa");
        assert_eq!(tag_b, "cg:acct-2222-bbbb");
        assert!(tag_auth.starts_with("auth:"));
        assert!(!tag_auth.contains("super-secret"));

        let shared_proxy = Some("socks5h://u:p@198.51.100.10:1080");
        assert_ne!(
            build_pool_cache_key(&tag_a, shared_proxy),
            build_pool_cache_key(&tag_b, shared_proxy)
        );
        assert_eq!(
            build_pool_cache_key(&tag_a, shared_proxy),
            build_pool_cache_key(&tag_a, shared_proxy)
        );
        assert_eq!(format_account_tag_for_log(&tag_a), "cg:acct-111");
    }

    #[test]
    fn build_reqwest_client_cookie_jar_and_account_tag_priority() {
        // Install aws-lc-rs CryptoProvider idempotently for rustls client construction.
        let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();

        assert!(build_reqwest_client(None, true).is_ok());
        assert!(build_reqwest_client(None, false).is_ok());

        // Verify x-bridge-account-id takes priority over chatgpt-account-id and authorization.
        let mut headers = HeaderMap::new();
        headers.insert(
            HeaderName::from_static(HEADER_BRIDGE_ACCOUNT_ID),
            HeaderValue::from_static("sub2api-42"),
        );
        headers.insert(
            HeaderName::from_static(HEADER_CHATGPT_ACCOUNT_ID),
            HeaderValue::from_static("acct-1111-aaaa"),
        );
        headers.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer super-secret-jwt-token"),
        );
        assert_eq!(extract_account_pool_tag(&headers), "aid:sub2api-42");

        headers.remove(HEADER_BRIDGE_ACCOUNT_ID);
        assert_eq!(extract_account_pool_tag(&headers), "cg:acct-1111-aaaa");

        headers.remove(HEADER_CHATGPT_ACCOUNT_ID);
        let auth_tag = extract_account_pool_tag(&headers);
        assert!(auth_tag.starts_with("auth:"));
        assert!(!auth_tag.contains("super-secret"));

        headers.remove(header::AUTHORIZATION);
        assert_eq!(extract_account_pool_tag(&headers), "anon");
        assert_eq!(DEFAULT_MAX_CACHED_CLIENTS, 1024);
    }

    #[test]
    fn filter_request_headers_honors_bridge_header_order_and_appends_remaining() {
        let mut incoming = HeaderMap::new();
        // Insert headers in deliberately scrambled order.
        incoming.insert(
            header::USER_AGENT,
            HeaderValue::from_static("codex_cli_rs/0.114.0 (Ubuntu 24.04; x86_64) xterm-256color"),
        );
        incoming.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer tok-123"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_CHATGPT_ACCOUNT_ID),
            HeaderValue::from_static("acct-9999"),
        );
        incoming.insert(
            HeaderName::from_static("originator"),
            HeaderValue::from_static("codex_cli_rs"),
        );
        incoming.insert(
            header::CONTENT_ENCODING,
            HeaderValue::from_static("zstd"),
        );
        incoming.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/json"),
        );
        incoming.insert(
            header::ACCEPT,
            HeaderValue::from_static("text/event-stream"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-beta-features"),
            HeaderValue::from_static("responses_websockets"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-turn-state"),
            HeaderValue::from_static("turn-state-val"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-turn-metadata"),
            HeaderValue::from_static(r#"{"cwd":"/workspace"}"#),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-window-id"),
            HeaderValue::from_static("win-01"),
        );
        incoming.insert(
            HeaderName::from_static("x-client-request-id"),
            HeaderValue::from_static("req-01"),
        );
        incoming.insert(
            HeaderName::from_static("session_id"),
            HeaderValue::from_static("sess-01"),
        );
        incoming.insert(
            HeaderName::from_static("openai-beta"),
            HeaderValue::from_static("responses=experimental"),
        );
        incoming.insert(
            HeaderName::from_static("version"),
            HeaderValue::from_static("0.114.0"),
        );
        // Multi-value header listed in order hint.
        incoming.append(
            HeaderName::from_static("x-multi-ordered"),
            HeaderValue::from_static("first"),
        );
        incoming.append(
            HeaderName::from_static("x-multi-ordered"),
            HeaderValue::from_static("second"),
        );
        // Remaining unlisted headers (including a multi-value header) to verify
        // deterministic ASCII lexicographical append at the tail.
        incoming.insert(
            HeaderName::from_static("x-zebra"),
            HeaderValue::from_static("z-val"),
        );
        incoming.append(
            HeaderName::from_static("x-alpha"),
            HeaderValue::from_static("a1"),
        );
        incoming.append(
            HeaderName::from_static("x-alpha"),
            HeaderValue::from_static("a2"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_HEADER_ORDER),
            HeaderValue::from_static(
                " Version , OpenAI-Beta , session_id, x-client-request-id, x-codex-window-id, \
                 x-codex-turn-metadata, x-codex-turn-state, x-codex-beta-features, accept, \
                 content-type, content-encoding, originator, chatgpt-account-id, authorization, \
                 user-agent, x-multi-ordered, x-absent-header ",
            ),
        );

        let out = filter_request_headers(&incoming, true);
        assert!(!out.contains_key(HEADER_BRIDGE_HEADER_ORDER));
        assert_eq!(out.get(header::CONTENT_ENCODING).unwrap(), "zstd");

        let emitted_pairs: Vec<(&str, &str)> = out
            .iter()
            .map(|(k, v)| (k.as_str(), v.to_str().unwrap()))
            .collect();

        assert_eq!(
            emitted_pairs,
            vec![
                ("version", "0.114.0"),
                ("openai-beta", "responses=experimental"),
                ("session_id", "sess-01"),
                ("x-client-request-id", "req-01"),
                ("x-codex-window-id", "win-01"),
                ("x-codex-turn-metadata", r#"{"cwd":"/workspace"}"#),
                ("x-codex-turn-state", "turn-state-val"),
                ("x-codex-beta-features", "responses_websockets"),
                ("accept", "text/event-stream"),
                ("content-type", "application/json"),
                ("content-encoding", "zstd"),
                ("originator", "codex_cli_rs"),
                ("chatgpt-account-id", "acct-9999"),
                ("authorization", "Bearer tok-123"),
                (
                    "user-agent",
                    "codex_cli_rs/0.114.0 (Ubuntu 24.04; x86_64) xterm-256color"
                ),
                ("x-multi-ordered", "first"),
                ("x-multi-ordered", "second"),
                ("x-alpha", "a1"),
                ("x-alpha", "a2"),
                ("x-zebra", "z-val"),
            ]
        );

        // Without X-Bridge-Header-Order, remaining allowed headers must be deterministically
        // sorted in ASCII lexicographical order.
        let mut no_order = HeaderMap::new();
        no_order.insert(HeaderName::from_static("x-z"), HeaderValue::from_static("3"));
        no_order.insert(HeaderName::from_static("x-a"), HeaderValue::from_static("1"));
        no_order.insert(HeaderName::from_static("x-m"), HeaderValue::from_static("2"));
        let deterministic = filter_request_headers(&no_order, true);
        let det_keys: Vec<&str> = deterministic.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(det_keys, vec!["x-a", "x-m", "x-z"]);
    }

    #[test]
    fn filter_request_headers_order_cannot_smuggle_forbidden_headers() {
        let mut incoming = HeaderMap::new();
        incoming.insert(
            header::HOST,
            HeaderValue::from_static("codex-tls-bridge:8090"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_AUTH),
            HeaderValue::from_static("super-secret-token"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_TARGET_URL),
            HeaderValue::from_static("https://chatgpt.com/backend-api/codex/responses"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_PROXY_URL),
            HeaderValue::from_static("socks5://u:p@1.2.3.4:1080"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_ACCOUNT_ID),
            HeaderValue::from_static("sub2api-7"),
        );
        incoming.insert(
            header::COOKIE,
            HeaderValue::from_static("__cf_bm=smuggled"),
        );
        incoming.insert(
            header::ACCEPT_ENCODING,
            HeaderValue::from_static("br, deflate"),
        );
        incoming.insert(
            header::CONNECTION,
            HeaderValue::from_static("keep-alive, x-custom-hop"),
        );
        incoming.insert(
            HeaderName::from_static("keep-alive"),
            HeaderValue::from_static("timeout=5"),
        );
        incoming.insert(
            HeaderName::from_static("x-custom-hop"),
            HeaderValue::from_static("drop-me"),
        );
        incoming.insert(
            header::TRANSFER_ENCODING,
            HeaderValue::from_static("chunked"),
        );
        incoming.insert(header::CONTENT_LENGTH, HeaderValue::from_static("128"));
        incoming.insert(
            header::PROXY_AUTHORIZATION,
            HeaderValue::from_static("Basic secret"),
        );
        incoming.insert(
            HeaderName::from_static("proxy-connection"),
            HeaderValue::from_static("keep-alive"),
        );
        incoming.insert(
            header::USER_AGENT,
            HeaderValue::from_static("codex_cli_rs/0.114.0"),
        );
        incoming.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer ok"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_HEADER_ORDER),
            HeaderValue::from_static(
                "host,x-bridge-auth,x-bridge-target-url,x-bridge-proxy-url,x-bridge-account-id,\
                 x-bridge-header-order,cookie,accept-encoding,connection,keep-alive,x-custom-hop,\
                 transfer-encoding,content-length,proxy-authorization,proxy-connection,\
                 user-agent,authorization",
            ),
        );

        let managed = filter_request_headers(&incoming, true);
        let managed_keys: Vec<&str> = managed.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(managed_keys, vec!["user-agent", "authorization"]);

        // Even when strip_cookie = false (anonymous mode), only cookie is allowed while
        // host, x-bridge-*, accept-encoding, connection, hop-by-hop, and TE+CL stay blocked.
        let anon = filter_request_headers(&incoming, false);
        let anon_keys: Vec<&str> = anon.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(anon_keys, vec!["cookie", "user-agent", "authorization"]);
    }

    #[test]
    fn filter_request_headers_caps_order_entries_at_64_and_deduplicates() {
        // Part A: 70 distinct headers requested in reverse order -> first 64 follow the order
        // hint, remaining 6 are preserved and appended in ascending ASCII lexicographical order.
        let mut incoming = HeaderMap::new();
        for i in 0..70 {
            let name = HeaderName::from_bytes(format!("x-h-{i:02}").as_bytes()).unwrap();
            let val = HeaderValue::from_str(&format!("v-{i:02}")).unwrap();
            incoming.insert(name, val);
        }
        let reverse_order = (0..70)
            .rev()
            .map(|i| format!("x-h-{i:02}"))
            .collect::<Vec<_>>()
            .join(",");
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_HEADER_ORDER),
            HeaderValue::from_str(&reverse_order).unwrap(),
        );

        let out = filter_request_headers(&incoming, true);
        let out_keys: Vec<&str> = out.iter().map(|(k, _)| k.as_str()).collect();
        let mut expected: Vec<String> = (6..70).rev().map(|i| format!("x-h-{i:02}")).collect();
        expected.extend((0..6).map(|i| format!("x-h-{i:02}")));
        let expected_refs: Vec<&str> = expected.iter().map(String::as_str).collect();
        assert_eq!(out_keys.len(), 70);
        assert_eq!(out_keys, expected_refs);

        // Part B: duplicate entries (including on a multi-value header) + invalid/empty tokens
        // are safely deduplicated and truncated at 64 without dropping any allowed headers.
        let mut dup_incoming = HeaderMap::new();
        dup_incoming.append(
            HeaderName::from_static("x-h-69"),
            HeaderValue::from_static("first"),
        );
        dup_incoming.append(
            HeaderName::from_static("x-h-69"),
            HeaderValue::from_static("second"),
        );
        for i in 0..69 {
            let name = HeaderName::from_bytes(format!("x-h-{i:02}").as_bytes()).unwrap();
            dup_incoming.insert(name, HeaderValue::from_str(&format!("v-{i:02}")).unwrap());
        }
        let mut parts = vec![
            "".to_owned(),
            "   ".to_owned(),
            "invalid header name".to_owned(),
            "x-h-69".to_owned(),
            "X-H-69".to_owned(),
        ];
        parts.extend((0..69).rev().map(|i| format!("x-h-{i:02}")));
        dup_incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_HEADER_ORDER),
            HeaderValue::from_str(&parts.join(",")).unwrap(),
        );

        let dup_out = filter_request_headers(&dup_incoming, true);
        // x-h-69 must keep its exact 2 values (not 4) and appear first.
        let h69_vals: Vec<&str> = dup_out
            .get_all("x-h-69")
            .iter()
            .map(|v| v.to_str().unwrap())
            .collect();
        assert_eq!(h69_vals, vec!["first", "second"]);

        // Total entries = 69 single-value + 2 values for x-h-69 = 71 (zero headers dropped).
        assert_eq!(dup_out.len(), 71);
        // 64 valid entries processed: x-h-69 (slot 1), x-h-69 dup (slot 2), x-h-68..=x-h-07 (slots 3..=64);
        // remaining x-h-00..=x-h-06 follow in ascending ASCII order.
        let mut unique_keys = Vec::with_capacity(70);
        for (k, _) in dup_out.iter() {
            if unique_keys.last().copied() != Some(k.as_str()) {
                unique_keys.push(k.as_str());
            }
        }
        let mut expected_dup: Vec<String> = (7..70).rev().map(|i| format!("x-h-{i:02}")).collect();
        expected_dup.extend((0..7).map(|i| format!("x-h-{i:02}")));
        let expected_dup_refs: Vec<&str> = expected_dup.iter().map(String::as_str).collect();
        assert_eq!(unique_keys, expected_dup_refs);
    }

    #[tokio::test]
    async fn reqwest_emits_exact_wire_header_order_from_bridge_header_order() {
        let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        let server_task = tokio::spawn(async move {
            let (stream, _) = listener.accept().await.unwrap();
            let mut raw = Vec::with_capacity(4096);
            let mut chunk = [0u8; 1024];

            let header_end = tokio::time::timeout(Duration::from_secs(5), async {
                loop {
                    if let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n") {
                        return pos;
                    }
                    stream.readable().await.unwrap();
                    match stream.try_read(&mut chunk) {
                        Ok(0) => panic!("EOF before complete HTTP request headers"),
                        Ok(n) => raw.extend_from_slice(&chunk[..n]),
                        Err(ref err) if err.kind() == std::io::ErrorKind::WouldBlock => continue,
                        Err(err) => panic!("read failed: {err}"),
                    }
                }
            })
            .await
            .expect("timed out waiting for raw HTTP headers");

            let resp = b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok";
            let mut written = 0;
            while written < resp.len() {
                stream.writable().await.unwrap();
                match stream.try_write(&resp[written..]) {
                    Ok(0) => break,
                    Ok(n) => written += n,
                    Err(ref err) if err.kind() == std::io::ErrorKind::WouldBlock => continue,
                    Err(err) => panic!("write failed: {err}"),
                }
            }

            let head = std::str::from_utf8(&raw[..header_end]).unwrap();
            let mut wire_headers = Vec::new();
            for line in head.split("\r\n").skip(1) {
                if let Some((name, value)) = line.split_once(':') {
                    wire_headers.push((name.trim().to_ascii_lowercase(), value.trim().to_owned()));
                }
            }
            wire_headers
        });

        let expected_codex_order = vec![
            "version",
            "openai-beta",
            "session_id",
            "x-client-request-id",
            "x-codex-window-id",
            "x-codex-turn-metadata",
            "x-codex-turn-state",
            "x-codex-beta-features",
            "accept",
            "content-type",
            "content-encoding",
            "originator",
            "chatgpt-account-id",
            "authorization",
            "user-agent",
        ];

        let mut incoming = HeaderMap::new();
        // Insert in reverse/scrambled order plus forbidden headers to verify both filtering
        // and exact wire ordering through real reqwest 0.12 + hyper.
        incoming.insert(
            header::USER_AGENT,
            HeaderValue::from_static("codex_cli_rs/0.114.0 (Ubuntu 24.04; x86_64) xterm-256color"),
        );
        incoming.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer wire-test-token"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_CHATGPT_ACCOUNT_ID),
            HeaderValue::from_static("acct-wire-test"),
        );
        incoming.insert(
            HeaderName::from_static("originator"),
            HeaderValue::from_static("codex_cli_rs"),
        );
        incoming.insert(
            header::CONTENT_ENCODING,
            HeaderValue::from_static("zstd"),
        );
        incoming.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/json"),
        );
        incoming.insert(
            header::ACCEPT,
            HeaderValue::from_static("text/event-stream"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-beta-features"),
            HeaderValue::from_static("responses_websockets"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-turn-state"),
            HeaderValue::from_static("turn-wire-state"),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-turn-metadata"),
            HeaderValue::from_static(r#"{"cwd":"/repo"}"#),
        );
        incoming.insert(
            HeaderName::from_static("x-codex-window-id"),
            HeaderValue::from_static("win-wire"),
        );
        incoming.insert(
            HeaderName::from_static("x-client-request-id"),
            HeaderValue::from_static("req-wire"),
        );
        incoming.insert(
            HeaderName::from_static("session_id"),
            HeaderValue::from_static("sess-wire"),
        );
        incoming.insert(
            HeaderName::from_static("openai-beta"),
            HeaderValue::from_static("responses=experimental"),
        );
        incoming.insert(
            HeaderName::from_static("version"),
            HeaderValue::from_static("0.114.0"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_AUTH),
            HeaderValue::from_static("bridge-secret"),
        );
        incoming.insert(
            header::COOKIE,
            HeaderValue::from_static("__cf_bm=must-not-leak"),
        );
        incoming.insert(
            header::ACCEPT_ENCODING,
            HeaderValue::from_static("br"),
        );
        incoming.insert(
            HeaderName::from_static(HEADER_BRIDGE_HEADER_ORDER),
            HeaderValue::from_str(&format!(
                "host,x-bridge-auth,cookie,accept-encoding,{}",
                expected_codex_order.join(",")
            ))
            .unwrap(),
        );

        let forward_headers = filter_request_headers(&incoming, true);
        let client = build_reqwest_client(None, false).unwrap();
        let resp = client
            .post(format!("http://{addr}/backend-api/codex/responses"))
            .headers(forward_headers)
            .body(b"zstd-payload".to_vec())
            .send()
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::OK);

        let wire_headers = server_task.await.unwrap();
        let wire_names: Vec<&str> = wire_headers.iter().map(|(k, _)| k.as_str()).collect();

        // Forbidden headers must never appear on the wire.
        assert!(!wire_names.contains(&HEADER_BRIDGE_AUTH));
        assert!(!wire_names.contains(&HEADER_BRIDGE_HEADER_ORDER));
        assert!(!wire_names.contains(&"cookie"));

        // `content-encoding: zstd` must survive untouched, and reqwest must inject its native
        // `accept-encoding` (gzip + zstd, no br).
        let content_encoding = wire_headers
            .iter()
            .find(|(k, _)| k == "content-encoding")
            .map(|(_, v)| v.as_str());
        assert_eq!(content_encoding, Some("zstd"));

        let accept_encoding = wire_headers
            .iter()
            .find(|(k, _)| k == "accept-encoding")
            .map(|(_, v)| v.as_str())
            .expect("reqwest must emit native accept-encoding");
        assert!(accept_encoding.contains("gzip"));
        assert!(accept_encoding.contains("zstd"));
        assert!(!accept_encoding.contains("br"));

        // Extract forwarded application headers on the TCP wire (excluding transport-generated
        // host / content-length / accept-encoding) and verify 100% exact wire order match.
        let forwarded_wire_names: Vec<&str> = wire_names
            .iter()
            .copied()
            .filter(|name| !matches!(*name, "host" | "content-length" | "accept-encoding"))
            .collect();
        assert_eq!(
            forwarded_wire_names, expected_codex_order,
            "raw TCP wire headers did not match X-Bridge-Header-Order; full wire headers: {wire_headers:?}"
        );
    }
}
