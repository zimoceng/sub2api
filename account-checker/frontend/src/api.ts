import type {
  AccountHealthState,
  AccountProUpgradeInfo,
  AccountSettingsUpdate,
  AuthMeResponse,
  AutoScheduleConfig,
  BatchAccountAction,
  ConnectTestResponse,
  DashboardAccount,
  DashboardGroup,
  DashboardResponse,
  DashboardSummary,
  ErrorStatsBucket,
  ErrorStatsByAccount,
  ErrorStatsRecentEntry,
  HealthResponse,
  HistoryQuestionRecord,
  IsolationProxySettings,
  KeepaliveReasoningEffort,
  KeepaliveTurnResponse,
  LoginResponse,
  ManualTestQuestionResult,
  ManualTestResponse,
  MinorRetestStatus,
  NamingConfig,
  NormalizedAccountHistory,
  NormalizedErrorStats,
  PassiveDegradedAction,
  PassiveDegradedSettings,
  PluginLogEntry,
  PluginSettings,
  ProxiesResponse,
  ProxyItem,
  ProTargetTier,
  ProTier,
  ProTierOverride,
  ProTierSource,
  ProUpgradeDayCalcMode,
  ProUpgradeSettings,
  ProUpgradeStatus,
  QuarantineKeepaliveSettings,
  QuestionRunStatus,
  QuotaGuardReleaseResponse,
  QuotaGuardSettings,
  QuotaGuardType,
  SparklineItem,
  StateTransitionRecord,
  UnschedulableProbeMode,
  Upstream503Settings
} from '@/types'

const TOKEN_STORAGE_KEY = 'sub2api_checker_token'
const AUTH_TYPE_STORAGE_KEY = 'sub2api_checker_auth_type'
const THEME_STORAGE_KEY = 'sub2api_checker_theme'

export interface AppBootstrapContext {
  token: string | null
  authType: 'jwt' | 'api_key'
  theme: 'light' | 'dark'
  isEmbedded: boolean
}

export class ApiError extends Error {
  status: number
  detail?: unknown

  constructor(message: string, status: number, detail?: unknown) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.detail = detail
  }
}

let unauthorizedHandler: (() => void) | null = null

export function setUnauthorizedHandler(handler: (() => void) | null) {
  unauthorizedHandler = handler
}

/**
 * Compute base directory URL robustly regardless of whether the current pathname
 * ends with a trailing slash (e.g. /ext/account-checker vs /ext/account-checker/ vs /ext/account-checker/index.html).
 */
export function getAppBaseUrl(): string {
  const url = new URL(window.location.href)
  url.search = ''
  url.hash = ''
  if (/\/[^/]+\.[a-zA-Z0-9]+$/.test(url.pathname)) {
    url.pathname = url.pathname.replace(/\/[^/]+$/, '/')
  } else if (!url.pathname.endsWith('/')) {
    url.pathname += '/'
  }
  return url.toString()
}

export function apiUrl(path: string, query?: Record<string, string | number | boolean | null | undefined>): string {
  const clean = path.startsWith('/') ? path.slice(1) : path
  const rel = clean.startsWith('api/') ? `./${clean}` : `./api/${clean}`
  const url = new URL(rel, getAppBaseUrl())
  if (query) {
    for (const [k, v] of Object.entries(query)) {
      if (v !== undefined && v !== null && v !== '') {
        url.searchParams.set(k, String(v))
      }
    }
  }
  return url.toString()
}

export function getStoredToken(): string | null {
  try {
    return sessionStorage.getItem(TOKEN_STORAGE_KEY)
  } catch {
    return null
  }
}

export function getStoredAuthType(): 'jwt' | 'api_key' {
  try {
    const t = sessionStorage.getItem(AUTH_TYPE_STORAGE_KEY)
    return t === 'api_key' ? 'api_key' : 'jwt'
  } catch {
    return 'jwt'
  }
}

export function setStoredAuth(token: string, authType: 'jwt' | 'api_key' = 'jwt') {
  try {
    sessionStorage.setItem(TOKEN_STORAGE_KEY, token)
    sessionStorage.setItem(AUTH_TYPE_STORAGE_KEY, authType)
  } catch {
    // ignore storage quota errors
  }
}

export function clearStoredAuth() {
  try {
    sessionStorage.removeItem(TOKEN_STORAGE_KEY)
    sessionStorage.removeItem(AUTH_TYPE_STORAGE_KEY)
  } catch {
    // ignore
  }
}

export function applyTheme(theme: 'light' | 'dark', persist = true) {
  document.documentElement.classList.toggle('dark', theme === 'dark')
  if (persist) {
    try {
      localStorage.setItem(THEME_STORAGE_KEY, theme)
    } catch {
      // ignore
    }
  }
}

export function bootstrapFromUrl(): AppBootstrapContext {
  const url = new URL(window.location.href)
  const params = url.searchParams

  const urlToken = params.get('token')
  const urlTheme = params.get('theme')
  const urlUiMode = params.get('ui_mode')

  if (urlToken && urlToken.trim()) {
    setStoredAuth(urlToken.trim(), 'jwt')
    params.delete('token')
    const cleanSearch = params.toString()
    const cleanUrl = `${url.pathname}${cleanSearch ? `?${cleanSearch}` : ''}${url.hash}`
    try {
      window.history.replaceState(window.history.state, '', cleanUrl)
    } catch {
      // ignore sandboxed history errors
    }
  }

  let theme: 'light' | 'dark' = 'light'
  if (urlTheme === 'dark' || urlTheme === 'light') {
    theme = urlTheme
    applyTheme(theme, false)
  } else {
    try {
      const saved = localStorage.getItem(THEME_STORAGE_KEY)
      if (saved === 'dark' || saved === 'light') {
        theme = saved
      } else if (window.matchMedia?.('(prefers-color-scheme: dark)').matches) {
        theme = 'dark'
      }
    } catch {
      theme = 'light'
    }
    applyTheme(theme, false)
  }

  let isEmbedded = urlUiMode === 'embedded'
  if (!isEmbedded) {
    try {
      isEmbedded = window.self !== window.top
    } catch {
      isEmbedded = true
    }
  }

  return {
    token: getStoredToken(),
    authType: getStoredAuthType(),
    theme,
    isEmbedded
  }
}

async function request<T>(
  path: string,
  options: {
    method?: string
    body?: unknown
    query?: Record<string, string | number | boolean | null | undefined>
    auth?: boolean
    signal?: AbortSignal
  } = {}
): Promise<T> {
  const { method = 'GET', body, query, auth = true, signal } = options
  const headers: Record<string, string> = {
    Accept: 'application/json'
  }

  if (body !== undefined) {
    headers['Content-Type'] = 'application/json'
  }

  if (auth) {
    const token = getStoredToken()
    const authType = getStoredAuthType()
    if (token) {
      if (authType === 'api_key') {
        headers['X-API-Key'] = token
      } else {
        headers['Authorization'] = `Bearer ${token}`
      }
    }
  }

  const res = await fetch(apiUrl(path, query), {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal
  })

  const contentType = res.headers.get('content-type') || ''
  let payload: unknown = null
  if (contentType.includes('application/json')) {
    payload = await res.json().catch(() => null)
  } else {
    const text = await res.text().catch(() => '')
    payload = text || null
  }

  if (!res.ok) {
    if (res.status === 401 && auth) {
      clearStoredAuth()
      unauthorizedHandler?.()
    }
    let message = `请求失败 (HTTP ${res.status})`
    if (payload && typeof payload === 'object') {
      const p = payload as Record<string, unknown>
      if (typeof p.detail === 'string') message = p.detail
      else if (typeof p.message === 'string') message = p.message
      else if (typeof p.error === 'string') message = p.error
    } else if (typeof payload === 'string' && payload.trim()) {
      message = payload.trim().slice(0, 240)
    }
    throw new ApiError(message, res.status, payload)
  }

  return payload as T
}

function asNumber(val: unknown, fallback = 0): number {
  const n = Number(val)
  return Number.isFinite(n) ? n : fallback
}

function asStatus(val: unknown): QuestionRunStatus {
  const s = String(val || 'error')
  if (
    s === 'normal' ||
    s === 'degraded' ||
    s === 'observe_degraded' ||
    s === 'upstream_503' ||
    s === 'rate_limited' ||
    s === 'error' ||
    s === 'skipped'
  ) {
    return s
  }
  return 'error'
}

