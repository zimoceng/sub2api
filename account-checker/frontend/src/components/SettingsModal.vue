<script setup lang="ts">
import { ref, watch } from 'vue'
import { Loader2, X } from 'lucide-vue-next'
import type {
  DashboardAccount,
  DashboardGroup,
  PluginSettings,
  ProxyItem,
  SettingsTabId
} from '@/types'
import { api } from '@/api'
import { useToast } from '@/composables/useToast'
import TabChannelPolicy from './settings/TabChannelPolicy.vue'
import TabStrategies from './settings/TabStrategies.vue'
import TabQuestions from './settings/TabQuestions.vue'
import TabUpstream503 from './settings/TabUpstream503.vue'
import TabQuotaGuard from './settings/TabQuotaGuard.vue'
import TabPassiveKeepalive from './settings/TabPassiveKeepalive.vue'
import TabProUpgrade from './settings/TabProUpgrade.vue'
import TabManualTest from './settings/TabManualTest.vue'
import TabNaming from './settings/TabNaming.vue'
import TabBatchSettings from './settings/TabBatchSettings.vue'
import TabRequestConfig from './settings/TabRequestConfig.vue'
import TabAutoSchedule from './settings/TabAutoSchedule.vue'

const props = defineProps<{
  open: boolean
  initialTab?: SettingsTabId
  accounts: DashboardAccount[]
  groups: DashboardGroup[]
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'saved'): void
}>()

const toast = useToast()

const tabs: { id: SettingsTabId; label: string }[] = [
  { id: 'channel', label: '通道策略' },
  { id: 'strategies', label: '策略库' },
  { id: 'questions', label: '题库' },
  { id: 'upstream_503', label: '503 / 隔离代理' },
  { id: 'quota_guard', label: '额度保护' },
  { id: 'passive_keepalive', label: '被动降智 / 保活' },
  { id: 'pro_upgrade', label: 'Pro 养号' },
  { id: 'manual_test', label: '手动测试' },
  { id: 'naming', label: '统一命名' },
  { id: 'batch', label: '批量设置' },
  { id: 'request', label: '请求内容' },
  { id: 'schedule', label: '自动调度' }
]

const activeTab = ref<SettingsTabId>('questions')
const loading = ref(false)
const saving = ref(false)
const draft = ref<PluginSettings | null>(null)
const loadError = ref('')
const proxies = ref<ProxyItem[]>([])
const proxiesLoading = ref(false)

async function loadProxies() {
  proxiesLoading.value = true
  try {
    proxies.value = await api.getProxies()
  } catch {
    proxies.value = []
  } finally {
    proxiesLoading.value = false
  }
}

