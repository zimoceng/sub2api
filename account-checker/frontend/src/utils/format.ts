import type {
  AccountCheckerInfo,
  AccountHealthState,
  AccountProUpgradeInfo,
  DashboardAccount,
  ProTargetTier,
  ProTier,
  ProUpgradeStatus,
  QuestionRunStatus,
  StateTimelineSegment
} from '@/types'

export const STATUS_COLORS: Record<QuestionRunStatus, string> = {
  normal: '#10b981',
  degraded: '#ef4444',
  observe_degraded: '#fb7185',
  upstream_503: '#f97316',
  rate_limited: '#f59e0b',
  error: '#94a3b8',
  skipped: '#cbd5e1'
}

export const STATUS_LABELS: Record<QuestionRunStatus, string> = {
  normal: '正常',
  degraded: '判定是降智',
  observe_degraded: '观察项降智',
  upstream_503: '上游 503',
  rate_limited: '限流 (429)',
  error: '错误 / 超时',
  skipped: '跳过'
}

export const TRIGGER_LABELS: Record<string, string> = {
  scheduled: '定时探测',
  manual: '手动检测',
  batch: '批量检测',
  retest: '冷却复测',
  minor_retest: '微降智糖果复测',
  passive_signal: '被动降智复测',
  manual_test: '手动测试'
}

export function formatTriggerLabel(trigger?: string | null): string {
  if (!trigger) return ''
  return TRIGGER_LABELS[trigger] || trigger
}

export const HEALTH_STATE_META: Record<
  AccountHealthState,
  { label: string; color: string; textClass: string; badgeClass: string; dotClass: string }
> = {
  normal: {
    label: '全部正常',
    color: '#10b981',
    textClass: 'text-emerald-600 dark:text-emerald-400',
    badgeClass: 'bg-emerald-50 text-emerald-700 border-emerald-200/80 dark:bg-emerald-950/50 dark:text-emerald-300 dark:border-emerald-800/70',
    dotClass: 'bg-emerald-500'
  },
  degraded: {
    label: '存在降智',
    color: '#ef4444',
    textClass: 'text-red-600 dark:text-red-400',
    badgeClass: 'bg-red-50 text-red-700 border-red-200/80 dark:bg-red-950/50 dark:text-red-300 dark:border-red-800/70',
    dotClass: 'bg-red-500'
  },
  upstream_503: {
    label: '上游 503',
    color: '#f97316',
    textClass: 'text-orange-600 dark:text-orange-400',
    badgeClass: 'bg-orange-50 text-orange-700 border-orange-200/80 dark:bg-orange-950/50 dark:text-orange-300 dark:border-orange-800/70',
    dotClass: 'bg-[#f97316]'
  },
  minor_degraded: {
    label: '微降智',
    color: '#d97706',
    textClass: 'text-amber-600 dark:text-amber-400',
    badgeClass: 'bg-amber-50 text-amber-800 border-amber-300/80 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-700/70',
    dotClass: 'bg-[#d97706]'
  },
  quarantined: {
    label: '隔离冷却中',
    color: '#f59e0b',
    textClass: 'text-amber-600 dark:text-amber-400',
    badgeClass: 'bg-amber-50 text-amber-700 border-amber-200/80 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-800/70',
    dotClass: 'bg-amber-500'
  },
  recovering: {
    label: '复测恢复中',
    color: '#f59e0b',
    textClass: 'text-amber-600 dark:text-amber-400',
    badgeClass: 'bg-amber-50 text-amber-700 border-amber-200/80 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-800/70',
    dotClass: 'bg-amber-400'
  },
  manual_hold: {
    label: '待人工处理',
    color: '#e11d48',
    textClass: 'text-rose-700 dark:text-rose-400',
    badgeClass: 'bg-rose-50 text-rose-800 border-rose-200/80 dark:bg-rose-950/60 dark:text-rose-300 dark:border-rose-800/70',
    dotClass: 'bg-rose-600'
  },
  error: {
    label: '限流 / 异常',
    color: '#94a3b8',
    textClass: 'text-slate-600 dark:text-slate-300',
    badgeClass: 'bg-slate-100 text-slate-700 border-slate-200/80 dark:bg-slate-800 dark:text-slate-300 dark:border-slate-700',
    dotClass: 'bg-slate-400'
  },
  unknown: {
    label: '待检测',
    color: '#cbd5e1',
    textClass: 'text-slate-400 dark:text-slate-500',
    badgeClass: 'bg-slate-50 text-slate-500 border-slate-200/70 dark:bg-slate-800/60 dark:text-slate-400 dark:border-slate-700',
    dotClass: 'bg-slate-300'
  }
}