function asHealthState(val: unknown): AccountHealthState {
  const s = String(val || 'unknown')
  if (
    s === 'unknown' ||
    s === 'normal' ||
    s === 'degraded' ||
    s === 'upstream_503' ||
    s === 'minor_degraded' ||
    s === 'quarantined' ||
    s === 'recovering' ||
    s === 'manual_hold' ||
    s === 'error'
  ) {
    return s
  }
  return 'unknown'
}

function asMinorRetestStatus(val: unknown): MinorRetestStatus {
  if (val === 'waiting' || val === 'passed_stay') return val
  return null
}

function asQuotaGuardType(val: unknown): QuotaGuardType {
  if (val === '5h' || val === '7d') return val
  return null
}

function asNullableNumber(val: unknown): number | null {
  if (val == null || val === '' || typeof val === 'boolean') return null
  const n = Number(val)
  return Number.isFinite(n) ? n : null
}

function asPositiveIntArray(val: unknown): number[] {
  if (!Array.isArray(val)) return []
  const out: number[] = []
  for (const item of val) {
    if (typeof item === 'boolean') continue
    const n = Number(item)
    if (Number.isInteger(n) && n > 0 && !out.includes(n)) {
      out.push(n)
    }
  }
  return out
}

function normalizeQuotaThresholdPercent(val: unknown, fallback: number): number {
  if (val == null || val === '' || typeof val === 'boolean') return fallback
  const n = Math.round(Number(val))
  if (!Number.isFinite(n)) return fallback
  if (n <= 0) return 0
  return Math.min(99, Math.max(50, n))
}

function asProUpgradeStatus(val: unknown): ProUpgradeStatus {
  const s = String(val || 'not_applicable')
  if (
    s === 'already_pro' ||
    s === 'eligible' ||
    s === 'tracking' ||
    s === 'blocked' ||
    s === 'not_applicable'
  ) {
    return s
  }
  return 'not_applicable'
}

function asProUpgradeDayCalcMode(val: unknown): ProUpgradeDayCalcMode {
  return val === 'exact_hours' ? 'exact_hours' : 'calendar_days'
}

function asProTier(val: unknown, status?: ProUpgradeStatus): ProTier {
  const s = typeof val === 'string' ? val.trim().toLowerCase() : ''
  if (s === 'plus' || s === 'pro100' || s === 'pro200' || s === 'pro500' || s === 'other') {
    return s
  }
  if (status === 'already_pro') return 'pro500'
  if (status === 'eligible' || status === 'tracking' || status === 'blocked') return 'plus'
  return 'other'
}

function asProTargetTier(val: unknown, status?: ProUpgradeStatus, currentTier?: ProTier): ProTargetTier {
  if (val === null) return null
  const s = typeof val === 'string' ? val.trim().toLowerCase() : ''
  if (s === 'pro200' || s === 'pro500') {
    return s
  }
  if (status === 'eligible' || status === 'tracking' || status === 'blocked') {
    return currentTier === 'pro200' ? 'pro500' : 'pro200'
  }
  return null
}

function asProTierSource(val: unknown): ProTierSource {
  return val === 'override' ? 'override' : 'auto'
}

function asProTierOverride(val: unknown): ProTierOverride {
  if (val == null) return null
  const s = String(val).trim().toLowerCase()
  if (s === 'plus' || s === 'pro100' || s === 'pro200' || s === 'pro500') {
    return s
  }
  return null
}

function asUnschedulableProbeMode(val: unknown): UnschedulableProbeMode {
  if (val === 'slow' || val === 'skip' || val === 'normal') return val
  return 'slow'
}

function asNullableString(val: unknown): string | null {
  if (val == null) return null
  const s = String(val).trim()
  return s === '' ? null : s
}

function asNumberArray(val: unknown): number[] {
  if (!Array.isArray(val)) return []
  return val.map((item) => Number(item)).filter((n) => Number.isFinite(n))
}

function asPlatformGroupMap(val: unknown): Record<string, number> {
  if (!val || typeof val !== 'object') return {}
  const out: Record<string, number> = {}
  for (const [k, v] of Object.entries(val as Record<string, unknown>)) {
    const n = Number(v)
    if (Number.isFinite(n)) out[k] = n
  }
  return out
}

export const DEFAULT_UPSTREAM_503_SETTINGS: Upstream503Settings = {
  enabled: true,
  consecutive_threshold: 3,
  retry_interval_min: 10,
  retest_wait_min: 60,
  retest_question_id: 'q_candy',
  minor_group_mode: 'replace',
  disable_scheduling_while_waiting: true,
  on_retest_pass: 'stay_in_minor',
  stay_schedulable: false,
  stay_recheck_min: 60
}

export const DEFAULT_PRO_UPGRADE_SETTINGS: ProUpgradeSettings = {
  enabled: true,
  required_days: 8,
  pro500_required_days: 8,
  timezone: 'Asia/Hong_Kong',
  day_calc_mode: 'calendar_days',
  reset_on_degraded: true,
  reset_on_502: true,
  reset_on_503: false,
  include_sub2api_ops_502: true
}

export const DEFAULT_ISOLATION_PROXY_SETTINGS: IsolationProxySettings = {
  enabled: false,
  apply_on_minor_degraded: false,
  apply_on_quarantine: true,
  isolation_proxy_ids: [],
  restore_original_on_release: true,
  recovery_proxy_ids: [],
  recovery_max_accounts_per_proxy: 3
}

export const DEFAULT_AUTO_SCHEDULE_CONFIG: AutoScheduleConfig = {
  enabled: true,
  max_concurrency: 2,
  min_interval_min: 20,
  max_interval_min: 30,
  cooldown_days: 5.0,
  error_retry_min: 30,
  consecutive_degraded_to_quarantine: 1,
  recovery_pass_count: 1,
  auto_stop_schedulable: true,
  auto_move_degraded_group: true,
  on_retest_fail: 'extend_cooldown',
  unschedulable_probe_mode: 'slow',
  unschedulable_interval_min: 480,
  webhook_url: '',
  telegram_bot_token: '',
  telegram_chat_id: '',
  notify_on_degrade: true,
  notify_on_recover: true,
  notify_on_retest_fail: true
}

function normalizeHighUsageSkipPercent(val: unknown, fallback: number): number {
  if (val == null || val === '' || typeof val === 'boolean') return fallback
  const n = Math.round(Number(val))
  if (!Number.isFinite(n)) return fallback
  if (n <= 0) return 0
  return Math.min(100, Math.max(50, n))
}

function asPassiveDegradedAction(val: unknown): PassiveDegradedAction {
  if (val === 'observe' || val === 'trigger_probe' || val === 'quarantine') return val
  return 'trigger_probe'
}

function asKeepaliveReasoningEffort(val: unknown): KeepaliveReasoningEffort {
  if (val === '' || val === 'minimal' || val === 'low' || val === 'medium' || val === 'high') {
    return val
  }
  return 'low'
}

export const DEFAULT_QUOTA_GUARD_SETTINGS: QuotaGuardSettings = {
  enabled: true,
  poll_interval_sec: 30,
  max_5h_percent: 85,
  max_7d_percent: 92,
  resume_buffer_sec: 60,
  resume_below_5h_percent: 20,
  resume_below_7d_percent: 85,
  skip_probes_while_cooling: true,
  only_oauth_openai: true,
  exclude_account_ids: [],
  high_usage_probe_skip_enabled: true,
  high_usage_skip_5h_percent: 95,
  high_usage_skip_7d_percent: 95,
  high_usage_skip_keepalive: true,
  high_usage_defer_retest: false
}

export const DEFAULT_PASSIVE_DEGRADED_SETTINGS: PassiveDegradedSettings = {
  enabled: true,
  detect_on_probes: true,
  detect_on_keepalive: true,
  action: 'trigger_probe',
  consecutive_threshold: 2,
  probe_cooldown_min: 15,
  ingest_token: '',
  has_ingest_token: false,
  ingest_token_masked: '',
  clear_ingest_token: false
}

export const DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS: QuarantineKeepaliveSettings = {
  enabled: false,
  only_oauth_openai: true,
  apply_to_minor_degraded: false,
  window_start: '14:00',
  window_end: '18:00',
  timezone: 'Asia/Shanghai',
  interval_min: 120,
  max_daily_turns: 2,
  max_history_messages: 16,
  prompts: ['hello', 'hi', 'hey, how is it going?', '你好'],
  model_override: '',
  reasoning_effort: 'low',
  timeout_seconds: 60
}

