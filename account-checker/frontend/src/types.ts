export type QuestionRunStatus =
  | 'normal'
  | 'degraded'
  | 'observe_degraded'
  | 'upstream_503'
  | 'rate_limited'
  | 'error'
  | 'skipped'

export type RunOverallStatus =
  | 'normal'
  | 'degraded'
  | 'upstream_503'
  | 'rate_limited'
  | 'error'

export type AccountHealthState =
  | 'unknown'
  | 'normal'
  | 'degraded'
  | 'upstream_503'
  | 'minor_degraded'
  | 'quarantined'
  | 'recovering'
  | 'manual_hold'
  | 'error'

export type MinorRetestStatus = 'waiting' | 'passed_stay' | null
export type QuotaGuardType = '5h' | '7d' | null

export type AccountCheckerMode = 'auto' | 'manual' | 'skip'
export type QuestionRole = 'judge' | 'observe'
export type JudgeType = 'ciallo' | 'number_answer' | 'keyword_include' | 'keyword_exclude' | 'regex'
export type RetestFailPolicy = 'extend_cooldown' | 'manual_hold'
export type UnschedulableProbeMode = 'slow' | 'skip' | 'normal'
export type DegradedGroupMode = 'replace' | 'append'
export type MinorGroupMode = 'replace' | 'keep_and_add'
export type MinorRetestPassPolicy = 'stay_in_minor' | 'restore_original'
export type BatchAccountAction = 'probe' | 'release' | 'quarantine' | 'minor_degrade'
export type ProUpgradeStatus = 'already_pro' | 'eligible' | 'tracking' | 'blocked' | 'not_applicable'
export type ProUpgradeDayCalcMode = 'calendar_days' | 'exact_hours'
export type ProTier = 'plus' | 'pro100' | 'pro200' | 'pro500' | 'other'
export type ProTargetTier = 'pro200' | 'pro500' | null
export type ProTierSource = 'override' | 'auto'
export type ProTierOverride = '' | 'plus' | 'pro100' | 'pro200' | 'pro500' | null
export type PassiveDegradedAction = 'observe' | 'trigger_probe' | 'quarantine'
export type KeepaliveReasoningEffort = '' | 'minimal' | 'low' | 'medium' | 'high'
export type SettingsTabId =
  | 'channel'
  | 'strategies'
  | 'questions'
  | 'upstream_503'
  | 'quota_guard'
  | 'passive_keepalive'
  | 'pro_upgrade'
  | 'manual_test'
  | 'naming'
  | 'batch'
  | 'request'
  | 'schedule'

export interface HealthResponse {
  status: string
  version: string
  sub2api_connected: boolean
  sub2api_version?: string
  admin_key_configured?: boolean
}

export interface AuthUser {
  id?: number
  email?: string
  username?: string
  role: string
}

export interface LoginResponse {
  token: string
  auth_type: 'jwt' | 'api_key'
  user?: AuthUser
}

export interface AuthMeResponse {
  authenticated: boolean
  user?: AuthUser
}

export interface DashboardSchedulerStats {
  enabled: boolean
  running_probes: number
  max_concurrency: number
  covered_accounts: number
  idle_accounts: number
  available_concurrency: number
  total_concurrency: number
  unavailable_count: number
  upstream_503_count: number
  minor_degraded_count: number
  quarantined_count: number
  recovering_count: number
  manual_count: number
  quota_guard_paused_count: number
}

export interface DashboardSummary {
  total_accounts: number
  covered_accounts: number
  normal_count: number
  degraded_count: number
  upstream_503_count: number
  minor_degraded_count: number
  quarantined_count: number
  recovering_count: number
  manual_count: number
  error_count: number
  unknown_count: number
  pro200_eligible_count: number
  pro500_eligible_count: number
  pro100_count: number
  pro200_count: number
  pro500_count: number
  pro_eligible_count: number
  pro_already_pro_count: number
  quota_guard_paused_count: number
  passive_degraded_count: number
  keepalive_today_count: number
  degraded_group_ids: number[]
  minor_degraded_group_ids: number[]
}

export interface DashboardGroup {
  id: number
  name: string
  platform?: string
  account_count: number
  is_degraded_group?: boolean
  is_minor_degraded_group?: boolean
}

export interface DashboardQuestionSummary {
  id: string
  name: string
  role: QuestionRole
  enabled: boolean
  sort_order: number
}

export interface AccountGroupRef {
  id: number
  name: string
}

