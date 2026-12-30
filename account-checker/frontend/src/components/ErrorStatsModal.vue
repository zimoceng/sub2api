<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Activity, Loader2, RefreshCw, X } from 'lucide-vue-next'
import type { NormalizedErrorStats } from '@/types'
import { api } from '@/api'
import { formatDateTime } from '@/utils/format'

const props = defineProps<{
  open: boolean
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const hours = ref<number>(24)
const loading = ref(false)
const errorMsg = ref('')
const stats = ref<NormalizedErrorStats | null>(null)

const ranges = [
  { label: '最近 24 小时', hours: 24 },
  { label: '最近 7 天', hours: 168 },
  { label: '最近 30 天', hours: 720 }
]

async function fetchStats() {
  loading.value = true
  errorMsg.value = ''
  try {
    stats.value = await api.getErrorStats(hours.value)
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '加载错误统计失败'
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) fetchStats()
  }
)

function selectRange(h: number) {
  hours.value = h
  fetchStats()
}

const maxBucketTotal = computed(() => {
  const buckets = stats.value?.buckets || []
  let m = 1
  for (const b of buckets) {
    if (b.total > m) m = b.total
  }
  return m
})
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open"
        class="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/45 dark:bg-black/70 backdrop-blur-[2px] p-3 sm:p-5"
        @click.self="emit('close')"
      >
        <div class="flex flex-col w-full max-w-4xl max-h-[86vh] rounded-2xl border border-slate-200 dark:border-slate-700 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
          <!-- Header -->
          <div class="flex flex-wrap items-center justify-between gap-3 px-6 py-4 border-b border-slate-200/80 dark:border-slate-800">
            <div class="flex items-center gap-2.5">
              <div class="w-8 h-8 rounded-lg bg-orange-50 dark:bg-orange-950/50 text-orange-500 flex items-center justify-center">
                <Activity class="w-4 h-4" />
              </div>
              <div>
                <h2 class="text-base font-bold text-slate-900 dark:text-white">503 / 异常错误统计</h2>
                <p class="text-[11px] text-slate-400">监控探测过程中出现的上游 503、限流 429、鉴权失败与网络超时</p>
              </div>
            </div>

            <div class="flex items-center gap-2">
              <div class="inline-flex rounded-lg bg-slate-100 dark:bg-slate-800 p-0.5">
                <button
                  v-for="r in ranges"
                  :key="r.hours"
                  type="button"
                  class="rounded-md px-2.5 py-1 text-xs font-medium transition-colors"
                  :class="
                    hours === r.hours
                      ? 'bg-white dark:bg-slate-700 text-emerald-600 dark:text-emerald-300 shadow-sm'
                      : 'text-slate-500 dark:text-slate-400 hover:text-slate-800 dark:hover:text-slate-200'
                  "
                  @click="selectRange(r.hours)"
                >
                  {{ r.label }}
                </button>
              </div>
              <button type="button" class="btn-outline p-1.5" :disabled="loading" @click="fetchStats">
                <RefreshCw class="w-3.5 h-3.5" :class="{ 'animate-spin': loading }" />
              </button>
              <button
                type="button"
                class="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800"
                @click="emit('close')"
              >
                <X class="w-4 h-4" />
              </button>
            </div>
          </div>

          <!-- Content -->
          <div class="flex-1 overflow-y-auto p-6 space-y-5">
            <div v-if="loading && !stats" class="flex flex-col items-center justify-center py-16 gap-2 text-xs text-slate-400">
              <Loader2 class="w-5 h-5 animate-spin text-emerald-500" />
              正在聚合统计数据...
            </div>

            <div
              v-else-if="errorMsg"
              class="rounded-xl border border-red-200 dark:border-red-800 bg-red-50 dark:bg-red-950/40 p-4 text-xs text-red-600 dark:text-red-300"
            >
              {{ errorMsg }}
            </div>

            <template v-else-if="stats">
              <!-- Summary KPI cards -->
              <div class="grid grid-cols-2 sm:grid-cols-4 gap-3">
                <div class="rounded-xl border border-orange-200/80 dark:border-orange-900/60 bg-orange-50/50 dark:bg-orange-950/25 p-3.5">
                  <div class="text-[11px] font-medium text-orange-600 dark:text-orange-400">上游 503 服务不可用</div>
                  <div class="mt-1.5 text-2xl font-bold text-orange-600 dark:text-orange-300 tabular-nums">
                    {{ stats.summary.count_503 }}
                  </div>
                </div>
                <div class="rounded-xl border border-amber-200/70 dark:border-amber-900/60 bg-amber-50/40 dark:bg-amber-950/20 p-3.5">
                  <div class="text-[11px] font-medium text-amber-600 dark:text-amber-400">HTTP 429 触发限流</div>
                  <div class="mt-1.5 text-2xl font-bold text-amber-700 dark:text-amber-300 tabular-nums">
                    {{ stats.summary.count_429 }}
                  </div>
                </div>
                <div class="rounded-xl border border-purple-200/70 dark:border-purple-900/60 bg-purple-50/40 dark:bg-purple-950/20 p-3.5">
                  <div class="text-[11px] font-medium text-purple-600 dark:text-purple-400">401 / 403 鉴权失败</div>
                  <div class="mt-1.5 text-2xl font-bold text-purple-700 dark:text-purple-300 tabular-nums">
                    {{ stats.summary.count_auth }}
                  </div>
                </div>
                <div class="rounded-xl border border-slate-200/90 dark:border-slate-700 bg-slate-50/60 dark:bg-slate-800/60 p-3.5">
                  <div class="text-[11px] font-medium text-slate-600 dark:text-slate-400">超时 / 网络错误</div>
                  <div class="mt-1.5 text-2xl font-bold text-slate-800 dark:text-slate-100 tabular-nums">
                    {{ stats.summary.count_timeout }}
                  </div>
                </div>
              </div>

              <!-- Trend Bar Chart -->
              <div class="rounded-xl border border-slate-200/80 dark:border-slate-800 bg-slate-50/40 dark:bg-slate-800/30 p-4">
                <div class="flex items-center justify-between mb-3">
                  <span class="text-xs font-bold text-slate-700 dark:text-slate-200">异常趋势分布</span>
                  <div class="flex items-center gap-3 text-[11px] text-slate-500">
                    <span class="inline-flex items-center gap-1"><i class="w-2 h-2 rounded-sm bg-[#f97316] inline-block" /> 上游 503</span>
                    <span class="inline-flex items-center gap-1"><i class="w-2 h-2 rounded-sm bg-amber-400 inline-block" /> 429</span>
                    <span class="inline-flex items-center gap-1"><i class="w-2 h-2 rounded-sm bg-slate-400 inline-block" /> 其它</span>
                  </div>
                </div>

                <div v-if="stats.buckets.length === 0" class="py-8 text-center text-xs text-slate-400">
                  该时间范围内无异常趋势数据
                </div>
                <div v-else class="flex items-end gap-1 h-32 pt-2 overflow-x-auto">
                  <div
                    v-for="(b, idx) in stats.buckets"
                    :key="idx"
                    class="flex-1 min-w-[14px] h-full flex flex-col justify-end items-center group relative"
                    :title="`${b.label}\n总计: ${b.total} (503: ${b.count_503}, 429: ${b.count_429}, 其它: ${b.count_other})`"
                  >
                    <div
                      class="w-full max-w-[20px] flex flex-col justify-end rounded-t overflow-hidden transition-opacity group-hover:opacity-85"
                      :style="{ height: `${Math.max(b.total > 0 ? 6 : 2, Math.round((b.total / maxBucketTotal) * 100))}%` }"
                    >
                      <div
                        v-if="b.count_other > 0"
                        class="bg-slate-400 w-full"
                        :style="{ flexGrow: b.count_other }"
                      />
                      <div
                        v-if="b.count_429 > 0"
                        class="bg-amber-400 w-full"
                        :style="{ flexGrow: b.count_429 }"
                      />
                      <div
                        v-if="b.count_503 > 0"
                        class="bg-[#f97316] w-full"
                        :style="{ flexGrow: b.count_503 }"
                      />
                      <div v-if="b.total === 0" class="bg-slate-200/80 dark:bg-slate-700/60 w-full h-full" />
                    </div>
                    <span
                      v-if="stats.buckets.length <= 16 || idx % Math.ceil(stats.buckets.length / 10) === 0"
                      class="mt-1 text-[9.5px] text-slate-400 truncate max-w-[44px] tabular-nums"
                    >
                      {{ b.label.slice(-5) }}
                    </span>
                  </div>
                </div>
              </div>

              <!-- Per-account leaderboard -->
              <div>
                <h3 class="text-xs font-bold text-slate-700 dark:text-slate-200 mb-2">按账号异常排行</h3>
                <div class="overflow-x-auto rounded-xl border border-slate-200/80 dark:border-slate-800">
                  <table class="w-full text-left text-xs">
                    <thead class="bg-slate-50 dark:bg-slate-800/80 text-[11px] font-semibold text-slate-500 dark:text-slate-400">
                      <tr>
                        <th class="px-3.5 py-2">账号</th>
                        <th class="px-3 py-2 text-right">总异常</th>
                        <th class="px-3 py-2 text-right text-orange-500">上游 503</th>
                        <th class="px-3 py-2 text-right text-amber-500">429</th>
                        <th class="px-3 py-2 text-right text-purple-500">401/403</th>
                        <th class="px-3 py-2 text-right">超时</th>
                        <th class="px-3.5 py-2 text-right">最近发生</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-slate-100 dark:divide-slate-800">
                      <tr v-if="stats.by_account.length === 0">
                        <td colspan="7" class="py-6 text-center text-slate-400">暂无账号错误记录</td>
                      </tr>
                      <tr
                        v-for="row in stats.by_account"
                        :key="row.account_id"
                        class="hover:bg-slate-50/70 dark:hover:bg-slate-800/40 tabular-nums"
                      >
                        <td class="px-3.5 py-2 font-medium text-slate-800 dark:text-slate-100">
                          <span class="font-mono text-slate-400 mr-1.5">#{{ row.account_id }}</span>
                          {{ row.account_name }}
                        </td>
                        <td class="px-3 py-2 text-right font-bold">{{ row.total }}</td>
                        <td class="px-3 py-2 text-right font-semibold text-orange-600 dark:text-orange-400">{{ row.count_503 }}</td>
                        <td class="px-3 py-2 text-right text-amber-600 dark:text-amber-400">{{ row.count_429 }}</td>
                        <td class="px-3 py-2 text-right text-purple-600 dark:text-purple-400">{{ row.count_auth }}</td>
                        <td class="px-3 py-2 text-right text-slate-500">{{ row.count_timeout }}</td>
                        <td class="px-3.5 py-2 text-right text-[11px] text-slate-400">
                          {{ formatDateTime(row.last_error_at) }}
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </div>

              <!-- Recent error entries -->
              <div>
                <h3 class="text-xs font-bold text-slate-700 dark:text-slate-200 mb-2">最近错误明细</h3>
                <div class="space-y-1.5 max-h-56 overflow-y-auto pr-1">
                  <div
                    v-if="stats.recent.length === 0"
                    class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 py-6 text-center text-xs text-slate-400"
                  >
                    暂无近期错误明细
                  </div>
                  <div
                    v-for="item in stats.recent"
                    :key="String(item.id)"
                    class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-slate-200/70 dark:border-slate-800 bg-slate-50/40 dark:bg-slate-800/40 px-3 py-2 text-[11.5px]"
                  >
                    <div class="flex items-center gap-2 min-w-0 flex-1">
                      <span
                        class="rounded px-1.5 py-0.5 text-[10px] font-bold shrink-0"
                        :class="
                          item.status === 'upstream_503' || item.http_status === 503
                            ? 'bg-[#f97316] text-white'
                            : item.status === 'rate_limited' || item.http_status === 429
                              ? 'bg-amber-100 text-amber-700 dark:bg-amber-950 dark:text-amber-300 font-mono'
                              : 'bg-slate-200 text-slate-700 dark:bg-slate-700 dark:text-slate-200 font-mono'
                        "
                      >
                        {{
                          item.status === 'upstream_503' || item.http_status === 503
                            ? '上游 503'
                            : item.http_status
                              ? `HTTP ${item.http_status}`
                              : item.status || 'ERR'
                        }}
                      </span>
                      <span class="font-medium text-slate-800 dark:text-slate-100 shrink-0">
                        {{ item.account_name || (item.account_id ? `#${item.account_id}` : '-') }}
                      </span>
                      <span v-if="item.question_name" class="text-slate-400 shrink-0">[{{ item.question_name }}]</span>
                      <span class="text-slate-500 dark:text-slate-400 truncate">{{ item.reason || '-' }}</span>
                    </div>
                    <span class="text-[10.5px] font-mono text-slate-400 tabular-nums shrink-0">
                      {{ formatDateTime(item.created_at) }}
                    </span>
                  </div>
                </div>
              </div>
            </template>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