function normalizeNaming(raw?: Partial<NamingConfig> | null): NamingConfig {
  const src = raw || {}
  return {
    degraded_group_name: src.degraded_group_name ?? '降智隔离',
    degraded_group_mode: src.degraded_group_mode === 'append' ? 'append' : 'replace',
    degraded_group_id_by_platform: asPlatformGroupMap(src.degraded_group_id_by_platform),
    minor_degraded_group_name: src.minor_degraded_group_name ?? '微降智',
    minor_degraded_group_id_by_platform: asPlatformGroupMap(src.minor_degraded_group_id_by_platform),
    annotate_notes: src.annotate_notes ?? true,
    note_tag: src.note_tag ?? '[降智隔离]',
    minor_note_tag: src.minor_note_tag ?? '[微降智-503观察]',
    restore_notes_on_recovery: src.restore_notes_on_recovery ?? true
  }
}

function normalizeUpstream503(raw?: Partial<Upstream503Settings> | null): Upstream503Settings {
  const src = raw || {}
  return {
    enabled: src.enabled ?? DEFAULT_UPSTREAM_503_SETTINGS.enabled,
    consecutive_threshold: Math.min(
      20,
      Math.max(1, asNumber(src.consecutive_threshold, DEFAULT_UPSTREAM_503_SETTINGS.consecutive_threshold))
    ),
    retry_interval_min: Math.min(
      1440,
      Math.max(1, asNumber(src.retry_interval_min, DEFAULT_UPSTREAM_503_SETTINGS.retry_interval_min))
    ),
    retest_wait_min: Math.min(
      10080,
      Math.max(5, asNumber(src.retest_wait_min, DEFAULT_UPSTREAM_503_SETTINGS.retest_wait_min))
    ),
    retest_question_id:
      typeof src.retest_question_id === 'string' && src.retest_question_id.trim()
        ? src.retest_question_id.trim()
        : DEFAULT_UPSTREAM_503_SETTINGS.retest_question_id,
    minor_group_mode: src.minor_group_mode === 'keep_and_add' ? 'keep_and_add' : 'replace',
    disable_scheduling_while_waiting:
      src.disable_scheduling_while_waiting ?? DEFAULT_UPSTREAM_503_SETTINGS.disable_scheduling_while_waiting,
    on_retest_pass: src.on_retest_pass === 'restore_original' ? 'restore_original' : 'stay_in_minor',
    stay_schedulable: src.stay_schedulable ?? DEFAULT_UPSTREAM_503_SETTINGS.stay_schedulable,
    stay_recheck_min: Math.min(
      1440,
      Math.max(10, asNumber(src.stay_recheck_min, DEFAULT_UPSTREAM_503_SETTINGS.stay_recheck_min))
    )
  }
}

function normalizeProUpgradeSettings(raw?: Partial<ProUpgradeSettings> | null): ProUpgradeSettings {
  const src = raw || {}
  return {
    enabled: src.enabled ?? DEFAULT_PRO_UPGRADE_SETTINGS.enabled,
    required_days: Math.min(
      90,
      Math.max(1, Math.round(asNumber(src.required_days, DEFAULT_PRO_UPGRADE_SETTINGS.required_days)))
    ),
    pro500_required_days: Math.min(
      90,
      Math.max(
        1,
        Math.round(asNumber(src.pro500_required_days, DEFAULT_PRO_UPGRADE_SETTINGS.pro500_required_days))
      )
    ),
    timezone:
      typeof src.timezone === 'string' && src.timezone.trim()
        ? src.timezone.trim()
        : DEFAULT_PRO_UPGRADE_SETTINGS.timezone,
    day_calc_mode: asProUpgradeDayCalcMode(src.day_calc_mode),
    reset_on_degraded: src.reset_on_degraded ?? DEFAULT_PRO_UPGRADE_SETTINGS.reset_on_degraded,
    reset_on_502: src.reset_on_502 ?? DEFAULT_PRO_UPGRADE_SETTINGS.reset_on_502,
    reset_on_503: src.reset_on_503 ?? DEFAULT_PRO_UPGRADE_SETTINGS.reset_on_503,
    include_sub2api_ops_502:
      src.include_sub2api_ops_502 ?? DEFAULT_PRO_UPGRADE_SETTINGS.include_sub2api_ops_502
  }
}

function normalizeIsolationProxySettings(
  raw?: Partial<IsolationProxySettings> | null
): IsolationProxySettings {
  const src = raw || {}
  const isolationIds = asPositiveIntArray(src.isolation_proxy_ids)
  const isoSet = new Set(isolationIds)
  const recoveryIds = asPositiveIntArray(src.recovery_proxy_ids).filter((id) => !isoSet.has(id))
  return {
    enabled: src.enabled ?? DEFAULT_ISOLATION_PROXY_SETTINGS.enabled,
    apply_on_minor_degraded:
      src.apply_on_minor_degraded ?? DEFAULT_ISOLATION_PROXY_SETTINGS.apply_on_minor_degraded,
    apply_on_quarantine:
      src.apply_on_quarantine ?? DEFAULT_ISOLATION_PROXY_SETTINGS.apply_on_quarantine,
    isolation_proxy_ids: isolationIds,
    restore_original_on_release:
      src.restore_original_on_release ?? DEFAULT_ISOLATION_PROXY_SETTINGS.restore_original_on_release,
    recovery_proxy_ids: recoveryIds,
    recovery_max_accounts_per_proxy: Math.min(
      20,
      Math.max(
        1,
        Math.round(
          asNumber(
            src.recovery_max_accounts_per_proxy,
            DEFAULT_ISOLATION_PROXY_SETTINGS.recovery_max_accounts_per_proxy
          )
        )
      )
    )
  }
}

function normalizeQuotaGuardSettings(raw?: Partial<QuotaGuardSettings> | null): QuotaGuardSettings {
  const src = raw || {}
  return {
    enabled: src.enabled ?? DEFAULT_QUOTA_GUARD_SETTINGS.enabled,
    poll_interval_sec: Math.min(
      300,
      Math.max(10, Math.round(asNumber(src.poll_interval_sec, DEFAULT_QUOTA_GUARD_SETTINGS.poll_interval_sec)))
    ),
    max_5h_percent: normalizeQuotaThresholdPercent(
      src.max_5h_percent,
      DEFAULT_QUOTA_GUARD_SETTINGS.max_5h_percent
    ),
    max_7d_percent: normalizeQuotaThresholdPercent(
      src.max_7d_percent,
      DEFAULT_QUOTA_GUARD_SETTINGS.max_7d_percent
    ),
    resume_buffer_sec: Math.min(
      1800,
      Math.max(0, Math.round(asNumber(src.resume_buffer_sec, DEFAULT_QUOTA_GUARD_SETTINGS.resume_buffer_sec)))
    ),
    resume_below_5h_percent: Math.min(
      95,
      Math.max(
        0,
        Math.round(asNumber(src.resume_below_5h_percent, DEFAULT_QUOTA_GUARD_SETTINGS.resume_below_5h_percent))
      )
    ),
    resume_below_7d_percent: Math.min(
      95,
      Math.max(
        0,
        Math.round(asNumber(src.resume_below_7d_percent, DEFAULT_QUOTA_GUARD_SETTINGS.resume_below_7d_percent))
      )
    ),
    skip_probes_while_cooling:
      src.skip_probes_while_cooling ?? DEFAULT_QUOTA_GUARD_SETTINGS.skip_probes_while_cooling,
    only_oauth_openai: src.only_oauth_openai ?? DEFAULT_QUOTA_GUARD_SETTINGS.only_oauth_openai,
    exclude_account_ids: asPositiveIntArray(src.exclude_account_ids),
    high_usage_probe_skip_enabled:
      src.high_usage_probe_skip_enabled ?? DEFAULT_QUOTA_GUARD_SETTINGS.high_usage_probe_skip_enabled,
    high_usage_skip_5h_percent: normalizeHighUsageSkipPercent(
      src.high_usage_skip_5h_percent,
      DEFAULT_QUOTA_GUARD_SETTINGS.high_usage_skip_5h_percent
    ),
    high_usage_skip_7d_percent: normalizeHighUsageSkipPercent(
      src.high_usage_skip_7d_percent,
      DEFAULT_QUOTA_GUARD_SETTINGS.high_usage_skip_7d_percent
    ),
    high_usage_skip_keepalive:
      src.high_usage_skip_keepalive ?? DEFAULT_QUOTA_GUARD_SETTINGS.high_usage_skip_keepalive,
    high_usage_defer_retest:
      src.high_usage_defer_retest ?? DEFAULT_QUOTA_GUARD_SETTINGS.high_usage_defer_retest
  }
}