async function loadSettings() {
  loading.value = true
  loadError.value = ''
  try {
    const res = await api.getSettings()
    // Ensure questions sorted by sort_order
    res.questions = [...(res.questions || [])].sort((a, b) => (a.sort_order ?? 0) - (b.sort_order ?? 0))
    draft.value = res
  } catch (err) {
    loadError.value = err instanceof Error ? err.message : '加载检测设置失败'
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (isOpen) => {
    if (isOpen) {
      activeTab.value = props.initialTab || 'questions'
      loadSettings()
      loadProxies()
    }
  },
  { immediate: true }
)

watch(
  () => props.initialTab,
  (tab) => {
    if (props.open && tab) {
      activeTab.value = tab
    }
  }
)

async function handleSave() {
  if (!draft.value) return
  saving.value = true
  try {
    const payload: Partial<PluginSettings> = {
      channel_policies: draft.value.channel_policies,
      strategies: draft.value.strategies,
      questions: draft.value.questions.map((q, i) => ({ ...q, sort_order: i })),
      naming: draft.value.naming,
      upstream_503: draft.value.upstream_503,
      pro_upgrade: draft.value.pro_upgrade,
      isolation_proxy: draft.value.isolation_proxy,
      quota_guard: draft.value.quota_guard,
      passive_degraded: draft.value.passive_degraded,
      quarantine_keepalive: draft.value.quarantine_keepalive,
      request_config: draft.value.request_config,
      auto_schedule: draft.value.auto_schedule
    }
    await api.saveSettings(payload)
    toast.success('检测设置已保存', '调度计划与规则已立即更新')
    emit('saved')
    emit('close')
  } catch (err) {
    toast.error('保存设置失败', err instanceof Error ? err.message : undefined)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <Teleport to="body">
    <Transition name="fade">
      <div
        v-if="open"
        class="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/45 dark:bg-black/70 backdrop-blur-[2px] p-3 sm:p-5"
        @click.self="emit('close')"
      >
        <div
          class="flex flex-col w-full max-w-[900px] max-h-[88vh] rounded-2xl border border-slate-200/80 dark:border-slate-700/80 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden"
        >
          <!-- Modal Header (Screenshot 2 faithful) -->
          <div class="flex items-start justify-between gap-4 px-6 pt-6 pb-3">
            <div>
              <h2 class="text-lg font-bold text-slate-900 dark:text-white tracking-tight">检测设置</h2>
              <p class="text-xs text-slate-500 dark:text-slate-400 mt-1">
                通道选策略，账号默认跟随通道。
              </p>
            </div>
            <button
              type="button"
              class="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-slate-800 transition-colors"
              @click="emit('close')"
            >
              <X class="w-4 h-4" />
            </button>
          </div>

          <!-- 12 Horizontal Tabs -->
          <div class="px-6 border-b border-slate-200/80 dark:border-slate-800 overflow-x-auto">
            <nav class="flex items-center gap-4 min-w-max" aria-label="检测设置标签页">
              <button
                v-for="tab in tabs"
                :key="tab.id"
                type="button"
                class="relative py-2.5 text-[13px] transition-colors whitespace-nowrap"
                :class="
                  activeTab === tab.id
                    ? 'font-semibold text-emerald-600 dark:text-emerald-400'
                    : 'font-medium text-slate-500 dark:text-slate-400 hover:text-slate-800 dark:hover:text-slate-200'
                "
                @click="activeTab = tab.id"
              >
                {{ tab.label }}
                <span
                  v-if="activeTab === tab.id"
                  class="absolute left-0 right-0 bottom-0 h-[2px] rounded-full bg-emerald-500"
                />
              </button>
            </nav>
          </div>

          <!-- Scrollable Content -->
          <div class="flex-1 overflow-y-auto px-6 py-5">
            <div v-if="loading" class="flex flex-col items-center justify-center py-16 gap-2 text-xs text-slate-400">
              <Loader2 class="w-5 h-5 animate-spin text-emerald-500" />
              正在加载配置...
            </div>

            <div
              v-else-if="loadError"
              class="rounded-xl border border-red-200 dark:border-red-800 bg-red-50 dark:bg-red-950/40 p-4 text-xs text-red-600 dark:text-red-300 flex items-center justify-between"
            >
              <span>{{ loadError }}</span>
              <button type="button" class="btn-outline" @click="loadSettings">重试</button>
            </div>

            <template v-else-if="draft">
              <TabChannelPolicy
                v-if="activeTab === 'channel'"
                v-model:policies="draft.channel_policies"
                :strategies="draft.strategies"
              />
              <TabStrategies
                v-else-if="activeTab === 'strategies'"
                v-model:strategies="draft.strategies"
                :questions="draft.questions"
              />
              <TabQuestions
                v-else-if="activeTab === 'questions'"
                v-model:questions="draft.questions"
              />
              <TabUpstream503
                v-else-if="activeTab === 'upstream_503'"
                v-model:config="draft.upstream_503"
                v-model:isolation-proxy="draft.isolation_proxy"
                :proxies="proxies"
                :proxies-loading="proxiesLoading"
                :questions="draft.questions"
                :naming="draft.naming"
              />
              <TabQuotaGuard
                v-else-if="activeTab === 'quota_guard'"
                v-model:config="draft.quota_guard"
              />
              <TabPassiveKeepalive
                v-else-if="activeTab === 'passive_keepalive'"
                v-model:passive-config="draft.passive_degraded"
                v-model:keepalive-config="draft.quarantine_keepalive"
              />
              <TabProUpgrade
                v-else-if="activeTab === 'pro_upgrade'"
                v-model:config="draft.pro_upgrade"
              />
              <TabManualTest
                v-else-if="activeTab === 'manual_test'"
                :accounts="accounts"
                :questions="draft.questions"
              />
              <TabNaming
                v-else-if="activeTab === 'naming'"
                v-model:naming="draft.naming"
                :groups="groups"
              />
              <TabBatchSettings
                v-else-if="activeTab === 'batch'"
                :accounts="accounts"
                :groups="groups"
                :strategies="draft.strategies"
                @changed="emit('saved')"
              />
              <TabRequestConfig
                v-else-if="activeTab === 'request'"
                v-model:config="draft.request_config"
                :admin-key-set="draft.sub2api_admin_key_set"
                @admin-key-updated="loadSettings"
              />
              <TabAutoSchedule
                v-else-if="activeTab === 'schedule'"
                v-model:schedule="draft.auto_schedule"
              />
            </template>
          </div>

          <!-- Modal Footer (Screenshot 2 faithful) -->
          <div class="flex items-center justify-between gap-4 px-6 py-3.5 border-t border-slate-200/80 dark:border-slate-800 bg-slate-50/60 dark:bg-slate-900/90">
            <span class="text-xs text-slate-400">修改仅在保存后生效</span>
            <div class="flex items-center gap-2.5">
              <button type="button" class="btn-outline px-4 py-2 text-xs" @click="emit('close')">
                取消
              </button>
              <button
                type="button"
                class="btn-primary px-5 py-2 text-xs"
                :disabled="saving || loading || !draft"
                @click="handleSave"
              >
                <Loader2 v-if="saving" class="w-3.5 h-3.5 animate-spin" />
                {{ saving ? '保存中...' : '保存并完成' }}
              </button>
            </div>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