export function matchesResultFilter(
  item: Pick<DashboardAccount, 'checker' | 'pro_upgrade'> | AccountCheckerInfo,
  resultFilter: string
): boolean {
  const isAccountItem = 'checker' in item
  const checker = isAccountItem ? item.checker : item
  const proUpgrade = isAccountItem ? item.pro_upgrade : undefined
  const st = checker.health_state || 'unknown'
  const rf = (resultFilter || 'all').trim().toLowerCase()
  if (!rf || rf === 'all') return true
  if (rf === 'pro100' || rf === 'pro200' || rf === 'pro500') {
    return proUpgrade?.current_tier === rf
  }
  if (rf === 'pro200_eligible' || rf === 'pro_eligible') {
    return proUpgrade?.status === 'eligible' && (proUpgrade.target_tier ?? 'pro200') === 'pro200'
  }
  if (rf === 'pro500_eligible') {
    return proUpgrade?.status === 'eligible' && proUpgrade.target_tier === 'pro500'
  }
  if (rf === 'quota_paused') return Boolean(checker.quota_guard_paused)
  if (rf === 'passive_degraded') {
    return (
      checker.last_passive_signal_status === 'degraded' ||
      (checker.passive_degraded_streak || 0) > 0
    )
  }
  if (rf === 'degraded') return st === 'degraded' || st === 'manual_hold'
  if (rf === 'quarantined') return st === 'quarantined' || st === 'recovering'
  if (rf === 'upstream_503') {
    return (
      st === 'upstream_503' ||
      (st === 'minor_degraded' && checker.minor_retest_status === 'waiting') ||
      checker.last_overall_status === 'upstream_503' ||
      (checker.consecutive_503 || 0) > 0
    )
  }
  if (rf === 'minor_degraded') return st === 'minor_degraded'
  if (rf === 'error') return st === 'error'
  return st === rf
}

export function formatShortMonthDay(dateStr?: string | null): string {
  if (!dateStr) return ''
  const m = dateStr.trim().match(/^\d{4}-(\d{2}-\d{2})/)
  if (m) return m[1]
  return dateStr.trim().slice(0, 10)
}

export function formatProCleanDuration(cleanHours?: number | null): string {
  const h = Math.max(0, Number(cleanHours || 0))
  if (h < 24) return `${h.toFixed(1)} 小时`
  const days = Math.floor(h / 24)
  const remHours = h - days * 24
  return `${days}天 ${remHours.toFixed(1)}小时（共 ${h.toFixed(1)}h）`
}

export function formatProTierLabel(tier?: ProTier | null): string {
  switch (tier) {
    case 'plus':
      return 'Plus'
    case 'pro100':
      return 'Pro100'
    case 'pro200':
      return 'Pro200'
    case 'pro500':
      return 'Pro500'
    default:
      return '其他'
  }
}

export function formatProTargetTierLabel(target?: ProTargetTier | null): string {
  if (target === 'pro500') return 'Pro500 ($500)'
  if (target === 'pro200') return 'Pro200 ($200)'
  return '-'
}