function normalizePassiveDegradedSettings(
  raw?: Partial<PassiveDegradedSettings> | null
): PassiveDegradedSettings {
  const src = raw || {}
  const rawToken = typeof src.ingest_token === 'string' ? src.ingest_token.trim() : ''
  const maskedToken =
    typeof src.ingest_token_masked === 'string' ? src.ingest_token_masked.trim() : ''
  const clearRequested = Boolean(src.clear_ingest_token)
  // Never keep a masked placeholder ("****") inside editable plaintext ingest_token.
  const safePlainToken = rawToken.includes('****') ? '' : rawToken
  const hasToken =
    typeof src.has_ingest_token === 'boolean'
      ? src.has_ingest_token
      : Boolean(maskedToken || rawToken)
  return {
    enabled: src.enabled ?? DEFAULT_PASSIVE_DEGRADED_SETTINGS.enabled,
    detect_on_probes: src.detect_on_probes ?? DEFAULT_PASSIVE_DEGRADED_SETTINGS.detect_on_probes,
    detect_on_keepalive:
      src.detect_on_keepalive ?? DEFAULT_PASSIVE_DEGRADED_SETTINGS.detect_on_keepalive,
    action: asPassiveDegradedAction(src.action),
    consecutive_threshold: Math.min(
      10,
      Math.max(
        1,
        Math.round(asNumber(src.consecutive_threshold, DEFAULT_PASSIVE_DEGRADED_SETTINGS.consecutive_threshold))
      )
    ),
    probe_cooldown_min: Math.min(
      1440,
      Math.max(
        1,
        Math.round(asNumber(src.probe_cooldown_min, DEFAULT_PASSIVE_DEGRADED_SETTINGS.probe_cooldown_min))
      )
    ),
    ingest_token: safePlainToken,
    has_ingest_token: hasToken,
    ingest_token_masked: maskedToken || (rawToken.includes('****') ? rawToken : ''),
    clear_ingest_token: clearRequested
  }
}

function serializePassiveDegradedSettingsForSave(
  raw: Partial<PassiveDegradedSettings>
): Record<string, unknown> {
  const normalized = normalizePassiveDegradedSettings(raw)
  const out: Record<string, unknown> = {
    enabled: normalized.enabled,
    detect_on_probes: normalized.detect_on_probes,
    detect_on_keepalive: normalized.detect_on_keepalive,
    action: normalized.action,
    consecutive_threshold: normalized.consecutive_threshold,
    probe_cooldown_min: normalized.probe_cooldown_min
  }
  if (normalized.clear_ingest_token) {
    out.clear_ingest_token = true
  } else if (normalized.ingest_token && !normalized.ingest_token.includes('****')) {
    out.ingest_token = normalized.ingest_token
  }
  return out
}

function normalizeHhmm(val: unknown, fallback: string): string {
  if (typeof val !== 'string') return fallback
  const m = val.trim().match(/^(\d{1,2}):(\d{2})$/)
  if (!m) return fallback
  const h = Number(m[1])
  const min = Number(m[2])
  if (!Number.isInteger(h) || !Number.isInteger(min) || h < 0 || h > 23 || min < 0 || min > 59) {
    return fallback
  }
  return `${String(h).padStart(2, '0')}:${String(min).padStart(2, '0')}`
}

function normalizeQuarantineKeepaliveSettings(
  raw?: Partial<QuarantineKeepaliveSettings> | null
): QuarantineKeepaliveSettings {
  const src = raw || {}
  const prompts = Array.isArray(src.prompts)
    ? src.prompts
        .filter((p): p is string => typeof p === 'string')
        .map((p) => p.trim().slice(0, 200))
        .filter(Boolean)
        .slice(0, 20)
    : []
  return {
    enabled: src.enabled ?? DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.enabled,
    only_oauth_openai:
      src.only_oauth_openai ?? DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.only_oauth_openai,
    apply_to_minor_degraded:
      src.apply_to_minor_degraded ?? DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.apply_to_minor_degraded,
    window_start: normalizeHhmm(src.window_start, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.window_start),
    window_end: normalizeHhmm(src.window_end, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.window_end),
    timezone:
      typeof src.timezone === 'string' && src.timezone.trim()
        ? src.timezone.trim()
        : DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.timezone,
    interval_min: Math.min(
      1440,
      Math.max(
        15,
        Math.round(asNumber(src.interval_min, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.interval_min))
      )
    ),
    max_daily_turns: Math.min(
      12,
      Math.max(
        1,
        Math.round(asNumber(src.max_daily_turns, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.max_daily_turns))
      )
    ),
    max_history_messages: Math.min(
      48,
      Math.max(
        0,
        Math.round(
          asNumber(src.max_history_messages, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.max_history_messages)
        )
      )
    ),
    prompts: prompts.length > 0 ? prompts : [...DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.prompts],
    model_override: typeof src.model_override === 'string' ? src.model_override.trim() : '',
    reasoning_effort: asKeepaliveReasoningEffort(src.reasoning_effort),
    timeout_seconds: Math.min(
      180,
      Math.max(
        10,
        Math.round(asNumber(src.timeout_seconds, DEFAULT_QUARANTINE_KEEPALIVE_SETTINGS.timeout_seconds))
      )
    )
  }
}

function normalizeAutoScheduleConfig(raw?: Partial<AutoScheduleConfig> | null): AutoScheduleConfig {
  const src = raw || {}
  return {
    ...DEFAULT_AUTO_SCHEDULE_CONFIG,
    ...src,
    enabled: src.enabled ?? DEFAULT_AUTO_SCHEDULE_CONFIG.enabled,
    max_concurrency: Math.min(
      20,
      Math.max(1, Math.round(asNumber(src.max_concurrency, DEFAULT_AUTO_SCHEDULE_CONFIG.max_concurrency)))
    ),
    min_interval_min: Math.min(
      1440,
      Math.max(1, Math.round(asNumber(src.min_interval_min, DEFAULT_AUTO_SCHEDULE_CONFIG.min_interval_min)))
    ),
    max_interval_min: Math.min(
      1440,
      Math.max(1, Math.round(asNumber(src.max_interval_min, DEFAULT_AUTO_SCHEDULE_CONFIG.max_interval_min)))
    ),
    cooldown_days: Math.max(0.1, asNumber(src.cooldown_days, DEFAULT_AUTO_SCHEDULE_CONFIG.cooldown_days)),
    error_retry_min: Math.min(
      1440,
      Math.max(1, Math.round(asNumber(src.error_retry_min, DEFAULT_AUTO_SCHEDULE_CONFIG.error_retry_min)))
    ),
    consecutive_degraded_to_quarantine: Math.max(
      1,
      Math.round(
        asNumber(
          src.consecutive_degraded_to_quarantine,
          DEFAULT_AUTO_SCHEDULE_CONFIG.consecutive_degraded_to_quarantine
        )
      )
    ),
    recovery_pass_count: Math.max(
      1,
      Math.round(asNumber(src.recovery_pass_count, DEFAULT_AUTO_SCHEDULE_CONFIG.recovery_pass_count))
    ),
    auto_stop_schedulable: src.auto_stop_schedulable ?? DEFAULT_AUTO_SCHEDULE_CONFIG.auto_stop_schedulable,
    auto_move_degraded_group:
      src.auto_move_degraded_group ?? DEFAULT_AUTO_SCHEDULE_CONFIG.auto_move_degraded_group,
    on_retest_fail: src.on_retest_fail === 'manual_hold' ? 'manual_hold' : 'extend_cooldown',
    unschedulable_probe_mode: asUnschedulableProbeMode(src.unschedulable_probe_mode),
    unschedulable_interval_min: Math.min(
      2880,
      Math.max(
        60,
        Math.round(
          asNumber(src.unschedulable_interval_min, DEFAULT_AUTO_SCHEDULE_CONFIG.unschedulable_interval_min)
        )
      )
    ),
    webhook_url: typeof src.webhook_url === 'string' ? src.webhook_url : '',
    telegram_bot_token: typeof src.telegram_bot_token === 'string' ? src.telegram_bot_token : '',
    telegram_chat_id: typeof src.telegram_chat_id === 'string' ? src.telegram_chat_id : '',
    notify_on_degrade: src.notify_on_degrade ?? DEFAULT_AUTO_SCHEDULE_CONFIG.notify_on_degrade,
    notify_on_recover: src.notify_on_recover ?? DEFAULT_AUTO_SCHEDULE_CONFIG.notify_on_recover,
    notify_on_retest_fail: src.notify_on_retest_fail ?? DEFAULT_AUTO_SCHEDULE_CONFIG.notify_on_retest_fail
  }
}

