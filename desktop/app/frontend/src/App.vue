<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import {
  PdfPreview, PrintSettingsForm,
  STATUS_LABELS, cloneSettings, estimatePhysicalSheets, hasUsableCapabilities, resetUnsupportedSettings, selectedPageCount, validateSettings,
} from '@print54/ui'
import type { PrintSettings, PrinterCapabilities } from '@print54/ui'
import { ServiceError, service } from './service'
import type { EventsPollResult, JobView, LocalPrinter, PrinterInfoView, StatusDTO } from './service'

type Tab = 'queue' | 'printed' | 'printers'

const status = ref<StatusDTO | null>(null)
const serviceError = ref('')
const tab = ref<Tab>('queue')
const errorMsg = ref('')
const successMsg = ref('')
const busy = ref(false)

const queue = ref<JobView[]>([])
const history = ref<JobView[]>([])
const printers = ref<PrinterInfoView[]>([])
const selectedJobId = ref('')
const view = ref<JobView | null>(null)
const editorOpen = ref(false)
const settings = ref<PrintSettings | null>(null)
const originalSettingsJSON = ref('')
const selectedPrinterKey = ref('')
const originalPrinterKey = ref('')
const resetNotice = ref<string[]>([])
const deleteConfirm = ref(false)
const previewPages = ref(0)
const previewNonce = ref(0)

// enrollment form
const enrollServer = ref('')
const enrollToken = ref('')
const enrollName = ref('')
const enrolling = ref(false)

const eventCursor = ref(0)
const eventsInitialized = ref(false)
const knownJobIds = ref<Set<string>>(new Set())
const printerDrafts = ref<Record<string, string>>({})

let pollTimer: ReturnType<typeof setInterval> | null = null
let pollBusy = false

const FIELD_LABELS: Record<string, string> = {
  copies: 'Копии', orientation: 'Ориентация', duplex: 'Двусторонняя печать', color_mode: 'Цвет',
  media_size_id: 'Формат бумаги', scaling: 'Масштабирование', quality_id: 'Качество',
  input_tray_id: 'Лоток', n_up: 'Страниц на листе', page_parity: 'Чётность страниц',
  reverse_order: 'Обратный порядок', collate: 'Сортировка копий', 'vendor_options': 'Параметры драйвера',
}
const ATTEMPT_LABELS: Record<string, string> = {
  starting: 'Создаётся', submitted: 'Передано спулеру', processing: 'Обрабатывается спулером',
  completed: 'Обработано спулером', failed: 'Ошибка', cancelled: 'Отменено',
}

function fieldLabel(f: string): string {
  if (f.startsWith('vendor_options.')) return 'Параметр драйвера'
  return FIELD_LABELS[f] || f
}

function describeError(e: unknown): string {
  if (e instanceof ServiceError) {
    switch (e.code) {
      case 'LEASE_ACTIVE': return e.message || 'ПК не на связи. Локальные изменения станут доступны после истечения connection lease (до 45 с).'
      case 'OFFLINE_OPERATION_NOT_ALLOWED': return e.message || 'Операция недоступна в офлайн-режиме.'
      case 'REVISION_CONFLICT': return 'Задание уже изменилось (ревизия устарела). Данные обновлены — проверьте настройки и повторите.'
      case 'CAPABILITIES_STALE': return 'Возможности принтера изменились. Форма обновлена — проверьте параметры.'
      case 'SYNC_CONFLICT': return 'Обнаружен конфликт ревизий. Выполните сверку настроек.'
      case 'PRINTER_UNAVAILABLE': return e.message || 'Принтер недоступен.'
      case 'JOB_TERMINAL': return e.message || 'Задание уже завершено или обрабатывается.'
      case 'JOB_EXPIRED': return e.message || 'Срок хранения задания истёк.'
      case 'ATTEMPT_ACTIVE': return e.message || 'Предыдущая попытка печати ещё выполняется.'
      case 'CONTROL_ALREADY_TRANSFERRED': return e.message || 'Настройки принадлежат другому владельцу.'
      default: return e.message || 'Произошла ошибка.'
    }
  }
  const raw = e instanceof Error ? e.message : String(e || '')
  return raw || 'Произошла ошибка.'
}

function formatDate(iso?: string | null): string {
  if (!iso) return '—'
  try {
    return new Date(iso).toLocaleString('ru-RU', { day: '2-digit', month: '2-digit', year: '2-digit', hour: '2-digit', minute: '2-digit' })
  } catch { return iso }
}

function statusLabel(s: string): string { return STATUS_LABELS[s] || s }
function attemptLabel(s: string): string { return ATTEMPT_LABELS[s] || s }

function settingsSummary(s?: PrintSettings | null): Array<[string, string]> {
  if (!s) return []
  const rows: Array<[string, string]> = []
  rows.push(['Копии', String(s.copies)])
  rows.push(['Ориентация', s.orientation])
  rows.push(['Двусторонняя печать', s.duplex])
  rows.push(['Цвет', s.color_mode])
  rows.push(['Формат', s.media_size_id])
  rows.push(['Страниц на листе', String(s.n_up)])
  if (s.pages?.mode === 'ranges') {
    rows.push(['Страницы', (s.pages.ranges || []).map((r) => r.from === r.to ? String(r.from) : `${r.from}-${r.to}`).join(', ')])
  } else {
    rows.push(['Страницы', 'все'])
  }
  if (s.quality_id) rows.push(['Качество', String(s.quality_id)])
  if (s.input_tray_id) rows.push(['Лоток', String(s.input_tray_id)])
  if (s.page_parity && s.page_parity !== 'all') rows.push(['Чётность', String(s.page_parity)])
  if (s.reverse_order) rows.push(['Обратный порядок', 'да'])
  const vendorEntries = Object.entries(s.vendor_options || {}).filter(([, v]) => v !== undefined && v !== null && v !== '')
  if (vendorEntries.length) rows.push(['Параметры драйвера', vendorEntries.map(([k, v]) => `${k}=${String(v)}`).join(', ')])
  return rows
}