export function getProUpgradeStatusLabel(
  pu?: Pick<AccountProUpgradeInfo, 'status' | 'current_tier' | 'target_tier'> | ProUpgradeStatus | null
): string {
  if (!pu) return '不适用'
  const status = typeof pu === 'string' ? pu : pu.status
  const currentTier = typeof pu === 'string' ? null : pu.current_tier
  const targetTier = typeof pu === 'string' ? null : pu.target_tier
  switch (status) {
    case 'already_pro':
      return '已是 Pro500'
    case 'eligible':
      if (targetTier === 'pro500') return '可升级 Pro500'
      return currentTier === 'pro100' ? 'Pro100 可升 Pro200' : '可升级 Pro200'
    case 'tracking':
      if (targetTier === 'pro500') return 'Pro200 养号中'
      return currentTier === 'pro100' ? 'Pro100 养号中' : 'Plus 养号中'
    case 'blocked':
      if (targetTier === 'pro500') return 'Pro200 受阻'
      return currentTier === 'pro100' ? 'Pro100 受阻' : '养号受阻'
    default:
      return '不适用'
  }
}

export function formatProUpgradeTooltip(
  info?: AccountProUpgradeInfo | null,
  healthState?: AccountHealthState | string
): string {
  if (!info || info.status === 'not_applicable') return ''

  const overrideTag = info.tier_source === 'override' ? '（手动校准）' : ''
  const currentTierLabel = formatProTierLabel(info.current_tier)

  if (info.status === 'already_pro') {
    return [
      `当前档位：Pro500 ($500)${overrideTag}`,
      '该账号已是 ChatGPT Pro500 最高档位订阅，无需继续养号。'
    ].join('\n')
  }

  const targetTier: 'pro200' | 'pro500' = info.target_tier === 'pro500' ? 'pro500' : 'pro200'
  const targetShort = targetTier === 'pro500' ? 'Pro500' : 'Pro200'
  const targetDisplay = formatProTargetTierLabel(targetTier)
  const modeLabel =
    info.day_calc_mode === 'exact_hours'
      ? `精确满 ${info.required_days * 24} 小时`
      : '香港自然日 00:00 跨日'
  const tzLabel = info.timezone || 'Asia/Hong_Kong'
  const lines: string[] = []

  if (info.status === 'eligible') {
    lines.push(
      info.current_tier === 'pro100'
        ? `Pro100 升级资格：已达标（可升级 ${targetDisplay}）`
        : `Pro 升级资格：已达标（可升级 ${targetDisplay}）`
    )
  } else if (info.status === 'tracking') {
    lines.push(`${currentTierLabel} → ${targetShort} 养号追踪中（还差 ${info.remaining_days} 天达标）`)
  } else if (info.status === 'blocked') {
    lines.push(
      `${currentTierLabel} → ${targetShort} 养号受阻：当前处于「${getHealthMeta(healthState).label}」状态`
    )
  }

  lines.push(`档位阶梯：当前 ${currentTierLabel}${overrideTag} → 目标 ${targetDisplay}`)

  if (info.status === 'eligible' || info.status === 'tracking') {
    lines.push(
      `已干净：${info.clean_days}/${info.required_days} 天 · 净持续 ${formatProCleanDuration(info.clean_hours)}`
    )
    lines.push(
      `HKT 起始：${info.clean_since_hkt || info.baseline_at_hkt || '-'}${
        info.is_custom_baseline ? '（手动校准时间）' : ''
      }`
    )
    if (info.baseline_at_hkt && info.clean_since_hkt && info.clean_since_hkt !== info.baseline_at_hkt) {
      lines.push(`HKT 基准：${info.baseline_at_hkt}${info.is_custom_baseline ? '（手动校准）' : ''}`)
    }
    if (info.eligible_at_hkt || info.eligible_date_hkt) {
      lines.push(
        `${info.status === 'eligible' ? '达标时间' : '预计达标'} (HKT)：${
          info.eligible_at_hkt || info.eligible_date_hkt
        }`
      )
    }
  } else if (info.status === 'blocked') {
    if (info.baseline_at_hkt) {
      lines.push(`HKT 基准：${info.baseline_at_hkt}${info.is_custom_baseline ? '（手动校准）' : ''}`)
    }
    if (info.clean_since_hkt && info.clean_since_hkt !== info.baseline_at_hkt) {
      lines.push(`上次净起始 (HKT)：${info.clean_since_hkt}`)
    }
  }

  lines.push(`计算规则：${modeLabel} (${tzLabel})`)

  if (info.last_reset_reason) {
    lines.push(
      `上次重置：${info.last_reset_reason}${info.last_reset_at_hkt ? ` (${info.last_reset_at_hkt} HKT)` : ''}`
    )
  }

  if (info.has_503_warning || info.count_503 > 0) {
    lines.push(
      `503 预警：累计 ${info.count_503} 次${info.has_503_warning ? '（当前净周期内存在 503）' : ''}`
    )
  }

  return lines.join('\n')
}