function normalizeAccountProUpgrade(
  raw?: Partial<AccountProUpgradeInfo> | null
): AccountProUpgradeInfo | undefined {
  if (!raw || typeof raw !== 'object') return undefined
  const status = asProUpgradeStatus(raw.status)
  const currentTier = asProTier(raw.current_tier, status)
  const targetTier = asProTargetTier(raw.target_tier, status, currentTier)
  const requiredDays = Math.min(90, Math.max(1, Math.round(asNumber(raw.required_days, 8))))
  const cleanDays = Math.max(0, Math.round(asNumber(raw.clean_days, 0)))
  return {
    enabled: raw.enabled ?? true,
    status,
    current_tier: currentTier,
    target_tier: targetTier,
    tier_source: asProTierSource(raw.tier_source),
    clean_days: cleanDays,
    clean_hours: Math.max(0, asNumber(raw.clean_hours, 0)),
    required_days: requiredDays,
    remaining_days: Math.max(0, Math.round(asNumber(raw.remaining_days, Math.max(0, requiredDays - cleanDays)))),
    day_calc_mode: asProUpgradeDayCalcMode(raw.day_calc_mode),
    timezone:
      typeof raw.timezone === 'string' && raw.timezone.trim() ? raw.timezone.trim() : 'Asia/Hong_Kong',
    is_custom_baseline: Boolean(raw.is_custom_baseline),
    baseline_at_hkt: asNullableString(raw.baseline_at_hkt),
    clean_since_hkt: asNullableString(raw.clean_since_hkt),
    eligible_date_hkt: asNullableString(raw.eligible_date_hkt),
    eligible_at_hkt: asNullableString(raw.eligible_at_hkt),
    last_reset_reason: asNullableString(raw.last_reset_reason),
    last_reset_at_hkt: asNullableString(raw.last_reset_at_hkt),
    has_503_warning: Boolean(raw.has_503_warning),
    count_503: Math.max(0, Math.round(asNumber(raw.count_503, 0)))
  }
}

function normalizeDashboard(raw: DashboardResponse): DashboardResponse {
  const rawAccounts = Array.isArray(raw.accounts) ? raw.accounts : []
  const accounts: DashboardAccount[] = rawAccounts.map((acc) => {
    const c = (acc.checker || {}) as DashboardAccount['checker']
    const rawSparklines = c.sparklines || {}
    const sparklines: Record<string, SparklineItem[]> = {}
    for (const [qid, list] of Object.entries(rawSparklines)) {
      sparklines[qid] = Array.isArray(list)
        ? list.map((item) => ({
            ...item,
            status: asStatus(item.status)
          }))
        : []
    }
    return {
      ...acc,
      proxy_id: asNullableNumber(acc.proxy_id),
      groups: Array.isArray(acc.groups) ? acc.groups : [],
      original_group_ids: asNumberArray(acc.original_group_ids),
      pro_upgrade: normalizeAccountProUpgrade(acc.pro_upgrade),
      checker: {
        ...c,
        health_state: asHealthState(c.health_state),
        pro_baseline_at: asNullableString(c.pro_baseline_at),
        pro_tier_override: asProTierOverride(c.pro_tier_override),
        pro_tier_changed_at: asNullableString(c.pro_tier_changed_at),
        pro_tier_changed_tier: asProTierOverride(c.pro_tier_changed_tier),
        original_proxy_id: asNullableNumber(c.original_proxy_id),
        isolation_proxy_applied: Boolean(c.isolation_proxy_applied),
        quota_guard_paused: Boolean(c.quota_guard_paused),
        quota_guard_type: asQuotaGuardType(c.quota_guard_type),
        quota_guard_reason: asNullableString(c.quota_guard_reason),
        quota_guard_paused_at: asNullableString(c.quota_guard_paused_at),
        quota_guard_resume_at: asNullableString(c.quota_guard_resume_at),
        quota_guard_triggered_percent: asNullableNumber(c.quota_guard_triggered_percent),
        passive_degraded_streak: Math.max(0, Math.round(asNumber(c.passive_degraded_streak, 0))),
        last_passive_signal_status: asNullableString(c.last_passive_signal_status),
        last_passive_signal_reason: asNullableString(c.last_passive_signal_reason),
        last_passive_signal_detail: asNullableString(c.last_passive_signal_detail),
        last_passive_signal_at: asNullableString(c.last_passive_signal_at),
        last_passive_signal_model: asNullableString(c.last_passive_signal_model),
        last_passive_signal_source: asNullableString(c.last_passive_signal_source),
        keepalive_session_id: asNullableString(c.keepalive_session_id),
        last_keepalive_at: asNullableString(c.last_keepalive_at),
        next_keepalive_at: asNullableString(c.next_keepalive_at),
        keepalive_last_status: asNullableString(c.keepalive_last_status),
        keepalive_last_error: asNullableString(c.keepalive_last_error),
        keepalive_daily_date: asNullableString(c.keepalive_daily_date),
        keepalive_daily_count: Math.max(0, Math.round(asNumber(c.keepalive_daily_count, 0))),
        keepalive_total_count: Math.max(0, Math.round(asNumber(c.keepalive_total_count, 0))),
        keepalive_history_count: Math.max(0, Math.round(asNumber(c.keepalive_history_count, 0))),
        consecutive_degraded: asNumber(c.consecutive_degraded, 0),
        consecutive_503: asNumber(c.consecutive_503, 0),
        minor_group_id: c.minor_group_id != null ? asNumber(c.minor_group_id) : null,
        minor_entered_at: c.minor_entered_at ?? null,
        minor_retest_at: c.minor_retest_at ?? null,
        minor_retest_status: asMinorRetestStatus(c.minor_retest_status),
        minor_reason: c.minor_reason ?? '',
        last_overall_status: c.last_overall_status ?? null,
        recovery_pass_count: asNumber(c.recovery_pass_count, 0),
        recovery_required: asNumber(c.recovery_required, 1),
        retest_fail_count: asNumber(c.retest_fail_count, 0),
        summary_passed: asNumber(c.summary_passed, 0),
        summary_total: asNumber(c.summary_total, 0),
        state_timeline: Array.isArray(c.state_timeline) ? c.state_timeline : [],
        sparklines
      }
    }
  })

  const rawSummary = (raw.summary || {}) as Partial<DashboardSummary>
  const minorGroupIds = Array.from(
    new Set([
      ...asNumberArray(raw.minor_degraded_group_ids),
      ...asNumberArray(rawSummary.minor_degraded_group_ids)
    ])
  )
  const degradedGroupIds = asNumberArray(rawSummary.degraded_group_ids)

  const groups: DashboardGroup[] = (Array.isArray(raw.groups) ? raw.groups : []).map((g) => {
    const isMinor = Boolean(g.is_minor_degraded_group) || minorGroupIds.includes(g.id)
    if (isMinor && !minorGroupIds.includes(g.id)) {
      minorGroupIds.push(g.id)
    }
    return {
      ...g,
      is_degraded_group: Boolean(g.is_degraded_group) || degradedGroupIds.includes(g.id),
      is_minor_degraded_group: isMinor
    }
  })

  const computedUpstream503 = accounts.filter((a) => a.checker.health_state === 'upstream_503').length
  const computedMinorDegraded = accounts.filter((a) => a.checker.health_state === 'minor_degraded').length
  const computedQuotaGuardPaused = accounts.filter((a) => a.checker.quota_guard_paused).length

  const upstream503Count = asNumber(
    rawSummary.upstream_503_count ?? raw.scheduler?.upstream_503_count,
    computedUpstream503
  )
  const minorDegradedCount = asNumber(
    rawSummary.minor_degraded_count ?? raw.scheduler?.minor_degraded_count,
    computedMinorDegraded
  )
  const quotaGuardPausedCount = asNumber(
    rawSummary.quota_guard_paused_count ?? raw.scheduler?.quota_guard_paused_count,
    computedQuotaGuardPaused
  )

  const scheduler = {
    enabled: Boolean(raw.scheduler?.enabled),
    running_probes: asNumber(raw.scheduler?.running_probes, 0),
    max_concurrency: asNumber(raw.scheduler?.max_concurrency, 2),
    covered_accounts: asNumber(raw.scheduler?.covered_accounts, 0),
    idle_accounts: asNumber(raw.scheduler?.idle_accounts, 0),
    available_concurrency: asNumber(raw.scheduler?.available_concurrency, 0),
    total_concurrency: asNumber(raw.scheduler?.total_concurrency, 0),
    unavailable_count: asNumber(raw.scheduler?.unavailable_count, 0),
    upstream_503_count: asNumber(raw.scheduler?.upstream_503_count, upstream503Count),
    minor_degraded_count: asNumber(raw.scheduler?.minor_degraded_count, minorDegradedCount),
    quarantined_count: asNumber(raw.scheduler?.quarantined_count, 0),
    recovering_count: asNumber(raw.scheduler?.recovering_count, 0),
    manual_count: asNumber(raw.scheduler?.manual_count, 0),
    quota_guard_paused_count: asNumber(raw.scheduler?.quota_guard_paused_count, quotaGuardPausedCount)
  }

  const computedPro200Eligible = accounts.filter(
    (a) => a.pro_upgrade?.status === 'eligible' && (a.pro_upgrade.target_tier ?? 'pro200') === 'pro200'
  ).length
  const computedPro500Eligible = accounts.filter(
    (a) => a.pro_upgrade?.status === 'eligible' && a.pro_upgrade.target_tier === 'pro500'
  ).length
  const computedPro100Count = accounts.filter((a) => a.pro_upgrade?.current_tier === 'pro100').length
  const computedPro200Count = accounts.filter((a) => a.pro_upgrade?.current_tier === 'pro200').length
  const computedPro500Count = accounts.filter(
    (a) => a.pro_upgrade?.current_tier === 'pro500' || a.pro_upgrade?.status === 'already_pro'
  ).length

  const pro200EligibleCount = asNumber(
    rawSummary.pro200_eligible_count ?? rawSummary.pro_eligible_count ?? undefined,
    computedPro200Eligible
  )
  const pro500EligibleCount = asNumber(
    rawSummary.pro500_eligible_count ?? undefined,
    computedPro500Eligible
  )
  const pro100Count = asNumber(rawSummary.pro100_count ?? undefined, computedPro100Count)
  const pro200Count = asNumber(rawSummary.pro200_count ?? undefined, computedPro200Count)
  const pro500Count = asNumber(rawSummary.pro500_count ?? undefined, computedPro500Count)

  const summary: DashboardSummary = {
    total_accounts: asNumber(rawSummary.total_accounts, accounts.length),
    covered_accounts: asNumber(rawSummary.covered_accounts, scheduler.covered_accounts),
    normal_count: asNumber(rawSummary.normal_count, accounts.filter((a) => a.checker.health_state === 'normal').length),
    degraded_count: asNumber(
      rawSummary.degraded_count,
      accounts.filter((a) => a.checker.health_state === 'degraded' || a.checker.health_state === 'manual_hold').length
    ),
    upstream_503_count: upstream503Count,
    minor_degraded_count: minorDegradedCount,
    quarantined_count: asNumber(rawSummary.quarantined_count, scheduler.quarantined_count),
    recovering_count: asNumber(rawSummary.recovering_count, scheduler.recovering_count),
    manual_count: asNumber(rawSummary.manual_count, scheduler.manual_count),
    error_count: asNumber(rawSummary.error_count, accounts.filter((a) => a.checker.health_state === 'error').length),
    unknown_count: asNumber(rawSummary.unknown_count, accounts.filter((a) => a.checker.health_state === 'unknown').length),
    pro200_eligible_count: pro200EligibleCount,
    pro500_eligible_count: pro500EligibleCount,
    pro100_count: pro100Count,
    pro200_count: pro200Count,
    pro500_count: pro500Count,
    pro_eligible_count: asNumber(rawSummary.pro_eligible_count ?? undefined, pro200EligibleCount),
    pro_already_pro_count: asNumber(
      rawSummary.pro_already_pro_count ?? undefined,
      pro100Count + pro200Count + pro500Count
    ),
    quota_guard_paused_count: quotaGuardPausedCount,
    passive_degraded_count: asNumber(
      rawSummary.passive_degraded_count ?? undefined,
      accounts.filter(
        (a) =>
          a.checker.last_passive_signal_status === 'degraded' ||
          (a.checker.passive_degraded_streak || 0) > 0
      ).length
    ),
    keepalive_today_count: asNumber(
      rawSummary.keepalive_today_count ?? undefined,
      accounts.filter((a) => (a.checker.keepalive_daily_count || 0) > 0).length
    ),
    degraded_group_ids: degradedGroupIds,
    minor_degraded_group_ids: minorGroupIds
  }

  return {
    ...raw,
    scheduler,
    summary,
    minor_degraded_group_ids: minorGroupIds,
    groups,
    platforms: Array.isArray(raw.platforms) ? raw.platforms : [],
    questions: Array.isArray(raw.questions) ? raw.questions : [],
    accounts
  }
}