export interface AccountQuota {
  five_hour_pct?: number | null
  five_hour_reset_at?: string | null
  seven_day_pct?: number | null
  seven_day_reset_at?: string | null
  today_requests?: number | null
  today_tokens?: number | null
  today_cost?: number | null
  updated_at?: string | null
}

export interface StateTimelineSegment {
  state: string
  started_at: string
  ended_at?: string | null
  duration_seconds: number
}

export interface SparklineItem {
  run_id: number
  status: QuestionRunStatus
  http_status?: number | null
  latency_ms?: number | null
  answer_preview?: string | null
  reason?: string | null
  created_at: string
}

export interface AccountProUpgradeInfo {
  enabled: boolean
  status: ProUpgradeStatus
  current_tier: ProTier
  target_tier: ProTargetTier
  tier_source: ProTierSource
  clean_days: number
  clean_hours: number
  required_days: number
  remaining_days: number
  day_calc_mode: ProUpgradeDayCalcMode
  timezone: string
  is_custom_baseline: boolean
  baseline_at_hkt: string | null
  clean_since_hkt: string | null
  eligible_date_hkt: string | null
  eligible_at_hkt: string | null
  last_reset_reason: string | null
  last_reset_at_hkt: string | null
  has_503_warning: boolean
  count_503: number
}

export interface AccountSettingsUpdate {
  mode: AccountCheckerMode
  strategy_id: string | null
  custom_model?: string | null
  notes_override?: string | null
  pro_baseline_at?: string | null
  pro_tier_override?: string | null
}

export interface AccountCheckerInfo {
  health_state: AccountHealthState
  mode: AccountCheckerMode
  strategy_id?: string | null
  strategy_name?: string | null
  strategy_source?: 'channel' | 'account' | 'default' | string
  custom_model?: string | null
  notes_override?: string | null
  pro_baseline_at: string | null
  pro_tier_override: ProTierOverride
  pro_tier_changed_at: string | null
  pro_tier_changed_tier?: ProTierOverride
  original_proxy_id: number | null
  isolation_proxy_applied: boolean
  quota_guard_paused: boolean
  quota_guard_type: QuotaGuardType
  quota_guard_reason: string | null
  quota_guard_paused_at: string | null
  quota_guard_resume_at: string | null
  quota_guard_triggered_percent: number | null
  passive_degraded_streak: number
  last_passive_signal_status?: string | null
  last_passive_signal_reason?: string | null
  last_passive_signal_detail?: string | null
  last_passive_signal_at?: string | null
  last_passive_signal_model?: string | null
  last_passive_signal_source?: string | null
  keepalive_session_id?: string | null
  last_keepalive_at?: string | null
  next_keepalive_at?: string | null
  keepalive_last_status?: string | null
  keepalive_last_error?: string | null
  keepalive_daily_date?: string | null
  keepalive_daily_count: number
  keepalive_total_count: number
  keepalive_history_count: number
  is_probing: boolean
  consecutive_degraded: number
  consecutive_503: number
  minor_group_id?: number | null
  minor_entered_at?: string | null
  minor_retest_at?: string | null
  minor_retest_status?: MinorRetestStatus
  minor_reason?: string | null
  last_overall_status?: RunOverallStatus | string | null
  recovery_pass_count: number
  recovery_required: number
  retest_fail_count: number
  quarantine_started_at?: string | null
  quarantine_until?: string | null
  quarantine_reason?: string | null
  last_checked_at?: string | null
  next_check_at?: string | null
  summary_passed: number
  summary_total: number
  state_timeline: StateTimelineSegment[]
  sparklines: Record<string, SparklineItem[]>
}

export interface DashboardAccount {
  id: number
  name: string
  email?: string | null
  platform: string
  type: string
  plan_type?: string | null
  subscription_expires_at?: string | null
  status: string
  schedulable: boolean
  concurrency: number
  current_concurrency: number
  priority: number
  proxy_id?: number | null
  notes?: string | null
  groups: AccountGroupRef[]
  original_group_ids: number[]
  last_used_at?: string | null
  error_message?: string | null
  rate_limited_at?: string | null
  rate_limit_reset_at?: string | null
  quota?: AccountQuota | null
  pro_upgrade?: AccountProUpgradeInfo
  checker: AccountCheckerInfo
}

export type AccountItem = DashboardAccount

export interface DashboardResponse {
  synced_at: string
  sub2api_connected: boolean
  scheduler: DashboardSchedulerStats
  summary: DashboardSummary
  minor_degraded_group_ids: number[]
  groups: DashboardGroup[]
  platforms: string[]
  questions: DashboardQuestionSummary[]
  accounts: DashboardAccount[]
}