const isEnrolled = computed(() => !!status.value?.enrolled)
const connected = computed(() => !!status.value?.connected)
const printersSelectable = computed<PrinterInfoView[]>(() => {
  const list = printers.value.filter((p) => p.installed && p.published && !!p.server_id && !p.last_error && hasUsableCapabilities(p.capabilities))
  const currentServerId = view.value?.local?.printer_id || view.value?.local?.job?.printer_id || ''
  if (currentServerId) {
    const cur = printers.value.find((p) => p.server_id === currentServerId && p.installed)
    if (cur && !list.some((p) => p.os_printer_key === cur.os_printer_key)) list.push(cur)
  }
  return list
})
const selectedPrinter = computed<PrinterInfoView | null>(() => {
  if (!selectedPrinterKey.value) return null
  return printers.value.find((p) => p.os_printer_key === selectedPrinterKey.value) || null
})
const selectedPrinterCaps = computed<PrinterCapabilities | null>(() => selectedPrinter.value?.capabilities || view.value?.printer?.capabilities || null)
const selectedPrinterUsable = computed(() => hasUsableCapabilities(selectedPrinterCaps.value))
const dirty = computed(() => {
  if (!settings.value) return false
  return selectedPrinterKey.value !== originalPrinterKey.value || JSON.stringify(settings.value) !== originalSettingsJSON.value
})
const formErrors = computed(() => {
  if (!settings.value || !selectedPrinterCaps.value) return []
  return validateSettings(selectedPrinterCaps.value, settings.value, view.value?.local.job.page_count || 0)
})
const physicalSheets = computed(() => {
  if (!settings.value || !view.value) return null
  return estimatePhysicalSheets(settings.value, view.value.local.job.page_count || 0)
})
const selectedPages = computed(() => {
  if (!settings.value || !view.value) return 0
  return selectedPageCount(settings.value, view.value.local.job.page_count || 0)
})
const canPrintNow = computed(() => {
  return !!view.value && view.value.can_print && editorOpen.value && !busy.value && !dirty.value && formErrors.value.length === 0 && !!selectedPrinter.value && selectedPrinterUsable.value
})
const printBlockText = computed(() => {
  if (!view.value) return ''
  if (view.value.print_block_reason) return view.value.print_block_reason
  if (!editorOpen.value) return 'Откройте редактор задания, чтобы проверить принтер и настройки перед печатью.'
  if (dirty.value) return 'Настройки изменены. Сохраните их перед печатью.'
  if (formErrors.value.length) return 'Исправьте ошибки в настройках перед печатью.'
  return ''
})
const canQuickPrint = computed(() => {
  if (!view.value || busy.value || !view.value.can_print) return false
  if (editorOpen.value) return canPrintNow.value
  return view.value.can_edit && !!selectedPrinter.value && selectedPrinterUsable.value && !dirty.value && formErrors.value.length === 0
})
const quickPrintTitle = computed(() => {
  if (!view.value) return ''
  if (!view.value.can_print) return view.value.print_block_reason || 'Печать сейчас недоступна.'
  if (!editorOpen.value && !view.value.can_edit) return view.value.edit_block_reason || 'Редактирование недоступно.'
  if (dirty.value) return 'Настройки изменены. Сохраните их перед печатью.'
  if (formErrors.value.length) return 'Исправьте ошибки в настройках перед печатью.'
  if (!selectedPrinter.value) return 'Выберите принтер.'
  return printBlockText.value
})
const serviceErrorText = computed(() => {
  const msg = (serviceError.value || '').trim().replace(/[.\s]+$/, '')
  return `${msg}. Убедитесь, что локальная служба печати Print54Service (Windows) или print54.service (Linux) запущена.`
})
const completedHistory = computed(() => history.value.filter((v) => v.local.status === 'completed'))
const previewKey = computed(() => {
  const v = view.value
  if (!v) return ''
  return `${v.local.job.id}:${v.local.revision}:${v.local.status}:${previewNonce.value}`
})

function clearMessages() {
  errorMsg.value = ''
  successMsg.value = ''
}

function applyView(v: JobView, reinitEditor = true) {
  view.value = v
  if (reinitEditor) initEditor(v)
}

function initEditor(v: JobView) {
  if (!v) return
  let next = cloneSettings(v.local.job.settings)
  const currentServerId = v.local.printer_id || v.local.job.printer_id || v.printer?.server_id || ''
  let key = ''
  const candidate = printers.value.find((p) => p.installed && p.server_id === currentServerId)
    || printers.value.find((p) => p.installed && p.published && p.server_id && !p.last_error && hasUsableCapabilities(p.capabilities))
  if (candidate) {
    key = candidate.os_printer_key
    if (candidate.server_id !== currentServerId && currentServerId && hasUsableCapabilities(candidate.capabilities)) {
      const r = resetUnsupportedSettings(next, candidate.capabilities)
      next = r.settings
      resetNotice.value = r.reset.map(fieldLabel)
    }
  }
  settings.value = next
  originalSettingsJSON.value = JSON.stringify(next)
  selectedPrinterKey.value = key
  originalPrinterKey.value = key
  deleteConfirm.value = false
  previewPages.value = 0
  previewNonce.value++
}