export function getHealthMeta(state?: string) {
  return HEALTH_STATE_META[(state as AccountHealthState) || 'unknown'] || HEALTH_STATE_META.unknown
}

export function getPlatformMeta(platform?: string): { label: string; badgeClass: string } {
  const p = (platform || '').toLowerCase()
  if (p.includes('openai') || p.includes('codex')) {
    return {
      label: 'OpenAI',
      badgeClass: 'bg-emerald-50 text-emerald-700 border-emerald-200/70 dark:bg-emerald-950/50 dark:text-emerald-300 dark:border-emerald-800/60'
    }
  }
  if (p.includes('anthropic') || p.includes('claude')) {
    return {
      label: 'Anthropic',
      badgeClass: 'bg-amber-50 text-amber-700 border-amber-200/70 dark:bg-amber-950/50 dark:text-amber-300 dark:border-amber-800/60'
    }
  }
  if (p.includes('gemini') || p.includes('google')) {
    return {
      label: 'Gemini',
      badgeClass: 'bg-blue-50 text-blue-700 border-blue-200/70 dark:bg-blue-950/50 dark:text-blue-300 dark:border-blue-800/60'
    }
  }
  return {
    label: platform ? platform.toUpperCase() : 'Unknown',
    badgeClass: 'bg-slate-100 text-slate-700 border-slate-200 dark:bg-slate-800 dark:text-slate-300 dark:border-slate-700'
  }
}

export function formatAccountType(type?: string): string {
  const t = (type || '').toLowerCase()
  if (t === 'oauth' || t === 'oauth2') return 'OAuth'
  if (t === 'apikey' || t === 'api_key') return 'APIKey'
  if (t === 'session' || t === 'cookie') return 'Session'
  return type || '-'
}

export function formatPlanBadge(plan?: string | null): string {
  if (!plan) return ''
  const p = plan.trim().toLowerCase()
  if (p === 'plus') return 'Plus'
  if (
    p === 'prolite' ||
    p === 'pro_lite' ||
    p === 'pro-lite' ||
    p === 'pro100' ||
    p === 'pro_100' ||
    p === 'pro-100'
  ) {
    return 'Pro100'
  }
  if (
    p === 'pro200' ||
    p === 'pro_200' ||
    p === 'pro-200' ||
    p === 'pro_5x' ||
    p === 'pro-5x' ||
    p === 'pro5x' ||
    p === 'pro'
  ) {
    return 'Pro200'
  }
  if (
    p === 'promax' ||
    p === 'pro_max' ||
    p === 'pro-max' ||
    p === 'pro500' ||
    p === 'pro_500' ||
    p === 'pro-500' ||
    p === 'pro_20x' ||
    p === 'pro-20x' ||
    p === 'pro20x'
  ) {
    return 'Pro500'
  }
  if (p === 'team') return 'Team'
  if (p === 'max') return 'Max'
  if (p === 'free') return 'Free'
  return plan.charAt(0).toUpperCase() + plan.slice(1)
}

