<script setup lang="ts">
import { ref } from 'vue'
import { AlertTriangle, CheckCircle2, KeyRound, Loader2 } from 'lucide-vue-next'
import type { RequestConfig } from '@/types'
import { api } from '@/api'
import { useToast } from '@/composables/useToast'

const props = defineProps<{
  config: RequestConfig
  adminKeySet: boolean
}>()

const emit = defineEmits<{
  (e: 'update:config', value: RequestConfig): void
  (e: 'admin-key-updated'): void
}>()

const toast = useToast()
const newAdminKey = ref('')
const savingKey = ref(false)

function patch(p: Partial<RequestConfig>) {
  emit('update:config', { ...props.config, ...p })
}

async function handleSaveAdminKey() {
  if (!newAdminKey.value.trim()) {
    toast.warning('请输入 Sub2API Admin API Key')
    return
  }
  savingKey.value = true
  try {
    await api.saveAdminKey(newAdminKey.value.trim())
    newAdminKey.value = ''
    toast.success('Admin API Key 验证并保存成功')
    emit('admin-key-updated')
  } catch (err) {
    toast.error('Admin API Key 验证失败', err instanceof Error ? err.message : undefined)
  } finally {
    savingKey.value = false
  }
}
</script>

<template>
  <div class="space-y-5">
    <div>
      <h3 class="text-sm font-bold text-slate-800 dark:text-slate-100">探测请求内容与上游凭据</h3>
      <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
        配置各平台默认探测模型、Codex 请求头伪装参数、超时与代理策略，以及后台调度所需的 Sub2API Admin API Key。
      </p>
    </div>

    <!-- Admin API Key status & updater -->
    <div
      class="rounded-xl border p-4 space-y-3"
      :class="
        adminKeySet
          ? 'border-emerald-200/80 dark:border-emerald-800/60 bg-emerald-50/40 dark:bg-emerald-950/20'
          : 'border-amber-300 dark:border-amber-700 bg-amber-50/80 dark:bg-amber-950/30'
      "
    >
      <div class="flex items-start gap-2.5">
        <CheckCircle2 v-if="adminKeySet" class="w-4 h-4 text-emerald-600 dark:text-emerald-400 shrink-0 mt-0.5" />
        <AlertTriangle v-else class="w-4 h-4 text-amber-600 dark:text-amber-400 shrink-0 mt-0.5" />
        <div class="flex-1">
          <div class="text-xs font-bold" :class="adminKeySet ? 'text-emerald-800 dark:text-emerald-200' : 'text-amber-800 dark:text-amber-200'">
            {{ adminKeySet ? '已安全配置 Sub2API Admin API Key' : '尚未配置 Sub2API Admin API Key（请尽快配置）' }}
          </div>
          <p class="text-[11px] mt-0.5" :class="adminKeySet ? 'text-emerald-700/80 dark:text-emerald-300/80' : 'text-amber-700 dark:text-amber-300'">
            后台自动调度、同步账号凭据、停单及降智分组写回均依赖此 Key。
          </p>
        </div>
      </div>

      <div class="flex flex-col sm:flex-row gap-2">
        <div class="relative flex-1">
          <KeyRound class="w-3.5 h-3.5 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" />
          <input
            v-model="newAdminKey"
            type="password"
            autocomplete="off"
            class="input-base pl-8 py-2 font-mono"
            :placeholder="adminKeySet ? '输入新 Admin API Key 以更新替换...' : '粘贴 Sub2API Admin API Key (admin-...)'"
          />
        </div>
        <button
          type="button"
          class="btn-primary py-2 shrink-0"
          :disabled="savingKey || !newAdminKey.trim()"
          @click="handleSaveAdminKey"
        >
          <Loader2 v-if="savingKey" class="w-3.5 h-3.5 animate-spin" />
          验证并保存 Key
        </button>
      </div>
    </div>

    <!-- Platform default models -->
    <div>
      <div class="text-xs font-semibold text-slate-700 dark:text-slate-200 mb-2">各平台默认探测模型</div>
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            OpenAI OAuth 模型 (Codex，填 auto 自动匹配)
          </label>
          <input
            type="text"
            class="input-base font-mono"
            placeholder="gpt-6.2-sol 或 auto"
            :value="config.openai_oauth_model"
            @input="patch({ openai_oauth_model: ($event.target as HTMLInputElement).value })"
          />
        </div>
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            OpenAI API Key 模型
          </label>
          <input
            type="text"
            class="input-base font-mono"
            placeholder="gpt-5.4"
            :value="config.openai_apikey_model"
            @input="patch({ openai_apikey_model: ($event.target as HTMLInputElement).value })"
          />
        </div>
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            Anthropic (Claude) 模型
          </label>
          <input
            type="text"
            class="input-base font-mono"
            placeholder="claude-sonnet-4-6"
            :value="config.anthropic_model"
            @input="patch({ anthropic_model: ($event.target as HTMLInputElement).value })"
          />
        </div>
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            Gemini 模型
          </label>
          <input
            type="text"
            class="input-base font-mono"
            placeholder="gemini-2.5-pro"
            :value="config.gemini_model"
            @input="patch({ gemini_model: ($event.target as HTMLInputElement).value })"
          />
        </div>
      </div>
    </div>

    <!-- Instructions & Reasoning -->
    <div class="space-y-3">
      <div>
        <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
          系统指令 (instructions)
        </label>
        <textarea
          rows="2"
          class="input-base font-mono text-[11.5px]"
          :value="config.instructions"
          @input="patch({ instructions: ($event.target as HTMLTextAreaElement).value })"
        />
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            推理强度 (reasoning_effort)
          </label>
          <select
            class="select-base w-full"
            :value="config.reasoning_effort"
            @change="patch({ reasoning_effort: ($event.target as HTMLSelectElement).value })"
          >
            <option value="none">none（关闭）</option>
            <option value="low">low（低）</option>
            <option value="medium">medium（中 · 推荐）</option>
            <option value="high">high（高）</option>
          </select>
        </div>

        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            请求超时 (秒)
          </label>
          <input
            type="number"
            min="10"
            max="300"
            class="input-base tabular-nums"
            :value="config.timeout_seconds"
            @input="patch({ timeout_seconds: Math.max(10, Number(($event.target as HTMLInputElement).value) || 90) })"
          />
        </div>

        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            Max Output Tokens
          </label>
          <input
            type="number"
            min="64"
            max="16384"
            class="input-base tabular-nums"
            :value="config.max_tokens"
            @input="patch({ max_tokens: Math.max(64, Number(($event.target as HTMLInputElement).value) || 1024) })"
          />
        </div>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
        <div class="sm:col-span-2">
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            Codex User-Agent
          </label>
          <input
            type="text"
            class="input-base font-mono text-[11px]"
            :value="config.codex_user_agent"
            @input="patch({ codex_user_agent: ($event.target as HTMLInputElement).value })"
          />
        </div>
        <div>
          <label class="block text-[11px] font-medium text-slate-600 dark:text-slate-300 mb-1">
            Codex Client Version
          </label>
          <input
            type="text"
            class="input-base font-mono text-[11px]"
            :value="config.codex_client_version"
            @input="patch({ codex_client_version: ($event.target as HTMLInputElement).value })"
          />
        </div>
      </div>
    </div>

    <!-- Proxy & OAuth Auto-refresh -->
    <div class="rounded-xl border border-slate-200/80 dark:border-slate-700/80 bg-slate-50/50 dark:bg-slate-800/40 p-4 space-y-3">
      <label class="flex items-center justify-between gap-4 cursor-pointer">
        <div>
          <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">启用账号绑定的代理节点</div>
          <div class="text-[11px] text-slate-500 dark:text-slate-400">
            探测请求自动经由账号在 Sub2API 中绑定的 HTTP/SOCKS5 代理出口发起，避免 IP 风控关联
          </div>
        </div>
        <input
          type="checkbox"
          class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4"
          :checked="config.use_proxy"
          @change="patch({ use_proxy: ($event.target as HTMLInputElement).checked })"
        />
      </label>

      <div class="border-t border-slate-200/60 dark:border-slate-700/60 pt-3">
        <label class="flex items-center justify-between gap-4 cursor-pointer">
          <div>
            <div class="text-xs font-semibold text-slate-800 dark:text-slate-100">401 自动刷新 OAuth Token 并重试</div>
            <div class="text-[11px] text-slate-500 dark:text-slate-400">
              上游返回 HTTP 401 时自动触发 Sub2API 刷新令牌接口，再重发一次探测请求
            </div>
          </div>
          <input
            type="checkbox"
            class="rounded border-slate-300 text-emerald-500 focus:ring-emerald-500 h-4 w-4"
            :checked="config.auto_refresh_oauth_on_401"
            @change="patch({ auto_refresh_oauth_on_401: ($event.target as HTMLInputElement).checked })"
          />
        </label>
      </div>
    </div>
  </div>
</template>