function refreshPrinterDrafts() {
  const drafts: Record<string, string> = {}
  for (const p of printers.value) drafts[p.os_printer_key] = p.display_name || p.system_name
  printerDrafts.value = drafts
}

async function refreshStatus() {
  try {
    const st = await service.status()
    status.value = st
    serviceError.value = ''
    return true
  } catch (e) {
    serviceError.value = describeError(e)
    return false
  }
}

async function refreshPrinters() {
  try {
    printers.value = await service.listPrinters()
    refreshPrinterDrafts()
    if (view.value) initEditor(view.value)
  } catch (e) {
    errorMsg.value = describeError(e)
  }
}

async function refreshQueue() {
  try {
    const list = await service.listQueue()
    queue.value = list
    return list
  } catch (e) {
    errorMsg.value = describeError(e)
    return []
  }
}

async function loadSelected(force = false) {
  if (!selectedJobId.value) { view.value = null; editorOpen.value = false; return }
  if (editorOpen.value && dirty.value && !force) return
  try {
    const v = await service.getJob(selectedJobId.value)
    applyView(v, !editorOpen.value || !dirty.value)
  } catch (e) {
    if (e instanceof ServiceError && (e.code === 'NOT_FOUND' || e.code === 'JOB_NOT_FOUND')) {
      view.value = null
      editorOpen.value = false
    } else {
      errorMsg.value = describeError(e)
    }
  }
}

async function selectJob(v: JobView) {
  clearMessages()
  selectedJobId.value = v.local.job.id
  editorOpen.value = false
  resetNotice.value = []
  try {
    const fresh = await service.getJob(v.local.job.id)
    applyView(fresh, false)
    initEditor(fresh)
  } catch (e) {
    view.value = v
    initEditor(v)
    errorMsg.value = describeError(e)
  }
}

async function openEditor() {
  if (!view.value) return
  clearMessages()
  busy.value = true
  try {
    const v = await service.openJob(view.value.local.job.id)
    applyView(v, true)
    editorOpen.value = true
  } catch (e) {
    errorMsg.value = describeError(e)
    await refreshQueue()
    await loadSelected(true)
  } finally {
    busy.value = false
  }
}

function onPrinterChange() {
  if (!settings.value) return
  const p = selectedPrinter.value
  clearMessages()
  if (!p) return
  if (!hasUsableCapabilities(p.capabilities)) {
    resetNotice.value = []
    return
  }
  const r = resetUnsupportedSettings(settings.value, p.capabilities)
  settings.value = r.settings
  resetNotice.value = r.reset.map(fieldLabel)
}

function onSettingsUpdate(s: PrintSettings) {
  settings.value = s
  clearMessages()
}

function onPagesLoaded(n: number) {
  previewPages.value = n
}

async function onSaveSettings() {
  if (!view.value || !settings.value || !selectedPrinter.value) return
  if (!selectedPrinterUsable.value) {
    errorMsg.value = 'Возможности драйвера выбранного принтера недоступны. Выберите другую очередь.'
    return
  }
  clearMessages()
  busy.value = true
  try {
    const v = await service.saveSettings({
      job_id: view.value.local.job.id,
      expected_revision: view.value.local.revision,
      printer_key: selectedPrinter.value.os_printer_key,
      capabilities_hash: selectedPrinter.value.capability_hash,
      settings: settings.value,
    })
    applyView(v, true)
    successMsg.value = 'Настройки сохранены.'
    await refreshQueue()
  } catch (e) {
    errorMsg.value = describeError(e)
    if (e instanceof ServiceError && ['REVISION_CONFLICT', 'CAPABILITIES_STALE', 'PRINTER_UNAVAILABLE', 'SYNC_CONFLICT'].includes(e.code)) {
      await refreshPrinters()
      try {
        const v = await service.getJob(view.value.local.job.id)
        applyView(v, true)
      } catch { /* ignore */ }
    }
  } finally {
    busy.value = false
  }
}

async function onStartPrint() {
  if (!view.value) return
  clearMessages()
  if (dirty.value) {
    errorMsg.value = 'Сохраните настройки перед печатью.'
    return
  }
  busy.value = true
  try {
    const v = await service.startPrint(view.value.local.job.id)
    applyView(v, false)
    editorOpen.value = false
    successMsg.value = 'Задание передано в системную очередь печати. Следите за статусом обработки.'
    await refreshQueue()
    await refreshPrinters()
  } catch (e) {
    errorMsg.value = describeError(e)
    await refreshQueue()
    try {
      const v = await service.getJob(view.value.local.job.id)
      applyView(v, false)
    } catch { /* ignore */ }
  } finally {
    busy.value = false
  }
}

// Quick print button on the job selection page: opening the job claims
// ownership exactly like opening the editor, then immediately starts the
// explicit print attempt. Settings are validated before anything is submitted.
async function onQuickPrint() {
  if (!view.value || busy.value) return
  clearMessages()
  const jobID = view.value.local.job.id
  if (!editorOpen.value) {
    busy.value = true
    try {
      const opened = await service.openJob(jobID)
      applyView(opened, true)
      editorOpen.value = true
    } catch (e) {
      errorMsg.value = describeError(e)
      await refreshQueue()
      try {
        const fresh = await service.getJob(jobID)
        applyView(fresh, true)
      } catch { /* ignore */ }
      return
    } finally {
      busy.value = false
    }
  }
  if (!canPrintNow.value) {
    errorMsg.value = printBlockText.value || 'Печать сейчас недоступна.'
    return
  }
  await onStartPrint()
}

