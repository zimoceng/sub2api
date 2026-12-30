import { ref } from 'vue'

export type ToastType = 'success' | 'error' | 'warning' | 'info'

export interface ToastItem {
  id: number
  type: ToastType
  title: string
  message?: string
}

const toasts = ref<ToastItem[]>([])
let nextId = 1

export function useToast() {
  function push(type: ToastType, title: string, message?: string, durationMs = 3600) {
    const id = nextId++
    toasts.value.push({ id, type, title, message })
    if (durationMs > 0) {
      window.setTimeout(() => remove(id), durationMs)
    }
    return id
  }

  function remove(id: number) {
    const idx = toasts.value.findIndex((t) => t.id === id)
    if (idx >= 0) toasts.value.splice(idx, 1)
  }

  return {
    toasts,
    remove,
    success: (title: string, message?: string) => push('success', title, message, 3200),
    error: (title: string, message?: string) => push('error', title, message, 5200),
    warning: (title: string, message?: string) => push('warning', title, message, 4200),
    info: (title: string, message?: string) => push('info', title, message, 3200)
  }
}