export function getPlanBadgeClass(plan?: string | null): string {
  const badge = formatPlanBadge(plan)
  if (badge === 'Pro100') {
    return 'border border-cyan-200/80 bg-cyan-50 text-cyan-700 dark:border-cyan-800/70 dark:bg-cyan-950/60 dark:text-cyan-300'
  }
  if (badge === 'Pro200') {
    return 'border border-indigo-200/80 bg-indigo-50 text-indigo-700 dark:border-indigo-800/70 dark:bg-indigo-950/60 dark:text-indigo-300'
  }
  if (badge === 'Pro500') {
    return 'border border-violet-300/80 bg-violet-100/90 text-violet-700 dark:border-violet-700/80 dark:bg-violet-950/65 dark:text-violet-200'
  }
  return 'bg-sky-50 text-sky-600 dark:bg-sky-950/60 dark:text-sky-300'
}

export function parseDate(iso?: string | null): Date | null {
  if (!iso) return null
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? null : d
}

export function formatTimeShort(iso?: string | null): string {
  const d = parseDate(iso)
  if (!d) return '--:--'
  return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
}

export function formatDateTime(iso?: string | null): string {
  const d = parseDate(iso)
  if (!d) return '-'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

export function formatRelativePast(iso?: string | null, nowMs = Date.now()): string {
  const d = parseDate(iso)
  if (!d) return '-'
  const diffSec = Math.max(0, Math.floor((nowMs - d.getTime()) / 1000))
  if (diffSec < 45) return '刚刚'
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)} 分钟前`
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)} 小时前`
  return `${Math.floor(diffSec / 86400)} 天前`
}

export function formatCountdownFuture(iso?: string | null, nowMs = Date.now()): string {
  const d = parseDate(iso)
  if (!d) return ''
  const diffSec = Math.floor((d.getTime() - nowMs) / 1000)
  if (diffSec <= 0) return '已到计划时间'
  if (diffSec < 60) return `下次 ${diffSec} 秒后`
  if (diffSec < 3600) {
    const m = Math.floor(diffSec / 60)
    const s = diffSec % 60
    return `下次 ${m} 分 ${s} 秒后`
  }
  if (diffSec < 86400) {
    const h = Math.floor(diffSec / 3600)
    const m = Math.floor((diffSec % 3600) / 60)
    return `下次 ${h} 时 ${m} 分后`
  }
  const days = Math.floor(diffSec / 86400)
  const h = Math.floor((diffSec % 86400) / 3600)
  return `下次 ${days} 天 ${h} 时后`
}

export function formatCooldownRemaining(iso?: string | null, nowMs = Date.now()): string {
  const d = parseDate(iso)
  if (!d) return ''
  const diffSec = Math.floor((d.getTime() - nowMs) / 1000)
  if (diffSec <= 0) return '待复测'
  const days = Math.floor(diffSec / 86400)
  const hours = Math.floor((diffSec % 86400) / 3600)
  const mins = Math.floor((diffSec % 3600) / 60)
  if (days > 0) return `剩 ${days}天 ${hours}h`
  if (hours > 0) return `剩 ${hours}h ${mins}m`
  return `剩 ${Math.max(1, mins)}m`
}

export function formatResetRemaining(iso?: string | null, nowMs = Date.now()): string {
  const d = parseDate(iso)
  if (!d) return ''
  const diffSec = Math.floor((d.getTime() - nowMs) / 1000)
  if (diffSec <= 0) return '即将重置'
  const days = Math.floor(diffSec / 86400)
  const hours = Math.floor((diffSec % 86400) / 3600)
  const mins = Math.floor((diffSec % 3600) / 60)
  if (days > 0) return `${days}天 ${hours}时`
  if (hours > 0) return `${hours}时 ${mins}分`
  return `${Math.max(1, mins)}分`
}