async function onDeleteJob(jobId?: string) {
  const id = jobId || view.value?.local.job.id
  if (!id) return
  clearMessages()
  busy.value = true
  try {
    await service.deleteJob(id)
    deleteConfirm.value = false
    if (selectedJobId.value === id) {
      selectedJobId.value = ''
      view.value = null
      editorOpen.value = false
    }
    successMsg.value = 'Задание удалено без печати.'
    await refreshQueue()
  } catch (e) {
    errorMsg.value = describeError(e)
    await refreshQueue()
    if (selectedJobId.value === id) await loadSelected(true)
  } finally {
    busy.value = false
  }
}

async function onResolveConflict(useLocal: boolean) {
  if (!view.value) return
  clearMessages()
  busy.value = true
  try {
    const v = await service.resolveConflict(view.value.local.job.id, useLocal)
    applyView(v, true)
    successMsg.value = useLocal ? 'Принят локальный вариант настроек.' : 'Принят вариант настроек с сервера.'
    await refreshQueue()
  } catch (e) {
    errorMsg.value = describeError(e)
    await refreshQueue()
    await loadSelected(true)
  } finally {
    busy.value = false
  }
}

function loadPreview(): Promise<ArrayBuffer | Uint8Array> {
  if (!view.value) return Promise.reject(new Error('Задание не выбрано'))
  const id = view.value.local.job.id
  return service.getPreview(id).then((res) => {
    const bin = atob(res.base64 || '')
    const bytes = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
    return bytes
  })
}

async function onEnroll() {
  clearMessages()
  enrolling.value = true
  try {
    const st = await service.enroll(enrollServer.value.trim(), enrollToken.value.trim(), enrollName.value.trim())
    status.value = st
    enrollToken.value = ''
    await refreshPrinters()
    await refreshQueue()
    await refreshStatus()
    successMsg.value = 'ПК зарегистрирован. Принтеры по умолчанию не опубликованы — включите публикацию во вкладке «Принтеры».'
  } catch (e) {
    errorMsg.value = describeError(e)
  } finally {
    enrolling.value = false
  }
}

async function onRefreshPrinters() {
  clearMessages()
  busy.value = true
  try {
    printers.value = await service.refreshPrinters()
    refreshPrinterDrafts()
    if (view.value) initEditor(view.value)
    successMsg.value = 'Список локальных очередей обновлён.'
  } catch (e) {
    errorMsg.value = describeError(e)
  } finally {
    busy.value = false
  }
}

async function onTogglePublished(p: PrinterInfoView) {
  clearMessages()
  busy.value = true
  try {
    printers.value = await service.setPrinterPublished(p.os_printer_key, !p.published)
    refreshPrinterDrafts()
    if (view.value) initEditor(view.value)
  } catch (e) {
    errorMsg.value = describeError(e)
  } finally {
    busy.value = false
  }
}

async function onRenamePrinter(p: PrinterInfoView) {
  clearMessages()
  const name = (printerDrafts.value[p.os_printer_key] || '').trim()
  if (!name) { errorMsg.value = 'Имя принтера не может быть пустым.'; return }
  busy.value = true
  try {
    printers.value = await service.renamePrinter(p.os_printer_key, name)
    refreshPrinterDrafts()
    if (view.value) initEditor(view.value)
    successMsg.value = 'Локальное отображаемое имя сохранено (только на этом ПК).'
  } catch (e) {
    errorMsg.value = describeError(e)
  } finally {
    busy.value = false
  }
}

async function switchTab(t: Tab) {
  tab.value = t
  clearMessages()
  if (t === 'queue') {
    await refreshQueue()
    await refreshPrinters()
    if (selectedJobId.value) await loadSelected(false)
  } else if (t === 'printed') {
    try { history.value = await service.listHistory(200) } catch (e) { errorMsg.value = describeError(e) }
  } else if (t === 'printers') {
    await refreshPrinters()
  }
}

async function pollOnce() {
  if (pollBusy) return
  pollBusy = true
  try {
    const ok = await refreshStatus()
    if (!ok) return
    if (!status.value?.enrolled) return
    let ev: EventsPollResult
    try {
      ev = await service.pollEvents(eventCursor.value)
    } catch (e) {
      serviceError.value = describeError(e)
      return
    }
    if (!eventsInitialized.value) {
      eventCursor.value = ev.cursor
      eventsInitialized.value = true
      return
    }
    const events = ev.events || []
    eventCursor.value = ev.cursor
    if (!events.length) return
    const hasPrinterEvent = events.some((e) => e.includes('printer'))
    const hasJobEvent = events.some((e) => e.includes('job') || e.includes('attempt') || e.includes('conflict') || e.includes('claim') || e.includes('delete') || e.includes('expire'))
    if (hasPrinterEvent) await refreshPrinters()
    if (hasJobEvent) {
      const list = await refreshQueue()
      const newJobEvent = events.includes('job_new')
      let focusJobId = ''
      if (newJobEvent) {
        for (const v of list) {
          if (!knownJobIds.value.has(v.local.job.id)) { focusJobId = v.local.job.id; break }
        }
      }
      knownJobIds.value = new Set(list.map((v) => v.local.job.id))
      if (focusJobId) {
        tab.value = 'queue'
        const target = list.find((v) => v.local.job.id === focusJobId)
        if (target) await selectJob(target)
        service.focusWindow().catch(() => undefined)
      } else if (selectedJobId.value) {
        if (!list.some((v) => v.local.job.id === selectedJobId.value)) {
          selectedJobId.value = ''
          view.value = null
          editorOpen.value = false
        } else if (!editorOpen.value || !dirty.value) {
          await loadSelected(true)
        }
      }
      if (tab.value === 'printed') {
        try { history.value = await service.listHistory(200) } catch { /* ignore */ }
      }
    }
  } finally {
    pollBusy = false
  }
}

