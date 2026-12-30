<script setup lang="ts">
import { ref } from 'vue'
import { CheckCircle2, KeyRound, Mail, Lock, Loader2, ShieldCheck } from 'lucide-vue-next'
import { api, ApiError } from '@/api'

const emit = defineEmits<{
  (e: 'authenticated'): void
}>()

const mode = ref<'password' | 'api_key'>('password')
const email = ref('')
const password = ref('')
const apiKey = ref('')
const loading = ref(false)
const errorMsg = ref('')

async function handleSubmit() {
  errorMsg.value = ''
  if (mode.value === 'password') {
    if (!email.value.trim() || !password.value) {
      errorMsg.value = '请输入 Sub2API 管理员邮箱和密码'
      return
    }
  } else {
    if (!apiKey.value.trim()) {
      errorMsg.value = '请输入 Sub2API Admin API Key'
      return
    }
  }

  loading.value = true
  try {
    if (mode.value === 'password') {
      await api.login({ email: email.value.trim(), password: password.value })
    } else {
      await api.login({ api_key: apiKey.value.trim() })
    }
    emit('authenticated')
  } catch (err) {
    if (err instanceof ApiError) {
      errorMsg.value = err.message
    } else {
      errorMsg.value = err instanceof Error ? err.message : '登录失败，请检查凭据或网络连接'
    }
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div class="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/45 dark:bg-black/70 backdrop-blur-sm p-4">
    <div class="w-full max-w-md rounded-2xl border border-emerald-100 dark:border-slate-800 bg-white dark:bg-slate-900 shadow-2xl overflow-hidden">
      <!-- Top decorative mint banner -->
      <div class="bg-gradient-to-r from-emerald-50 via-teal-50/70 to-white dark:from-emerald-950/50 dark:via-slate-900 dark:to-slate-900 px-6 pt-6 pb-5 border-b border-emerald-100/70 dark:border-slate-800">
        <div class="flex items-center gap-3">
          <div class="w-10 h-10 rounded-xl bg-emerald-500/15 dark:bg-emerald-500/20 flex items-center justify-center text-emerald-600 dark:text-emerald-400">
            <CheckCircle2 class="w-6 h-6" />
          </div>
          <div>
            <h2 class="text-base font-bold text-slate-900 dark:text-white">Sub2API 账号检测插件</h2>
            <p class="text-xs text-slate-500 dark:text-slate-400 mt-0.5">请使用管理员凭据验证后继续访问</p>
          </div>
        </div>
      </div>

      <div class="p-6">
        <!-- Tabs -->
        <div class="grid grid-cols-2 gap-1 p-1 rounded-xl bg-slate-100 dark:bg-slate-800/90 mb-5">
          <button
            type="button"
            class="flex items-center justify-center gap-1.5 rounded-lg py-2 text-xs font-medium transition-all"
            :class="
              mode === 'password'
                ? 'bg-white dark:bg-slate-700 text-emerald-600 dark:text-emerald-300 shadow-sm'
                : 'text-slate-500 dark:text-slate-400 hover:text-slate-700 dark:hover:text-slate-200'
            "
            @click="mode = 'password'; errorMsg = ''"
          >
            <Mail class="w-3.5 h-3.5" />
            管理员账号登录
          </button>
          <button
            type="button"
            class="flex items-center justify-center gap-1.5 rounded-lg py-2 text-xs font-medium transition-all"
            :class="
              mode === 'api_key'
                ? 'bg-white dark:bg-slate-700 text-emerald-600 dark:text-emerald-300 shadow-sm'
                : 'text-slate-500 dark:text-slate-400 hover:text-slate-700 dark:hover:text-slate-200'
            "
            @click="mode = 'api_key'; errorMsg = ''"
          >
            <KeyRound class="w-3.5 h-3.5" />
            Admin API Key
          </button>
        </div>

        <form class="space-y-4" @submit.prevent="handleSubmit">
          <template v-if="mode === 'password'">
            <div>
              <label class="block text-xs font-medium text-slate-700 dark:text-slate-300 mb-1.5">
                管理员邮箱
              </label>
              <div class="relative">
                <Mail class="w-4 h-4 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" />
                <input
                  v-model="email"
                  type="email"
                  autocomplete="username"
                  placeholder="admin@example.com"
                  class="input-base pl-9 py-2.5 text-sm"
                  :disabled="loading"
                />
              </div>
            </div>
            <div>
              <label class="block text-xs font-medium text-slate-700 dark:text-slate-300 mb-1.5">
                登录密码
              </label>
              <div class="relative">
                <Lock class="w-4 h-4 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" />
                <input
                  v-model="password"
                  type="password"
                  autocomplete="current-password"
                  placeholder="请输入密码"
                  class="input-base pl-9 py-2.5 text-sm"
                  :disabled="loading"
                />
              </div>
            </div>
          </template>

          <template v-else>
            <div>
              <label class="block text-xs font-medium text-slate-700 dark:text-slate-300 mb-1.5">
                Sub2API Admin API Key
              </label>
              <div class="relative">
                <KeyRound class="w-4 h-4 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" />
                <input
                  v-model="apiKey"
                  type="password"
                  autocomplete="off"
                  placeholder="admin-..."
                  class="input-base pl-9 py-2.5 text-sm font-mono"
                  :disabled="loading"
                />
              </div>
              <p class="mt-1.5 text-[11px] text-slate-400">
                在 Sub2API 后台「系统设置 → 管理员 API Key」中获取，仅存储于当前浏览器会话。
              </p>
            </div>
          </template>

          <div
            v-if="errorMsg"
            class="rounded-lg bg-red-50 dark:bg-red-950/40 border border-red-200 dark:border-red-800/70 px-3 py-2 text-xs text-red-600 dark:text-red-300"
          >
            {{ errorMsg }}
          </div>

          <button
            type="submit"
            class="btn-primary w-full py-2.5 text-sm"
            :disabled="loading"
          >
            <Loader2 v-if="loading" class="w-4 h-4 animate-spin" />
            <ShieldCheck v-else class="w-4 h-4" />
            {{ loading ? '验证中...' : '登录控制台' }}
          </button>
        </form>

        <p class="mt-4 text-center text-[11px] text-slate-400">
          从 Sub2API 管理后台侧边栏进入时将自动完成免密鉴权
        </p>
      </div>
    </div>
  </div>
</template>
