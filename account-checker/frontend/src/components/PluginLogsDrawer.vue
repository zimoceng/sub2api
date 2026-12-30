<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ChevronDown, ChevronRight, FileText, Loader2, RefreshCw, X } from 'lucide-vue-next'
import type { PluginLogEntry } from '@/types'
import { api } from '@/api'
import { formatDateTime } from '@/utils/format'

const props = defineProps<{
  open: boolean
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const level = ref('')
const category = ref('')
const keyword = ref('')
const loading = ref(false)
const errorMsg = ref('')
const logs = ref<PluginLogEntry[]>([])
const expanded = ref<Record<string, boolean>>({})

async function loadLogs() {
  loading.value = true
  errorMsg.value = ''
  try {
    logs.value = await api.getLogs({
      limit: 200,
      level: level.value || undefined,
      category: category.value || undefined
    })
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : '加载插件日志失败'
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) loadLogs()
  }
)

const categories = computed(() => {
  const set = new Set<string>([
    'probe',
    'passive_degraded',
    'keepalive',
    'quota_guard',
    'quarantine',
    'recovery',
    'upstream_503',
    'proxy_isolation',
    'scheduler',
    'settings',
    'auth',
    'system'
  ])
  for (const log of logs.value) {
    if (log.category) set.add(log.category)
  }
  return Array.from(set)
})

const filteredLogs = computed(() => {
  const q = keyword.value.trim().toLowerCase()
  if (!q) return logs.value
  return logs.value.filter(
    (l) =>
      (l.message || '').toLowerCase().includes(q) ||
      (l.account_name || '').toLowerCase().includes(q) ||
      (l.category || '').toLowerCase().includes(q) ||
      String(l.account_id || '').includes(q)
  )
})

function levelBadgeClass(lvl: string): string {
  const u = (lvl || '').toUpperCase()
  if (u === 'ERROR') return 'bg-red-100 text-red-700 dark:bg-red-950/70 dark:text-red-300'
  if (u === 'WARN' || u === 'WARNING') return 'bg-amber-100 text-amber-700 dark:bg-amber-950/70 dark:text-amber-300'
  return 'bg-emerald-50 text-emerald-700 dark:bg-emerald-950/60 dark:text-emerald-300'
}

function toggleDetail(id: string | number) {
  const k = String(id)
  expanded.value[k] = !expanded.value[k]
}

function formatDetails(details: unknown): string {
  if (details == null) return ''
  if (typeof details === 'string') return details
  try {
    return JSON.stringify(details, null, 2)
  } catch {
    return String(details)
  }
}
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open"
        class="fixed inset-0 z-50 flex justify-end bg-slate-900/40 dark:bg-black/65 backdrop-blur-[1px]"
        @click.self="emit('close')"
      >
        <div class="flex flex-col w-full max-w-2xl h-full bg-white dark:bg-slate-900 shadow-2xl border-l border-slate-200 dark:border-slate-800">
          <!-- Header -->
          <div class="flex items-center justify-between gap-3 px-5 py-4 border-b border-slate-200/80 dark:border-slate-800">
            <div class="flex items-center gap-2.5">
              <div class="w-8 h-8 rounded-lg bg-emerald-50 dark:bg-emerald-950/50 text-emerald-600 dark:text-emerald-400 flex items-center justify-center">
                <FileText class="w-4 h-4" />
              </div>
              <div>
                <h3 class="text-sm font-bold text-slate-900 dark:text-white">插件系统与审计日志</h3>
                <p class="text-[11px] text-slate-400">记录自动调度、降智隔离、5 天复测恢复与关键变更审计</p>
              </div>
            </div>
            <div class="flex items-center gap-1.5">
              <button type="button" class="btn-outline py-1.5" :disabled="loading" @click="loadLogs">
                <RefreshCw class="w-3.5 h-3.5" :class="{ 'animate-spin': loading }" />
                刷新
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

          <!-- Filters -->
          <div class="flex flex-wrap items-center gap-2 px-5 py-3 border-b border-slate-100 dark:border-slate-800 bg-slate-50/50 dark:bg-slate-900/70">
            <select v-model="level" class="select-base" @change="loadLogs">
              <option value="">全部级别</option>
              <option value="INFO">INFO</option>
              <option value="WARNING">WARNING</option>
              <option value="ERROR">ERROR</option>
            </select>
            <select v-model="category" class="select-base" @change="loadLogs">
              <option value="">全部类别</option>
              <option v-for="c in categories" :key="c" :value="c">{{ c }}</option>
            </select>
            <input
              v-model="keyword"
              type="text"
              class="input-base flex-1 min-w-[140px]"
              placeholder="搜索日志关键词 / 账号..."
            />
          </div>

          <!-- Log list -->
          <div class="flex-1 overflow-y-auto p-4 space-y-2">
            <div v-if="loading && logs.length === 0" class="flex flex-col items-center justify-center py-16 gap-2 text-xs text-slate-400">
              <Loader2 class="w-5 h-5 animate-spin text-emerald-500" />
              正在加载日志...
            </div>

            <div
              v-else-if="errorMsg"
              class="rounded-xl border border-red-200 dark:border-red-800 bg-red-50 dark:bg-red-950/40 p-4 text-xs text-red-600 dark:text-red-300"
            >
              {{ errorMsg }}
            </div>

            <div
              v-else-if="filteredLogs.length === 0"
              class="rounded-xl border border-dashed border-slate-200 dark:border-slate-700 py-14 text-center text-xs text-slate-400"
            >
              暂无匹配的插件日志
            </div>

            <div
              v-for="log in filteredLogs"
              :key="String(log.id)"
              class="rounded-xl border border-slate-200/80 dark:border-slate-800 bg-white dark:bg-slate-800/40 px-3.5 py-2.5 text-xs"
            >
              <div class="flex items-start justify-between gap-2">
                <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                  <span class="rounded px-1.5 py-0.5 text-[10px] font-bold font-mono" :class="levelBadgeClass(log.level)">
                    {{ (log.level || 'INFO').toUpperCase() }}
                  </span>
                  <span class="rounded bg-slate-100 dark:bg-slate-800 text-slate-600 dark:text-slate-300 px-1.5 py-0.5 text-[10px] font-mono">
                    {{ log.category || 'system' }}
                  </span>
                  <span v-if="log.account_name || log.account_id" class="text-[11px] font-medium text-emerald-600 dark:text-emerald-400">
                    {{ log.account_name || `#${log.account_id}` }}
                  </span>
                </div>
                <span class="text-[10.5px] font-mono text-slate-400 tabular-nums shrink-0">
                  {{ formatDateTime(log.created_at) }}
                </span>
              </div>

              <div class="mt-1.5 text-slate-700 dark:text-slate-200 leading-relaxed break-words">
                {{ log.message }}
              </div>

              <div v-if="log.details" class="mt-1.5">
                <button
                  type="button"
                  class="inline-flex items-center gap-1 text-[11px] text-slate-400 hover:text-emerald-600 dark:hover:text-emerald-400"
                  @click="toggleDetail(log.id)"
                >
                  <ChevronDown v-if="expanded[String(log.id)]" class="w-3 h-3" />
                  <ChevronRight v-else class="w-3 h-3" />
                  详情 JSON
                </button>
                <pre
                  v-if="expanded[String(log.id)]"
                  class="mt-1.5 max-h-48 overflow-auto rounded-lg bg-slate-900 text-slate-100 p-2.5 text-[10.5px] font-mono whitespace-pre-wrap break-all"
                >{{ formatDetails(log.details) }}</pre>
              </div>
            </div>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