export function formatQuotaGuardRemaining(iso?: string | null, nowMs = Date.now()): string {
  const d = parseDate(iso)
  if (!d) return ''
  const diffSec = Math.floor((d.getTime() - nowMs) / 1000)
  if (diffSec <= 0) return '即将恢复'
  const days = Math.floor(diffSec / 86400)
  const hours = Math.floor((diffSec % 86400) / 3600)
  const mins = Math.floor((diffSec % 3600) / 60)
  if (days > 0) return `剩 ${days}天 ${hours}h`
  if (hours > 0) return `剩 ${hours}h ${mins}m`
  if (mins > 0) return `剩 ${mins}m`
  return `剩 ${Math.max(1, diffSec)}s`
}

export function formatQuotaGuardBadgeLabel(checker: AccountCheckerInfo, nowMs = Date.now()): string {
  const typeLabel =
    checker.quota_guard_type === '7d'
      ? '7d'
      : checker.quota_guard_type === '5h'
        ? '5h'
        : '额度'
  const rem = formatQuotaGuardRemaining(checker.quota_guard_resume_at, nowMs)
  return rem ? `${typeLabel} 休眠保护 · ${rem}` : `${typeLabel} 休眠保护`
}

export function formatQuotaGuardTooltip(checker: AccountCheckerInfo): string {
  const typeLabel =
    checker.quota_guard_type === '7d'
      ? '7d 窗口'
      : checker.quota_guard_type === '5h'
        ? '5h 窗口'
        : '额度软上限'
  const lines: string[] = [`额度软上限休眠保护（${typeLabel}）`]
  if (checker.quota_guard_triggered_percent != null) {
    lines.push(`触发水位：${checker.quota_guard_triggered_percent}%`)
  }
  if (checker.quota_guard_reason) {
    lines.push(`触发原因：${checker.quota_guard_reason}`)
  }
  if (checker.quota_guard_paused_at) {
    lines.push(`暂停时间：${formatDateTime(checker.quota_guard_paused_at)}`)
  }
  if (checker.quota_guard_resume_at) {
    lines.push(`预计自动恢复：${formatDateTime(checker.quota_guard_resume_at)}`)
  }
  lines.push('可在「设置」中点击「立即解除额度休眠」或手动打开调度开关提前放行')
  return lines.join('\n')
}

export function formatIsolationProxyTooltip(checker: AccountCheckerInfo): string {
  const pidLabel = checker.original_proxy_id != null ? `#${checker.original_proxy_id}` : '#无'
  return `防连坐已自动切至隔离代理，原代理 PID=${pidLabel}，恢复后自动切回`
}

export function formatPassiveSignalTooltip(checker: AccountCheckerInfo): string {
  const status = checker.last_passive_signal_status === 'degraded' ? '命中降智信号' : '正常'
  const lines: string[] = [`Codex 被动降智观测：${status}`]
  if ((checker.passive_degraded_streak || 0) > 0) {
    lines.push(`连续命中次数：${checker.passive_degraded_streak}`)
  }
  if (checker.last_passive_signal_model) {
    lines.push(`观测模型：${checker.last_passive_signal_model}`)
  }
  if (checker.last_passive_signal_source) {
    const srcLabel =
      checker.last_passive_signal_source === 'gateway'
        ? '生产网关推送'
        : checker.last_passive_signal_source === 'keepalive'
          ? '隔离期保活'
          : '主动探测'
    lines.push(`信号来源：${srcLabel}`)
  }
  if (checker.last_passive_signal_detail || checker.last_passive_signal_reason) {
    lines.push(`详情：${checker.last_passive_signal_detail || checker.last_passive_signal_reason}`)
  }
  if (checker.last_passive_signal_at) {
    lines.push(`观测时间：${formatDateTime(checker.last_passive_signal_at)}`)
  }
  return lines.join('\n')
}