export interface ChannelPolicy {
  group_id: number
  group_name: string
  platform: string
  strategy_id: string | null
  enabled: boolean
}

export interface StrategyConfig {
  id: string
  name: string
  description: string
  enabled: boolean
  min_interval_min: number
  max_interval_min: number
  question_ids: string[]
  consecutive_degraded_to_quarantine: number
  cooldown_days: number
  recovery_pass_count: number
  auto_stop_schedulable: boolean
  auto_move_degraded_group: boolean
  on_retest_fail: RetestFailPolicy
}

export interface JudgeConfig {
  normal_patterns?: string[]
  degraded_patterns?: string[]
  expected_number?: string
  keywords?: string[]
  match_all?: boolean
  pattern?: string
  must_match?: boolean
  case_sensitive?: boolean
  [key: string]: unknown
}

export interface QuestionConfig {
  id: string
  name: string
  enabled: boolean
  role: QuestionRole
  sort_order: number
  prompt: string
  judge_type: JudgeType
  judge_config: JudgeConfig
  model_override: string
  builtin?: boolean
}

export interface NamingConfig {
  degraded_group_name: string
  degraded_group_mode: DegradedGroupMode
  degraded_group_id_by_platform: Record<string, number>
  minor_degraded_group_name: string
  minor_degraded_group_id_by_platform: Record<string, number>
  annotate_notes: boolean
  note_tag: string
  minor_note_tag: string
  restore_notes_on_recovery: boolean
}

export interface Upstream503Settings {
  enabled: boolean
  consecutive_threshold: number
  retry_interval_min: number
  retest_wait_min: number
  retest_question_id: string
  minor_group_mode: MinorGroupMode
  disable_scheduling_while_waiting: boolean
  on_retest_pass: MinorRetestPassPolicy
  stay_schedulable: boolean
  stay_recheck_min: number
}

export interface ProxyItem {
  id: number
  name: string
  protocol: string
  host: string
  port: number | null
  status: string
  account_count: number
}

export interface ProxiesResponse {
  items: ProxyItem[]
  total: number
}

export interface QuotaGuardReleaseResponse {
  ok: boolean
  account_id: number
  schedulable_enabled: boolean
  snooze_until?: string | null
  state?: unknown
}

export interface IsolationProxySettings {
  enabled: boolean
  apply_on_minor_degraded: boolean
  apply_on_quarantine: boolean
  isolation_proxy_ids: number[]
  restore_original_on_release: boolean
  recovery_proxy_ids: number[]
  recovery_max_accounts_per_proxy: number
}

export interface QuotaGuardSettings {
  enabled: boolean
  poll_interval_sec: number
  max_5h_percent: number
  max_7d_percent: number
  resume_buffer_sec: number
  resume_below_5h_percent: number
  resume_below_7d_percent: number
  skip_probes_while_cooling: boolean
  only_oauth_openai: boolean
  exclude_account_ids: number[]
  high_usage_probe_skip_enabled: boolean
  high_usage_skip_5h_percent: number
  high_usage_skip_7d_percent: number
  high_usage_skip_keepalive: boolean
  high_usage_defer_retest: boolean
}

export interface PassiveDegradedSettings {
  enabled: boolean
  detect_on_probes: boolean
  detect_on_keepalive: boolean
  action: PassiveDegradedAction
  consecutive_threshold: number
  probe_cooldown_min: number
  ingest_token: string
  has_ingest_token?: boolean
  ingest_token_masked?: string
  clear_ingest_token?: boolean
}

export interface QuarantineKeepaliveSettings {
  enabled: boolean
  only_oauth_openai: boolean
  apply_to_minor_degraded: boolean
  window_start: string
  window_end: string
  timezone: string
  interval_min: number
  max_daily_turns: number
  max_history_messages: number
  prompts: string[]
  model_override: string
  reasoning_effort: KeepaliveReasoningEffort
  timeout_seconds: number
}

export interface KeepaliveTurnResponse {
  ok: boolean
  result: {
    account_id: number
    ok: boolean
    status: string
    model_used?: string
    proxy_used?: string
    prompt?: string
    reply_text?: string
    http_status?: number | null
    latency_ms?: number
    error_detail?: string
    session_id?: string
    passive_signal?: {
      degraded: boolean
      reason: string
      detail: string
      model?: string
    } | null
    created_at?: string
  }
}

