/// <reference types="vite/client" />
declare module '*.vue' {
  import type { DefineComponent } from 'vue'
  const component: DefineComponent<Record<string, unknown>, Record<string, unknown>, unknown>
  export default component
}
interface Window {
  Telegram?: {
    WebApp?: {
      initData?: string
      ready?: () => void
      expand?: () => void
      close?: () => void
      themeParams?: Record<string, string>
      BackButton?: { show?: () => void; hide?: () => void; onClick?: (cb: () => void) => void; offClick?: (cb: () => void) => void }
      HapticFeedback?: { impactOccurred?: (s: string) => void; notificationOccurred?: (s: string) => void }
      showConfirm?: (msg: string, cb: (ok: boolean) => void) => void
      showAlert?: (msg: string, cb?: () => void) => void
    }
  }
}