export function formatKeepaliveTooltip(checker: AccountCheckerInfo): string {
  const lines: string[] = [
    `隔离期保活养号（今日 ${checker.keepalive_daily_count || 0} 次 · 累计 ${checker.keepalive_total_count || 0} 次）`
  ]
  if (checker.keepalive_last_status) {
    const stMap: Record<string, string> = {
      ok: '正常完成',
      skipped_high_usage: '高用量/限流跳过',
      rate_limited: '遇 429 限流（未延冷却）',
      error: '临时异常（未延冷却）'
    }
    lines.push(`最近状态：${stMap[checker.keepalive_last_status] || checker.keepalive_last_status}`)
  }
  if (checker.last_keepalive_at) {
    lines.push(`最近保活：${formatDateTime(checker.last_keepalive_at)}`)
  }
  if (checker.next_keepalive_at) {
    lines.push(`下次保活：${formatDateTime(checker.next_keepalive_at)}`)
  }
  if ((checker.keepalive_history_count || 0) > 0) {
    lines.push(`多轮会话上下文：${checker.keepalive_history_count} 条消息`)
  }
  if (checker.keepalive_last_error) {
    lines.push(`最近说明：${checker.keepalive_last_error}`)
  }
  return lines.join('\n')
}

export function formatExpiryCountdown(iso?: string | null, nowMs = Date.now()): { text: string; urgent: boolean } | null {
  const d = parseDate(iso)
  if (!d) return null
  const diffDays = Math.ceil((d.getTime() - nowMs) / 86400000)
  if (diffDays <= 0) return { text: '已到期', urgent: true }
  return { text: `${diffDays} 天后到期`, urgent: diffDays <= 7 }
}

export function formatCompactDuration(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds || 0))
  if (s < 60) return `${Math.max(1, s)} 秒`
  if (s < 3600) return `${Math.floor(s / 60)} 分钟`
  if (s < 86400) return `${Math.floor(s / 3600)} 小时`
  return `${Math.floor(s / 86400)} 天`
}

export function formatTimelineSegment(seg: StateTimelineSegment): { label: string; colorClass: string } {
  const dur = formatCompactDuration(seg.duration_seconds)
  const st = (seg.state || '').toLowerCase()
  if (st === 'normal') {
    return { label: `正常 ${dur}`, colorClass: 'text-emerald-600 dark:text-emerald-400' }
  }
  if (st === 'degraded' || st === 'manual_hold') {
    return { label: `降智 ${dur}`, colorClass: 'text-red-500 dark:text-red-400' }
  }
  if (st === 'upstream_503') {
    return { label: `上游 503 ${dur}`, colorClass: 'text-orange-600 dark:text-orange-400' }
  }
  if (st === 'minor_degraded') {
    return { label: `微降智 ${dur}`, colorClass: 'text-amber-600 dark:text-amber-400' }
  }
  if (st === 'quarantined') {
    return { label: `隔离 ${dur}`, colorClass: 'text-amber-600 dark:text-amber-400' }
  }
  if (st === 'recovering') {
    return { label: `复测 ${dur}`, colorClass: 'text-amber-500 dark:text-amber-400' }
  }
  if (st === 'rate_limited') {
    return { label: `限流 ${dur}`, colorClass: 'text-amber-500 dark:text-amber-400' }
  }
  if (st === 'error') {
    return { label: `异常 ${dur}`, colorClass: 'text-slate-500 dark:text-slate-400' }
  }
  return { label: `${seg.state || '未知'} ${dur}`, colorClass: 'text-slate-500 dark:text-slate-400' }
}

export function formatCompactTokens(tokens?: number | null): string {
  if (tokens == null || tokens <= 0) return '0'
  if (tokens >= 1_000_000) return `${(tokens / 1_000_000).toFixed(1)}M`
  if (tokens >= 1_000) return `${(tokens / 1_000).toFixed(1)}K`
  return String(tokens)
}

export function formatCostUsd(cost?: number | null): string {
  if (cost == null || Number.isNaN(cost)) return '$0.00'
  return `$${cost.toFixed(2)}`
}