export interface ProUpgradeSettings {
  enabled: boolean
  required_days: number
  pro500_required_days: number
  timezone: string
  day_calc_mode: ProUpgradeDayCalcMode
  reset_on_degraded: boolean
  reset_on_502: boolean
  reset_on_503: boolean
  include_sub2api_ops_502: boolean
}

export interface RequestConfig {
  openai_oauth_model: string
  openai_apikey_model: string
  anthropic_model: string
  gemini_model: string
  instructions: string
  reasoning_effort: string
  codex_user_agent: string
  codex_client_version: string
  timeout_seconds: number
  max_tokens: number
  use_proxy: boolean
  auto_refresh_oauth_on_401: boolean
}

export interface AutoScheduleConfig {
  enabled: boolean
  max_concurrency: number
  min_interval_min: number
  max_interval_min: number
  cooldown_days: number
  error_retry_min: number
  consecutive_degraded_to_quarantine: number
  recovery_pass_count: number
  auto_stop_schedulable: boolean
  auto_move_degraded_group: boolean
  on_retest_fail: RetestFailPolicy
  unschedulable_probe_mode: UnschedulableProbeMode
  unschedulable_interval_min: number
  webhook_url: string
  telegram_bot_token: string
  telegram_chat_id: string
  notify_on_degrade: boolean
  notify_on_recover: boolean
  notify_on_retest_fail: boolean
}

export interface PluginSettings {
  channel_policies: ChannelPolicy[]
  strategies: StrategyConfig[]
  questions: QuestionConfig[]
  naming: NamingConfig
  upstream_503: Upstream503Settings
  pro_upgrade: ProUpgradeSettings
  isolation_proxy: IsolationProxySettings
  quota_guard: QuotaGuardSettings
  passive_degraded: PassiveDegradedSettings
  quarantine_keepalive: QuarantineKeepaliveSettings
  request_config: RequestConfig
  auto_schedule: AutoScheduleConfig
  sub2api_admin_key_set: boolean
}

export interface ConnectTestResponse {
  ok: boolean
  status: string
  output?: string
  latency_ms?: number
  error?: string
}

export interface ManualTestQuestionResult {
  question_id?: string
  question_name?: string
  status: QuestionRunStatus
  http_status?: number | null
  latency_ms?: number | null
  prompt?: string
  raw_answer?: string
  extracted_answer?: string | null
  reason?: string
  model_used?: string
  proxy_used?: string | null
}

export interface ManualTestResponse {
  ok?: boolean
  account_id?: number
  overall_status?: string
  model_used?: string
  proxy_used?: string | null
  results: ManualTestQuestionResult[]
}

export interface HistoryQuestionRecord {
  id: string | number
  run_id?: number
  question_id: string
  question_name: string
  role?: QuestionRole | string
  status: QuestionRunStatus
  http_status?: number | null
  latency_ms?: number | null
  prompt?: string
  raw_answer?: string
  answer_preview?: string
  extracted_answer?: string | null
  reason?: string
  model_used?: string
  proxy_used?: string | null
  trigger?: string
  created_at: string
}

export interface StateTransitionRecord {
  id?: number
  from_state?: string
  to_state?: string
  state?: string
  reason?: string
  started_at?: string
  ended_at?: string | null
  duration_seconds?: number
  created_at?: string
}

export interface NormalizedAccountHistory {
  records: HistoryQuestionRecord[]
  transitions: StateTransitionRecord[]
}

export interface ErrorStatsSummary {
  total_errors: number
  count_503: number
  count_429: number
  count_auth: number
  count_timeout: number
  count_5xx: number
}

export interface ErrorStatsBucket {
  label: string
  total: number
  count_503: number
  count_429: number
  count_other: number
}

export interface ErrorStatsByAccount {
  account_id: number
  account_name: string
  total: number
  count_503: number
  count_429: number
  count_auth: number
  count_timeout: number
  last_error_at?: string | null
}

export interface ErrorStatsRecentEntry {
  id: string | number
  account_id?: number
  account_name?: string
  question_name?: string
  http_status?: number | null
  status?: string
  latency_ms?: number | null
  reason?: string
  created_at: string
}

export interface NormalizedErrorStats {
  hours: number
  summary: ErrorStatsSummary
  buckets: ErrorStatsBucket[]
  by_account: ErrorStatsByAccount[]
  recent: ErrorStatsRecentEntry[]
}

export interface PluginLogEntry {
  id: number | string
  level: 'INFO' | 'WARN' | 'WARNING' | 'ERROR' | 'DEBUG' | string
  category: string
  account_id?: number | null
  account_name?: string | null
  message: string
  details?: unknown
  created_at: string
}