export const api = {
  getHealth() {
    return request<HealthResponse>('/health', { auth: false })
  },

  async login(payload: { email?: string; password?: string; api_key?: string }) {
    const res = await request<LoginResponse>('/auth/login', {
      method: 'POST',
      body: payload,
      auth: false
    })
    setStoredAuth(res.token, res.auth_type || (payload.api_key ? 'api_key' : 'jwt'))
    return res
  },

  getAuthMe() {
    return request<AuthMeResponse>('/auth/me')
  },

  async getDashboard(params?: {
    search?: string
    group_id?: number | string
    result?: string
    platform?: string
    schedulable?: string
    refresh_usage?: boolean
  }) {
    const raw = await request<DashboardResponse>('/dashboard', { query: params })
    return normalizeDashboard(raw)
  },

  probeAccount(accountId: number) {
    return request<{ ok: boolean; run?: unknown }>(`/accounts/${accountId}/probe`, {
      method: 'POST'
    })
  },

  triggerAccountKeepalive(accountId: number, payload?: { prompt?: string; force?: boolean }) {
    return request<KeepaliveTurnResponse>(`/accounts/${accountId}/keepalive`, {
      method: 'POST',
      body: payload ?? { force: true }
    })
  },

  probeBatch(payload: { account_ids?: number[]; all_enabled?: boolean }) {
    return request<{ queued: number }>('/accounts/probe-batch', {
      method: 'POST',
      body: payload
    })
  },

  connectTestAccount(accountId: number) {
    return request<ConnectTestResponse>(`/accounts/${accountId}/connect-test`, {
      method: 'POST'
    })
  },

  setAccountSchedulable(accountId: number, schedulable: boolean) {
    return request<{ ok?: boolean; schedulable?: boolean }>(`/accounts/${accountId}/schedulable`, {
      method: 'POST',
      body: { schedulable }
    })
  },

  releaseQuotaGuard(accountId: number, enableSchedulable = true) {
    return request<QuotaGuardReleaseResponse>(`/accounts/${accountId}/quota-guard/release`, {
      method: 'POST',
      body: { enable_schedulable: enableSchedulable }
    })
  },

  async getProxies(): Promise<ProxyItem[]> {
    const raw = await request<ProxiesResponse | ProxyItem[]>('/proxies')
    const arr = Array.isArray(raw) ? raw : Array.isArray(raw?.items) ? raw.items : []
    return arr
      .filter((item): item is ProxyItem => Boolean(item && typeof item === 'object' && item.id != null))
      .map((item) => ({
        id: asNumber(item.id, 0),
        name: String(item.name || `#${item.id}`),
        protocol: String(item.protocol || ''),
        host: String(item.host || ''),
        port: asNullableNumber(item.port),
        status: String(item.status || 'active'),
        account_count: Math.max(0, Math.round(asNumber(item.account_count, 0)))
      }))
      .filter((item) => item.id > 0)
  },

  refreshAccountUsage(accountId: number) {
    return request<{ ok?: boolean; quota?: unknown }>(`/accounts/${accountId}/refresh-usage`, {
      method: 'POST'
    })
  },

  quarantineAccount(accountId: number, payload: { reason?: string; cooldown_days?: number }) {
    return request<{ ok?: boolean; state?: unknown }>(`/accounts/${accountId}/quarantine`, {
      method: 'POST',
      body: payload
    })
  },

  minorDegradeAccount(
    accountId: number,
    reasonOrPayload?: string | { reason?: string; retest_wait_min?: number }
  ) {
    const body =
      typeof reasonOrPayload === 'string'
        ? { reason: reasonOrPayload }
        : reasonOrPayload || {}
    return request<{ ok?: boolean; state?: unknown }>(`/accounts/${accountId}/minor-degrade`, {
      method: 'POST',
      body
    })
  },

  releaseAccount(accountId: number, payload: { restore_groups?: boolean; enable_schedulable?: boolean }) {
    return request<{ ok?: boolean; state?: unknown }>(`/accounts/${accountId}/release`, {
      method: 'POST',
      body: payload
    })
  },

  async getAccountHistory(accountId: number, params?: { limit?: number; question_id?: string }): Promise<NormalizedAccountHistory> {
    const raw = await request<Record<string, unknown>>(`/accounts/${accountId}/history`, { query: params })
    const records: HistoryQuestionRecord[] = []

    const runTriggerMap = new Map<number, string>()
    if (Array.isArray(raw?.runs)) {
      for (const run of raw.runs) {
        if (!run || typeof run !== 'object') continue
        const rObj = run as Record<string, unknown>
        const rId = asNumber(rObj.id ?? rObj.run_id, 0)
        const triggerType = rObj.trigger_type ?? rObj.trigger
        if (rId > 0 && triggerType != null && String(triggerType).trim()) {
          runTriggerMap.set(rId, String(triggerType))
        }
      }
    }

    const pushFlatItem = (item: Record<string, unknown>, runMeta?: Record<string, unknown>) => {
      const runId = asNumber(item.run_id ?? runMeta?.id ?? runMeta?.run_id, 0) || undefined
      const id = (item.id ?? `${runId ?? 'r'}_${item.question_id ?? records.length}`) as string | number
      const rawTrigger =
        item.trigger_type ??
        item.trigger ??
        runMeta?.trigger_type ??
        runMeta?.trigger ??
        (runId != null ? runTriggerMap.get(runId) : undefined)

      records.push({
        id,
        run_id: runId,
        question_id: String(item.question_id ?? ''),
        question_name: String(item.question_name ?? item.question_id ?? '未知题目'),
        role:
          item.question_role != null
            ? String(item.question_role)
            : item.role != null
              ? String(item.role)
              : undefined,
        status: asStatus(item.status),
        http_status: item.http_status != null ? asNumber(item.http_status) : null,
        latency_ms: item.latency_ms != null ? asNumber(item.latency_ms) : null,
        prompt: item.prompt != null ? String(item.prompt) : undefined,
        raw_answer:
          item.raw_answer != null
            ? String(item.raw_answer)
            : item.response != null
              ? String(item.response)
              : item.answer != null
                ? String(item.answer)
                : undefined,
        answer_preview: item.answer_preview != null ? String(item.answer_preview) : undefined,
        extracted_answer: item.extracted_answer != null ? String(item.extracted_answer) : null,
        reason:
          item.reason != null && String(item.reason).trim() !== ''
            ? String(item.reason)
            : item.verdict_reason != null && String(item.verdict_reason).trim() !== ''
              ? String(item.verdict_reason)
              : item.error_detail != null && String(item.error_detail).trim() !== ''
                ? String(item.error_detail)
                : undefined,
        model_used: item.model_used != null ? String(item.model_used) : runMeta?.model_used != null ? String(runMeta.model_used) : item.model != null ? String(item.model) : undefined,
        proxy_used: item.proxy_used != null ? String(item.proxy_used) : runMeta?.proxy_used != null ? String(runMeta.proxy_used) : null,
        trigger: rawTrigger != null ? String(rawTrigger) : undefined,
        created_at: String(item.created_at ?? runMeta?.created_at ?? '')
      })
    }

    if (Array.isArray(raw?.question_results)) {
      for (const entry of raw.question_results) {
        if (entry && typeof entry === 'object') {
          pushFlatItem(entry as Record<string, unknown>)
        }
      }
    } else {
      const candidates = raw?.runs ?? raw?.items ?? raw?.history ?? raw?.records ?? (Array.isArray(raw) ? raw : [])
      if (Array.isArray(candidates)) {
        for (const entry of candidates) {
          if (!entry || typeof entry !== 'object') continue
          const obj = entry as Record<string, unknown>
          const nested = obj.question_results ?? obj.results ?? obj.questions
          if (Array.isArray(nested) && nested.length > 0) {
            for (const sub of nested) {
              if (sub && typeof sub === 'object') {
                pushFlatItem(sub as Record<string, unknown>, obj)
              }
            }
          } else {
            pushFlatItem(obj)
          }
        }
      }
    }

    const rawTransitions = raw?.state_transitions ?? raw?.transitions ?? raw?.state_timeline ?? []
    const transitions: StateTransitionRecord[] = Array.isArray(rawTransitions)
      ? rawTransitions
          .filter((t): t is Record<string, unknown> => Boolean(t && typeof t === 'object'))
          .map((t) => ({
            id: t.id != null ? asNumber(t.id) : undefined,
            from_state: t.from_state != null ? String(t.from_state) : undefined,
            to_state: t.to_state != null ? String(t.to_state) : undefined,
            state: t.state != null ? String(t.state) : undefined,
            reason: t.reason != null ? String(t.reason) : undefined,
            started_at: t.started_at != null ? String(t.started_at) : undefined,
            ended_at: t.ended_at != null ? String(t.ended_at) : null,
            duration_seconds: t.duration_seconds != null ? asNumber(t.duration_seconds) : undefined,
            created_at: t.created_at != null ? String(t.created_at) : undefined
          }))
      : []

    return { records, transitions }
  },

  updateAccountSettings(accountId: number, payload: AccountSettingsUpdate) {
    return request<{ ok?: boolean }>(`/accounts/${accountId}/settings`, {
      method: 'PUT',
      body: payload
    })
  },

  batchAccountSettings(payload: {
    account_ids: number[]
    mode?: 'auto' | 'manual' | 'skip'
    strategy_id?: string | null
    action?: BatchAccountAction
  }) {
    return request<{ ok?: boolean; updated?: number; queued?: number; action_count?: number }>('/accounts/batch-settings', {
      method: 'POST',
      body: payload
    })
  },

  async getSettings(): Promise<PluginSettings> {
    const res = await request<PluginSettings>('/settings')
    return {
      ...res,
      naming: normalizeNaming(res.naming),
      upstream_503: normalizeUpstream503(res.upstream_503),
      pro_upgrade: normalizeProUpgradeSettings(res.pro_upgrade),
      isolation_proxy: normalizeIsolationProxySettings(res.isolation_proxy),
      quota_guard: normalizeQuotaGuardSettings(res.quota_guard),
      passive_degraded: normalizePassiveDegradedSettings(res.passive_degraded),
      quarantine_keepalive: normalizeQuarantineKeepaliveSettings(res.quarantine_keepalive),
      auto_schedule: normalizeAutoScheduleConfig(res.auto_schedule)
    }
  },

  async saveSettings(payload: Partial<PluginSettings>): Promise<PluginSettings> {
    const body: Record<string, unknown> = {
      ...payload,
      ...(payload.auto_schedule
        ? { auto_schedule: normalizeAutoScheduleConfig(payload.auto_schedule) }
        : {}),
      ...(payload.isolation_proxy
        ? { isolation_proxy: normalizeIsolationProxySettings(payload.isolation_proxy) }
        : {}),
      ...(payload.pro_upgrade
        ? { pro_upgrade: normalizeProUpgradeSettings(payload.pro_upgrade) }
        : {}),
      ...(payload.quota_guard
        ? { quota_guard: normalizeQuotaGuardSettings(payload.quota_guard) }
        : {}),
      ...(payload.passive_degraded
        ? { passive_degraded: serializePassiveDegradedSettingsForSave(payload.passive_degraded) }
        : {}),
      ...(payload.quarantine_keepalive
        ? { quarantine_keepalive: normalizeQuarantineKeepaliveSettings(payload.quarantine_keepalive) }
        : {})
    }
    const res = await request<PluginSettings>('/settings', {
      method: 'PUT',
      body
    })
    return {
      ...res,
      naming: normalizeNaming(res.naming),
      upstream_503: normalizeUpstream503(res.upstream_503),
      pro_upgrade: normalizeProUpgradeSettings(res.pro_upgrade),
      isolation_proxy: normalizeIsolationProxySettings(res.isolation_proxy),
      quota_guard: normalizeQuotaGuardSettings(res.quota_guard),
      passive_degraded: normalizePassiveDegradedSettings(res.passive_degraded),
      quarantine_keepalive: normalizeQuarantineKeepaliveSettings(res.quarantine_keepalive),
      auto_schedule: normalizeAutoScheduleConfig(res.auto_schedule)
    }
  },

  saveAdminKey(admin_api_key: string) {
    return request<{ ok?: boolean; valid?: boolean; message?: string }>('/settings/admin-key', {
      method: 'POST',
      body: { admin_api_key }
    })
  },

  testWebhook() {
    return request<{ ok?: boolean; message?: string; results?: unknown }>('/settings/test-webhook', {
      method: 'POST'
    })
  },

  async runManualTest(payload: {
    account_id: number
    question_ids?: string[]
    custom_prompt?: string
    model_override?: string
    record_to_history?: boolean
  }): Promise<ManualTestResponse> {
    const raw = await request<Record<string, unknown>>('/manual-test', {
      method: 'POST',
      body: payload
    })

    const mapOne = (item: Record<string, unknown>): ManualTestQuestionResult => ({
      question_id: item.question_id != null ? String(item.question_id) : undefined,
      question_name: item.question_name != null ? String(item.question_name) : undefined,
      status: asStatus(item.status),
      http_status: item.http_status != null ? asNumber(item.http_status) : null,
      latency_ms: item.latency_ms != null ? asNumber(item.latency_ms) : null,
      prompt: item.prompt != null ? String(item.prompt) : undefined,
      raw_answer:
        item.raw_answer != null
          ? String(item.raw_answer)
          : item.response != null
            ? String(item.response)
            : undefined,
      extracted_answer: item.extracted_answer != null ? String(item.extracted_answer) : null,
      reason: item.reason != null ? String(item.reason) : undefined,
      model_used: item.model_used != null ? String(item.model_used) : raw.model_used != null ? String(raw.model_used) : undefined,
      proxy_used: item.proxy_used != null ? String(item.proxy_used) : raw.proxy_used != null ? String(raw.proxy_used) : null
    })

    let results: ManualTestQuestionResult[] = []
    if (Array.isArray(raw.results)) {
      results = raw.results.filter((x): x is Record<string, unknown> => Boolean(x && typeof x === 'object')).map(mapOne)
    } else if (raw.status !== undefined) {
      results = [mapOne(raw)]
    }

    return {
      ok: raw.ok !== false,
      account_id: raw.account_id != null ? asNumber(raw.account_id) : payload.account_id,
      overall_status: raw.overall_status != null ? String(raw.overall_status) : undefined,
      model_used: raw.model_used != null ? String(raw.model_used) : results[0]?.model_used,
      proxy_used: raw.proxy_used != null ? String(raw.proxy_used) : results[0]?.proxy_used ?? null,
      results
    }
  },

  async getErrorStats(hours = 24): Promise<NormalizedErrorStats> {
    const raw = await request<Record<string, unknown>>('/stats/errors', { query: { hours } })
    const s = (raw.summary && typeof raw.summary === 'object' ? raw.summary : raw) as Record<string, unknown>

    const count503 = asNumber(s.error_503 ?? s.count_503 ?? s.http_503 ?? s['503'], 0)
    const count429 = asNumber(s.error_429 ?? s.count_429 ?? s.http_429 ?? s['429'] ?? s.rate_limited, 0)
    const countAuth = asNumber(
      s.count_auth ??
        s.count_401_403 ??
        s.http_401_403 ??
        (s.error_401 != null || s.error_403 != null
          ? asNumber(s.error_401, 0) + asNumber(s.error_403, 0)
          : asNumber(s.count_401, 0) + asNumber(s.count_403, 0)),
      0
    )
    const countTimeout = asNumber(s.timeout ?? s.count_timeout ?? s.timeouts, 0)
    const count5xx = asNumber(s.error_5xx ?? s.count_5xx ?? s.http_5xx, count503)
    const totalErrors = asNumber(s.errors ?? s.total_errors ?? s.total, count503 + count429 + countAuth + countTimeout)

    const rawBuckets = raw.hourly_trend ?? raw.hourly ?? raw.trend ?? raw.buckets ?? raw.series ?? []
    const buckets: ErrorStatsBucket[] = Array.isArray(rawBuckets)
      ? rawBuckets
          .filter((b): b is Record<string, unknown> => Boolean(b && typeof b === 'object'))
          .map((b) => {
            const c503 = asNumber(b.error_503 ?? b.count_503 ?? b.http_503 ?? b['503'], 0)
            const c429 = asNumber(b.error_429 ?? b.count_429 ?? b.http_429 ?? b['429'], 0)
            const explicitErrors = b.errors ?? b.total_errors ?? b.error_count
            const errorTotal =
              explicitErrors != null
                ? asNumber(explicitErrors, 0)
                : asNumber(b.total ?? b.count, c503 + c429 + asNumber(b.other_error ?? b.count_other ?? b.other, 0))
            return {
              label: String(b.hour ?? b.label ?? b.bucket ?? b.time ?? ''),
              total: errorTotal,
              count_503: c503,
              count_429: c429,
              count_other: Math.max(0, errorTotal - c503 - c429)
            }
          })
      : []

    const rawAccounts = raw.by_account ?? raw.accounts ?? []
    const by_account: ErrorStatsByAccount[] = Array.isArray(rawAccounts)
      ? rawAccounts
          .filter((a): a is Record<string, unknown> => Boolean(a && typeof a === 'object'))
          .map((a) => ({
            account_id: asNumber(a.account_id ?? a.id, 0),
            account_name: String(a.account_name ?? a.name ?? `#${a.account_id ?? a.id}`),
            total: asNumber(a.errors ?? a.total_errors ?? a.total ?? a.count, 0),
            count_503: asNumber(a.error_503 ?? a.count_503 ?? a.http_503 ?? a['503'], 0),
            count_429: asNumber(a.error_429 ?? a.count_429 ?? a.http_429 ?? a['429'], 0),
            count_auth: asNumber(
              a.count_auth ??
                a.count_401_403 ??
                (a.error_401 != null || a.error_403 != null
                  ? asNumber(a.error_401, 0) + asNumber(a.error_403, 0)
                  : asNumber(a.count_401, 0) + asNumber(a.count_403, 0)),
              0
            ),
            count_timeout: asNumber(a.timeout ?? a.count_timeout ?? a.timeouts, 0),
            last_error_at: a.last_error_at != null ? String(a.last_error_at) : null
          }))
      : []

    const rawRecent = raw.recent ?? raw.entries ?? raw.recent_errors ?? []
    const recent: ErrorStatsRecentEntry[] = Array.isArray(rawRecent)
      ? rawRecent
          .filter((r): r is Record<string, unknown> => Boolean(r && typeof r === 'object'))
          .map((r, idx) => ({
            id: (r.id ?? idx) as string | number,
            account_id: r.account_id != null ? asNumber(r.account_id) : undefined,
            account_name: r.account_name != null ? String(r.account_name) : undefined,
            question_name: r.question_name != null ? String(r.question_name) : undefined,
            http_status: r.http_status != null ? asNumber(r.http_status) : null,
            status: r.status != null ? String(r.status) : undefined,
            latency_ms: r.latency_ms != null ? asNumber(r.latency_ms) : null,
            reason:
              r.reason != null && String(r.reason).trim() !== ''
                ? String(r.reason)
                : r.error_detail != null && String(r.error_detail).trim() !== ''
                  ? String(r.error_detail)
                  : r.error_message != null
                    ? String(r.error_message)
                    : undefined,
            created_at: String(r.created_at ?? '')
          }))
      : []

    return {
      hours,
      summary: {
        total_errors: totalErrors,
        count_503: count503,
        count_429: count429,
        count_auth: countAuth,
        count_timeout: countTimeout,
        count_5xx: count5xx
      },
      buckets,
      by_account,
      recent
    }
  },

  async getLogs(params?: { limit?: number; level?: string; category?: string; account_id?: number }): Promise<PluginLogEntry[]> {
    const raw = await request<unknown>('/logs', { query: params })
    if (Array.isArray(raw)) return raw as PluginLogEntry[]
    if (raw && typeof raw === 'object') {
      const obj = raw as Record<string, unknown>
      const arr = obj.logs ?? obj.items ?? obj.entries ?? []
      if (Array.isArray(arr)) return arr as PluginLogEntry[]
    }
    return []
  },

  toggleScheduler(enabled: boolean) {
    return request<{ ok?: boolean; enabled: boolean }>('/scheduler/toggle', {
      method: 'POST',
      body: { enabled }
    })
  }
}