async function initialLoad() {
  const ok = await refreshStatus()
  if (!ok) return
  if (status.value?.enrolled) {
    await refreshPrinters()
    const list = await refreshQueue()
    knownJobIds.value = new Set(list.map((v) => v.local.job.id))
    try {
      const ev = await service.pollEvents(0)
      eventCursor.value = ev.cursor
      eventsInitialized.value = true
    } catch { /* ignore */ }
    if (list.length > 0) {
      await selectJob(list[0])
    }
  }
}

watch(() => view.value?.local.job.id, () => {
  resetNotice.value = []
  deleteConfirm.value = false
})

onMounted(() => {
  void initialLoad()
  pollTimer = setInterval(() => { void pollOnce() }, 2000)
})

onBeforeUnmount(() => {
  if (pollTimer) clearInterval(pollTimer)
})
</script>

<template>
  <div class="shell">
    <header class="app-header">
      <div class="brand">
        <div class="brand-mark">P54</div>
        <div>
          <div class="brand-title">Print54</div>
          <div class="brand-sub">Рабочее место печати на ПК</div>
        </div>
      </div>
      <div v-if="isEnrolled && status" class="status-strip">
        <span class="status-pill" :class="status.state">
          <span class="dot" />
          {{ status.state === 'online' ? 'Онлайн' : status.state === 'offline' ? 'Офлайн' : status.state === 'revoked' ? 'Отозван' : 'Не подключён' }}
        </span>
        <span class="status-item" :title="status.server_url">{{ status.display_name || status.hostname || status.pc_id }}</span>
        <span class="status-item">Очередь событий: <b>{{ status.pending_events }}</b></span>
        <span v-if="status.lease_active" class="status-item lease">Lease активен до {{ formatDate(status.lease_until) }}</span>
        <span v-if="status.last_error" class="status-item error-text" :title="status.last_error">Сеть: {{ status.last_error }}</span>
      </div>
      <div v-if="isEnrolled" class="tabs">
        <button type="button" class="tab" :class="{ active: tab === 'queue' }" @click="switchTab('queue')">Очередь <span class="count">{{ queue.length }}</span></button>
        <button type="button" class="tab" :class="{ active: tab === 'printed' }" @click="switchTab('printed')">Напечатанные</button>
        <button type="button" class="tab" :class="{ active: tab === 'printers' }" @click="switchTab('printers')">Принтеры <span class="count">{{ printers.length }}</span></button>
      </div>
    </header>

    <main class="app-main">
      <div v-if="serviceError" class="banner error">
        <span>{{ serviceErrorText }}</span>
        <button type="button" @click="serviceError = ''">×</button>
      </div>
      <div v-if="errorMsg" class="banner error">
        <span>{{ errorMsg }}</span>
        <button type="button" @click="errorMsg = ''">×</button>
      </div>
      <div v-if="successMsg" class="banner success">
        <span>{{ successMsg }}</span>
        <button type="button" @click="successMsg = ''">×</button>
      </div>

      <section v-if="!status && !serviceError" class="card state">Подключение к локальной службе печати…</section>

      <template v-else-if="status && !isEnrolled">
        <section class="card enroll-card">
          <h2>Регистрация ПК</h2>
          <p class="muted">Введите адрес сервера Print54 и одноразовый токен регистрации, выданный администратором в Telegram-боте. Секрет устройства будет сохранён локально с ограниченными правами и не показывается в интерфейсе.</p>
          <div class="form-grid">
            <label class="field">
              <span>Адрес сервера</span>
              <input v-model="enrollServer" type="url" placeholder="https://print.example.ru" :disabled="enrolling" />
            </label>
            <label class="field">
              <span>Токен регистрации</span>
              <input v-model="enrollToken" type="text" autocomplete="off" placeholder="одноразовый токен" :disabled="enrolling" />
            </label>
            <label class="field">
              <span>Имя этого ПК (необязательно)</span>
              <input v-model="enrollName" type="text" placeholder="Например, Ресепшн" :disabled="enrolling" />
            </label>
          </div>
          <div class="actions">
            <button type="button" class="btn primary" :disabled="enrolling || !enrollServer.trim() || !enrollToken.trim()" @click="onEnroll">
              {{ enrolling ? 'Регистрация…' : 'Зарегистрировать ПК' }}
            </button>
          </div>
        </section>
      </template>

      <template v-else-if="isEnrolled && tab === 'queue'">
        <div class="queue-layout">
          <aside class="card queue-pane">
            <div class="pane-head">
              <h3>Очередь печати</h3>
              <span class="muted small">Сначала самые старые</span>
            </div>
            <div v-if="queue.length === 0" class="empty">Нет заданий в очереди. Отправьте документ в Telegram-боте и подтвердите печать.</div>
            <ul v-else class="job-list">
              <li
                v-for="item in queue"
                :key="item.local.job.id"
                class="job-item"
                :class="{ active: selectedJobId === item.local.job.id }"
                @click="selectJob(item)"
              >
                <div class="job-item-top">
                  <span class="job-name">{{ item.local.job.source_filename }}</span>
                  <span class="badge" :class="'st-' + item.local.status">{{ statusLabel(item.local.status) }}</span>
                </div>
                <div class="job-item-meta">
                  <span>{{ item.local.job.page_count }} стр.</span>
                  <span>{{ formatDate(item.local.created_at) }}</span>
                  <span v-if="item.local.sync_conflict" class="warn-text">⚠ конфликт</span>
                  <span v-if="item.local.settings_owner === 'pc'" class="owner-pc">настройки на ПК</span>
                  <span v-else class="owner-tg">настройки в Telegram</span>
                </div>
                <div v-if="item.local.last_error" class="job-item-error">{{ item.local.last_error }}</div>
              </li>
            </ul>
          </aside>

          <section class="detail-pane">
            <div v-if="!view" class="card state">Выберите задание из очереди.</div>
            <template v-else>
              <div class="card job-head">
                <div class="job-title-row">
                  <div>
                    <h2>{{ view.local.job.source_filename }}</h2>
                    <div class="job-meta">
                      <span>{{ view.local.job.page_count }} стр.</span>
                      <span>Ревизия {{ view.local.revision }}</span>
                      <span>Создано: {{ formatDate(view.local.created_at) }}</span>
                      <span>Хранить до: {{ formatDate(view.local.job.expires_at) }}</span>
                      <span v-if="view.local.settings_owner === 'pc'" class="owner-pc">Настройки на ПК</span>
                      <span v-else class="owner-tg">Настройки в Telegram</span>
                      <span v-if="!view.connected" class="warn-text">{{ view.lease_active ? 'ПК офлайн, lease активен' : 'ПК офлайн' }}</span>
                    </div>
                  </div>
                  <span class="badge large" :class="'st-' + view.local.status">{{ statusLabel(view.local.status) }}</span>
                </div>
                <div v-if="view.local.last_error && view.local.status !== 'failed'" class="note warn-note">{{ view.local.last_error }}</div>
                <div v-if="view.local.status === 'failed'" class="note fail-note">
                  Печать завершилась ошибкой{{ view.last_attempt?.error_message ? ': ' + view.last_attempt.error_message : '' }}.
                  Исправьте причину и запустите печать вручную кнопкой «Напечатать» — автоматических повторов нет.
                </div>
                <div v-if="view.local.status === 'completed'" class="note ok-note">Системный спулер ПК завершил обработку задания (completed).</div>

                <div class="head-actions">
                  <button
                    type="button"
                    class="btn print-head-btn"
                    :disabled="!canQuickPrint"
                    :title="quickPrintTitle"
                    @click="onQuickPrint"
                  >
                    {{ busy ? 'Отправка…' : 'Печать' }}
                  </button>
                  <button
                    v-if="!editorOpen"
                    type="button"
                    class="btn primary"
                    :disabled="busy || !view.can_edit"
                    :title="view.edit_block_reason || ''"
                    @click="openEditor"
                  >
                    {{ view.needs_claim ? 'Открыть и редактировать (настройки перейдут на ПК)' : 'Открыть редактор' }}
                  </button>
                  <button
                    v-if="!deleteConfirm"
                    type="button"
                    class="btn danger"
                    :disabled="busy || !view.can_delete"
                    :title="view.delete_block_reason || ''"
                    @click="deleteConfirm = true"
                  >
                    Удалить
                  </button>
                  <template v-else>
                    <button type="button" class="btn danger" :disabled="busy" @click="onDeleteJob()">Подтвердить удаление</button>
                    <button type="button" class="btn secondary" :disabled="busy" @click="deleteConfirm = false">Отмена</button>
                  </template>
                </div>
                <div v-if="!editorOpen && !view.can_edit && view.edit_block_reason" class="note">{{ view.edit_block_reason }}</div>
                <div v-if="!view.can_delete && view.delete_block_reason" class="hint">Удаление: {{ view.delete_block_reason }}</div>
              </div>

              <div v-if="view.local.sync_conflict" class="card conflict-card">
                <h3>Конфликт ревизий — требуется сверка</h3>
                <p class="note warn-note">
                  {{ view.local.conflict?.message || 'Офлайн-изменения на ПК разошлись с изменениями на сервере. Автоматическое перезаписывание не выполняется: выберите, какой вариант настроек сохранить.' }}
                </p>
                <div class="conflict-grid">
                  <div class="conflict-col">
                    <h4>Вариант ПК (локальный)</h4>
                    <div class="muted small">Ревизия основания: {{ view.local.conflict?.base_revision ?? '—' }}</div>
                    <div class="muted small">Принтер: {{ view.local.conflict?.local_printer_id || '—' }}</div>
                    <dl class="kv">
                      <template v-for="row in settingsSummary(view.local.conflict?.local_settings || view.local.local_settings || view.local.job.settings)" :key="'l-' + row[0]">
                        <dt>{{ row[0] }}</dt><dd>{{ row[1] }}</dd>
                      </template>
                    </dl>
                    <button type="button" class="btn primary" :disabled="busy || !connected" @click="onResolveConflict(true)">Оставить вариант ПК</button>
                    <div v-if="!connected" class="hint">Для сверки конфликта требуется связь с сервером.</div>
                  </div>
                  <div class="conflict-col">
                    <h4>Вариант сервера</h4>
                    <div class="muted small">Ревизия сервера: {{ view.local.conflict?.server_revision ?? '—' }}</div>
                    <div class="muted small">Владелец на сервере: {{ view.local.conflict?.server_owner === 'pc' ? 'ПК' : view.local.conflict?.server_owner === 'telegram' ? 'Telegram' : '—' }}</div>
                    <div class="muted small">Принтер: {{ view.local.conflict?.server_printer_id || '—' }}</div>
                    <dl class="kv">
                      <template v-for="row in settingsSummary(view.local.conflict?.server_settings || view.local.job.settings)" :key="'s-' + row[0]">
                        <dt>{{ row[0] }}</dt><dd>{{ row[1] }}</dd>
                      </template>
                    </dl>
                    <button type="button" class="btn secondary" :disabled="busy || !connected" @click="onResolveConflict(false)">Принять вариант сервера</button>
                  </div>
                </div>
              </div>

              <div class="detail-grid">
                <section v-if="editorOpen" class="card editor-card">
                  <div class="pane-head">
                    <h3>Принтер и настройки</h3>
                    <button type="button" class="link-btn" @click="editorOpen = false">Свернуть</button>
                  </div>
                  <div v-if="view.local.sync_conflict" class="note warn-note">Сначала выполните сверку конфликта выше — редактирование заблокировано до разрешения.</div>
                  <div class="field">
                    <label for="desktop-printer-select">Принтер (только опубликованные очереди этого ПК)</label>
                    <select
                      id="desktop-printer-select"
                      v-model="selectedPrinterKey"
                      :disabled="busy || !view.can_edit || !!view.local.sync_conflict || printersSelectable.length === 0"
                      @change="onPrinterChange"
                    >
                      <option v-if="!selectedPrinterKey" value="" disabled>Выберите принтер</option>
                      <option v-for="p in printersSelectable" :key="p.os_printer_key" :value="p.os_printer_key">
                        {{ p.display_name || p.system_name }} — {{ p.status_text }}{{ p.published ? '' : ' (не опубликован)' }}
                      </option>
                    </select>
                    <small v-if="printersSelectable.length === 0" class="hint">
                      Нет опубликованных локальных принтеров. Откройте вкладку «Принтеры» и опубликуйте нужную очередь.
                    </small>
                  </div>
                  <div v-if="selectedPrinter && !selectedPrinterUsable" class="banner error">
                    Не удалось получить возможности драйвера для выбранного принтера. Настройка и печать недоступны — обновите список принтеров, выберите другую очередь или проверьте драйвер в Windows.
                  </div>
                  <div v-if="resetNotice.length" class="banner info">
                    При смене принтера часть настроек сброшена: {{ resetNotice.join(', ') }}. Проверьте параметры.
                  </div>
                  <div v-if="settings && selectedPrinterCaps && selectedPrinterUsable" class="summary-line">
                    <span>Страниц к печати: <b>{{ selectedPages }}</b></span>
                    <span v-if="physicalSheets !== null">≈ физических листов: <b>{{ physicalSheets }}</b> (оценка)</span>
                    <span v-if="selectedPrinter">Очередь: <b>{{ selectedPrinter.system_name }}</b></span>
                  </div>
                  <PrintSettingsForm
                    v-if="settings && selectedPrinterCaps && selectedPrinterUsable"
                    :capabilities="selectedPrinterCaps"
                    :model-value="settings"
                    :page-count="view.local.job.page_count"
                    :disabled="busy || !view.can_edit || !!view.local.sync_conflict"
                    @update:model-value="onSettingsUpdate"
                  />
                  <div v-else-if="selectedPrinter && !selectedPrinterUsable" class="muted">Настройки недоступны: не удалось получить возможности драйвера.</div>
                  <div v-else class="muted">Выберите принтер, чтобы увидеть доступные настройки.</div>

                  <div class="actions">
                    <button
                      type="button"
                      class="btn secondary"
                      :disabled="busy || !dirty || !view.can_edit || !!view.local.sync_conflict || formErrors.length > 0 || !selectedPrinter || !selectedPrinterUsable"
                      @click="onSaveSettings"
                    >
                      Сохранить настройки
                    </button>
                    <button
                      v-if="view.can_delete"
                      type="button"
                      class="btn danger"
                      :disabled="busy"
                      @click="deleteConfirm = !deleteConfirm"
                    >
                      Удалить без печати
                    </button>
                  </div>
                  <div v-if="deleteConfirm" class="banner warn">
                    <span>Удалить задание и локальный файл без печати? Действие нельзя отменить.</span>
                    <span>
                      <button type="button" class="btn danger small-btn" :disabled="busy" @click="onDeleteJob()">Удалить</button>
                      <button type="button" class="btn secondary small-btn" :disabled="busy" @click="deleteConfirm = false">Отмена</button>
                    </span>
                  </div>

                  <div class="print-block">
                    <button
                      type="button"
                      class="btn print-btn"
                      :disabled="!canPrintNow"
                      :title="printBlockText"
                      @click="onStartPrint"
                    >
                      {{ busy ? 'Отправка…' : 'Напечатать' }}
                    </button>
                    <div v-if="printBlockText" class="hint">{{ printBlockText }}</div>
                    <div v-else class="hint">Печать запускается только этой кнопкой. Автоматической печати и автоповторов нет.</div>
                  </div>
                </section>

                <section v-if="view.can_preview" class="card preview-card">
                  <PdfPreview
                    :key="previewKey"
                    :load="loadPreview"
                    :refresh-key="previewKey"
                    label="Нормализованный PDF"
                    @loaded="onPagesLoaded"
                  />
                  <small v-if="previewPages" class="hint">PDF содержит {{ previewPages }} стр. Это тот же файл, который будет передан в системную очередь печати.</small>
                </section>
              </div>

              <section class="card attempts-card">
                <h3>Попытки печати</h3>
                <div v-if="view.attempts.length === 0" class="muted">Попыток печати ещё не было.</div>
                <table v-else class="table">
                  <thead>
                    <tr><th>№</th><th>Статус</th><th>Принтер</th><th>Начата</th><th>Завершена</th><th>ID спулера</th><th>Ошибка</th></tr>
                  </thead>
                  <tbody>
                    <tr v-for="a in view.attempts" :key="a.id">
                      <td>{{ a.attempt_no }}</td>
                      <td><span class="badge" :class="'att-' + a.status">{{ attemptLabel(a.status) }}</span></td>
                      <td>{{ a.printer_system_name || a.printer_id }}</td>
                      <td>{{ formatDate(a.started_at) }}</td>
                      <td>{{ formatDate(a.finished_at) }}</td>
                      <td>{{ a.os_job_id || '—' }}</td>
                      <td>{{ a.error_message || a.error_code || '—' }}</td>
                    </tr>
                  </tbody>
                </table>
              </section>
            </template>
          </section>
        </div>
      </template>

      <section v-else-if="isEnrolled && tab === 'printed'" class="card">
        <div class="pane-head">
          <h3>Напечатанные задания</h3>
          <button type="button" class="btn secondary small-btn" @click="switchTab('printed')">Обновить</button>
        </div>
        <p class="muted small">Статус «Обработано спулером» означает, что ОС приняла и обработала задание. Это не подтверждение выхода физического листа.</p>
        <div v-if="completedHistory.length === 0" class="empty">Пока нет завершённых заданий.</div>
        <table v-else class="table">
          <thead>
            <tr><th>Документ</th><th>Страниц</th><th>Завершено</th><th>Принтер</th><th>Попыток</th><th>Настройки</th></tr>
          </thead>
          <tbody>
            <tr v-for="item in completedHistory" :key="item.local.job.id">
              <td>{{ item.local.job.source_filename }}</td>
              <td>{{ item.local.job.page_count }}</td>
              <td>{{ formatDate(item.local.job.completed_at || item.local.updated_at) }}</td>
              <td>{{ item.printer?.display_name || item.printer?.system_name || item.last_attempt?.printer_system_name || '—' }}</td>
              <td>{{ item.attempts.length }}</td>
              <td class="small">{{ settingsSummary(item.local.job.settings).map((r) => r[0] + ': ' + r[1]).join('; ') }}</td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-else-if="isEnrolled && tab === 'printers'" class="printers-pane">
        <div class="card">
          <div class="pane-head">
            <div>
              <h3>Локальные принтеры этого ПК</h3>
              <p class="muted small">Показываются только очереди, установленные в системе. Поиск сетевых принтеров не выполняется. По умолчанию принтеры не опубликованы для Telegram; локальное отображаемое имя хранится только на этом ПК.</p>
            </div>
            <button type="button" class="btn secondary" :disabled="busy" @click="onRefreshPrinters">{{ busy ? 'Обновление…' : 'Обновить список' }}</button>
          </div>
          <div v-if="printers.length === 0" class="empty">В системе не найдено локальных очередей печати. Установите принтер в ОС и обновите список.</div>
          <div class="printer-grid">
            <article v-for="p in printers" :key="p.os_printer_key" class="printer-card" :class="{ muted: !p.installed }">
              <div class="printer-head">
                <div>
                  <h4>{{ p.display_name || p.system_name }}</h4>
                  <div class="muted small">Системная очередь: {{ p.system_name }} · {{ p.os_printer_key }}</div>
                </div>
                <span class="badge" :class="p.installed ? (p.available ? 'st-received' : 'st-failed') : 'st-expired'">{{ p.status_text }}</span>
              </div>
              <div class="printer-meta">
                <span>Публикация: <b>{{ p.published ? 'опубликован' : 'не опубликован' }}</b></span>
                <span v-if="p.server_id">ID на сервере: <code>{{ p.server_id.slice(0, 8) }}…</code></span>
                <span v-else class="warn-text">Нет синхронизации с сервером</span>
                <span v-if="p.needs_sync" class="warn-text">ожидает синхронизации</span>
              </div>
              <div v-if="p.last_error" class="note warn-note">{{ p.last_error }}</div>
              <div v-if="!hasUsableCapabilities(p.capabilities)" class="note fail-note">
                Возможности драйвера недоступны: очередь нельзя опубликовать для Telegram и использовать для печати из Mini App.
              </div>
              <div class="cap-block">
                <div class="cap-title">Возможности ({{ p.capabilities.adapter || '—' }}, hash <code>{{ (p.capability_hash || '').slice(0, 12) }}</code>)</div>
                <div class="cap-row">Форматы: {{ (p.capabilities?.standard?.media_sizes || []).map((m) => m.label || m.id).join(', ') || '—' }}</div>
                <div class="cap-row">Двусторонняя: {{ (p.capabilities?.standard?.duplex_modes || []).join(', ') || '—' }}</div>
                <div class="cap-row">Цвет: {{ (p.capabilities?.standard?.color_modes || []).join(', ') || '—' }}</div>
                <div class="cap-row">N-up: {{ (p.capabilities?.standard?.n_up_values || []).join(', ') || '1' }}</div>
                <div class="cap-row">Параметры драйвера: {{ (p.capabilities?.vendor_options || []).filter((v) => v.available !== false).length }} доступно</div>
              </div>
              <div class="printer-actions">
                <label class="field inline">
                  <span>Локальное имя</span>
                  <input v-model="printerDrafts[p.os_printer_key]" type="text" maxlength="120" :disabled="busy" />
                </label>
                <button type="button" class="btn secondary small-btn" :disabled="busy || !(printerDrafts[p.os_printer_key] || '').trim() || printerDrafts[p.os_printer_key] === p.display_name" @click="onRenamePrinter(p)">Сохранить имя</button>
                <button
                  type="button"
                  class="btn"
                  :class="p.published ? 'danger' : 'primary'"
                  :disabled="busy || !p.installed || (!p.published && !hasUsableCapabilities(p.capabilities))"
                  :title="!p.published && !hasUsableCapabilities(p.capabilities) ? 'Возможности драйвера недоступны — публикация запрещена.' : ''"
                  @click="onTogglePublished(p)"
                >
                  {{ p.published ? 'Снять с публикации' : 'Опубликовать для Telegram' }}
                </button>
              </div>
            </article>
          </div>
        </div>
      </section>
    </main>
  </div>
</template>
