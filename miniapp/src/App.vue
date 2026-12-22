<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import {
  PdfPreview, PrintSettingsForm,
  STATUS_LABELS, cloneSettings, estimatePhysicalSheets, hasUsableCapabilities, resetUnsupportedSettings, selectedPageCount, validateSettings,
} from '@print54/ui'
import type { Job, JobView, PrintSettings, PublishedPrinter } from '@print54/ui'
import {
  ApiError, authenticate, confirmJob, deleteJob, fetchPreview, getJob, listJobs, listPrinters, updateSettings,
} from './api'

type Stage = 'loading' | 'auth-error' | 'pending' | 'blocked' | 'ready'

const stage = ref<Stage>('loading')
const authError = ref('')
const token = ref('')
const user = ref<{ telegram_id: number; first_name?: string; username?: string } | null>(null)
const printers = ref<PublishedPrinter[]>([])
const jobs = ref<Job[]>([])
const currentJobId = ref('')
const view = ref<JobView | null>(null)
const settings = ref<PrintSettings | null>(null)
const originalSettings = ref<PrintSettings | null>(null)
const selectedPrinterId = ref('')
const originalPrinterId = ref('')
const resetNotice = ref<string[]>([])
const busy = ref(false)
const loadingJob = ref(false)
const errorMsg = ref('')
const successMsg = ref('')
const previewPages = ref(0)
const confirmKey = ref('')

const FIELD_LABELS: Record<string, string> = {
  copies: 'Копии', orientation: 'Ориентация', duplex: 'Двусторонняя печать', color_mode: 'Цвет',
  media_size_id: 'Формат бумаги', scaling: 'Масштабирование', quality_id: 'Качество',
  input_tray_id: 'Лоток', n_up: 'Страниц на листе', page_parity: 'Чётность страниц',
  'vendor_options': 'Параметры драйвера',
}
function fieldLabel(f: string): string {
  if (f.startsWith('vendor_options.')) return 'Параметр драйвера'
  return FIELD_LABELS[f] || f
}

const isTerminal = computed(() => {
  const st = view.value?.status || ''
  return ['completed', 'cancelled', 'deleted_on_pc', 'expired'].includes(st)
})
const canPreview = computed(() => {
  if (!view.value) return false
  return !['completed', 'cancelled', 'deleted_on_pc', 'expired'].includes(view.value.status)
})
const selectedPrinter = computed<PublishedPrinter | null>(() => {
  const id = selectedPrinterId.value
  if (!id) return null
  const found = printers.value.find((p) => p.printer_id === id)
  if (found) return found
  const vp = view.value?.printer
  if (vp && vp.printer_id === id) {
    return { ...vp, pc_name: vp.pc_name || 'ПК', pc_status: vp.pc_status || 'unknown', printer_status: vp.printer_status || 'unknown' }
  }
  return null
})
const editable = computed(() => view.value?.editable === true && !isTerminal.value)
const selectedPrinterUsable = computed(() => hasUsableCapabilities(selectedPrinter.value?.capabilities))
const dirty = computed(() => {
  if (!settings.value || !originalSettings.value) return false
  return selectedPrinterId.value !== originalPrinterId.value || JSON.stringify(settings.value) !== JSON.stringify(originalSettings.value)
})
const formErrors = computed(() => {
  if (!settings.value || !selectedPrinter.value) return []
  return validateSettings(selectedPrinter.value.capabilities, settings.value, view.value?.job.page_count || 0)
})
const canConfirm = computed(() => editable.value && !!selectedPrinter.value && selectedPrinterUsable.value && !!settings.value && formErrors.value.length === 0 && !busy.value)
const blockMessage = computed(() => {
  const reason = view.value?.edit_block_reason || ''
  switch (reason) {
    case 'CONTROL_ALREADY_TRANSFERRED': return 'Настройки переданы на ПК. Изменение в Telegram недоступно.'
    case 'JOB_TERMINAL': return 'Задание уже завершено или обрабатывается.'
    case 'JOB_EXPIRED': return 'Срок хранения задания истёк.'
    case 'PC_UNAVAILABLE': return 'ПК получил задание, но сейчас не на связи. Редактирование временно заблокировано до восстановления связи.'
    default: return ''
  }
})
const physicalSheets = computed(() => {
  if (!settings.value || !view.value) return null
  return estimatePhysicalSheets(settings.value, view.value.job.page_count || 0)
})
const selectedPages = computed(() => {
  if (!settings.value || !view.value) return 0
  return selectedPageCount(settings.value, view.value.job.page_count || 0)
})

function goToStage(s: Stage) { stage.value = s }

function describeError(e: unknown): string {
  if (e instanceof ApiError) {
    switch (e.code) {
      case 'REVISION_CONFLICT': return 'Настройки задания уже изменились. Данные обновлены — проверьте параметры и повторите.'
      case 'CAPABILITIES_STALE': return 'Возможности принтера изменились. Загружены актуальные параметры.'
      case 'CONTROL_ALREADY_TRANSFERRED': return 'Управление настройками уже передано на ПК.'
      case 'PC_UNAVAILABLE': return 'ПК сейчас недоступен. Попробуйте позже.'
      case 'PRINTER_UNAVAILABLE': return e.message || 'Принтер недоступен или снят с публикации.'
      case 'JOB_EXPIRED': return 'Срок хранения задания истёк.'
      case 'JOB_TERMINAL': return e.message
      default: return e.message || 'Произошла ошибка'
    }
  }
  return 'Произошла ошибка. Попробуйте ещё раз.'
}

async function init() {
  stage.value = 'loading'
  const app = window.Telegram?.WebApp
  const initData = app?.initData || ''
  if (!initData) {
    stage.value = 'auth-error'
    authError.value = 'Откройте Mini App из Telegram-бота: без данных авторизации Telegram вход невозможен.'
    return
  }
  try {
    const auth = await authenticate(initData)
    token.value = auth.access_token
    user.value = auth.user
    await refreshPrinters()
    const qs = new URLSearchParams(window.location.search)
    const requested = qs.get('job') || ''
    jobs.value = await listJobs(token.value)
    const target = requested || pickDefaultJob()
    if (target) {
      currentJobId.value = target
      await loadJob(target)
    }
    stage.value = 'ready'
  } catch (e) {
    if (e instanceof ApiError) {
      if (e.code === 'USER_PENDING') { stage.value = 'pending'; authError.value = e.message; return }
      if (e.code === 'USER_BLOCKED') { stage.value = 'blocked'; authError.value = e.message; return }
      if (e.code === 'UNAUTHORIZED') {
        stage.value = 'auth-error'
        authError.value = 'Сессия недействительна. Закройте и заново откройте Mini App из бота.'
        return
      }
    }
    stage.value = 'auth-error'
    authError.value = describeError(e)
  }
}

function pickDefaultJob(): string {
  const active = jobs.value.find((j) => ['awaiting_configuration', 'queued', 'received', 'failed'].includes(j.status))
  return (active || jobs.value[0])?.id || ''
}

async function refreshPrinters() {
  printers.value = await listPrinters(token.value)
}

async function refreshJob() {
  if (!currentJobId.value) return
  await loadJob(currentJobId.value)
}

function applyJobView(v: JobView) {
  view.value = v
  if (!canPreview.value) previewPages.value = 0
  const job = v.job
  let next = cloneSettings(job.settings)
  let printerId = job.printer_id || ''
  const available = printers.value.find((p) => p.printer_id === printerId)
  if (!printerId || !available) {
    if (!printerId && printers.value.length > 0) {
      printerId = (printers.value.find((p) => hasUsableCapabilities(p.capabilities)) || printers.value[0]).printer_id
    }
  }
  const targetPrinter = printers.value.find((p) => p.printer_id === printerId) || null
  let resetFields: string[] = []
  if (targetPrinter && hasUsableCapabilities(targetPrinter.capabilities)) {
    const r = resetUnsupportedSettings(next, targetPrinter.capabilities)
    next = r.settings
    resetFields = r.reset
  }
  selectedPrinterId.value = printerId
  originalPrinterId.value = job.printer_id || ''
  settings.value = next
  originalSettings.value = cloneSettings(job.settings)
  resetNotice.value = resetFields.map(fieldLabel)
  confirmKey.value = crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random()
  successMsg.value = ''
}

async function loadJob(id: string) {
  loadingJob.value = true
  errorMsg.value = ''
  try {
    const v = await getJob(token.value, id)
    applyJobView(v)
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) {
      errorMsg.value = 'Задание не найдено или недоступно.'
      view.value = null
    } else {
      errorMsg.value = describeError(e)
    }
  } finally {
    loadingJob.value = false
  }
}

function selectJob(id: string) {
  if (id === currentJobId.value) return
  currentJobId.value = id
  const url = new URL(window.location.href)
  url.searchParams.set('job', id)
  window.history.replaceState(null, '', url.toString())
  void loadJob(id)
}

function onPrinterChange() {
  if (!settings.value) return
  const p = selectedPrinter.value
  if (p) {
    if (!hasUsableCapabilities(p.capabilities)) {
      resetNotice.value = []
    } else {
      const r = resetUnsupportedSettings(settings.value, p.capabilities)
      settings.value = r.settings
      resetNotice.value = r.reset.map(fieldLabel)
    }
  }
  successMsg.value = ''
}

function onSettingsUpdate(s: PrintSettings) {
  settings.value = s
  successMsg.value = ''
  errorMsg.value = ''
}

async function handleCommonError(e: unknown) {
  errorMsg.value = describeError(e)
  if (e instanceof ApiError) {
    if (e.code === 'REVISION_CONFLICT' || e.code === 'CONTROL_ALREADY_TRANSFERRED') {
      await refreshJob().catch(() => undefined)
    } else if (e.code === 'CAPABILITIES_STALE' || e.code === 'PRINTER_UNAVAILABLE') {
      await refreshPrinters().catch(() => undefined)
      await refreshJob().catch(() => undefined)
    }
  }
}

async function saveSettings(silent = false): Promise<JobView | null> {
  if (!view.value || !settings.value || !selectedPrinter.value) return null
  errorMsg.value = ''
  successMsg.value = ''
  busy.value = true
  try {
    const v = await updateSettings(token.value, view.value.job.id, {
      expected_revision: view.value.revision,
      printer_id: selectedPrinter.value.printer_id,
      capabilities_hash: selectedPrinter.value.capabilities_hash,
      settings: settings.value,
    })
    applyJobView(v)
    if (!silent) successMsg.value = 'Настройки сохранены.'
    return v
  } catch (e) {
    await handleCommonError(e)
    return null
  } finally {
    busy.value = false
  }
}

async function onSave() {
  await saveSettings(false)
}

async function onConfirm() {
  if (!view.value || !editable.value) return
  busy.value = true
  errorMsg.value = ''
  successMsg.value = ''
  try {
    let currentView = view.value
    if (dirty.value) {
      if (!settings.value || !selectedPrinter.value) return
      currentView = await updateSettings(token.value, currentView.job.id, {
        expected_revision: currentView.revision,
        printer_id: selectedPrinter.value.printer_id,
        capabilities_hash: selectedPrinter.value.capabilities_hash,
        settings: settings.value,
      })
      view.value = currentView
      originalSettings.value = cloneSettings(currentView.settings)
      originalPrinterId.value = currentView.job.printer_id || ''
      selectedPrinterId.value = currentView.job.printer_id || selectedPrinterId.value
      confirmKey.value = crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random()
    }
    if (!confirmKey.value) confirmKey.value = crypto.randomUUID()
    const v = await confirmJob(token.value, currentView.job.id, currentView.revision, confirmKey.value)
    applyJobView(v)
    successMsg.value = 'Печать подтверждена. Задание появится в очереди на ПК.'
    window.Telegram?.WebApp?.HapticFeedback?.notificationOccurred?.('success')
    setTimeout(() => { window.Telegram?.WebApp?.close?.() }, 500)
  } catch (e) {
    await handleCommonError(e)
  } finally {
    busy.value = false
  }
}

async function onDelete() {
  if (!view.value) return
  const id = view.value.job.id
  const doDelete = async () => {
    busy.value = true
    errorMsg.value = ''
    try {
      await deleteJob(token.value, id)
      jobs.value = jobs.value.filter((j) => j.id !== id)
      view.value = null
      settings.value = null
      currentJobId.value = ''
      const next = pickDefaultJob()
      if (next) { currentJobId.value = next; await loadJob(next) } else { successMsg.value = 'Задание удалено.' }
    } catch (e) {
      await handleCommonError(e)
    } finally {
      busy.value = false
    }
  }
  const msg = 'Удалить задание? Файл будет удалён без печати.'
  if (window.Telegram?.WebApp?.showConfirm) {
    window.Telegram.WebApp.showConfirm(msg, (ok) => { if (ok) void doDelete() })
  } else if (window.confirm(msg)) {
    await doDelete()
  }
}

function loadPreview(): Promise<ArrayBuffer> {
  if (!view.value) return Promise.reject(new Error('no job'))
  return fetchPreview(token.value, view.value.job.id)
}

function formatDate(iso?: string): string {
  if (!iso) return ''
  try { return new Date(iso).toLocaleString('ru-RU', { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' }) } catch { return iso }
}

function printerOptionLabel(p: PublishedPrinter): string {
  const offline = p.pc_status !== 'online' ? ' · ПК офлайн' : ''
  const pstate = p.printer_status && p.printer_status !== 'ready' ? ` · ${p.printer_status}` : ''
  const unusable = !hasUsableCapabilities(p.capabilities) ? ' · настройка недоступна' : ''
  return `${p.printer_name} — ${p.pc_name}${offline}${pstate}${unusable}`
}

function statusLabel(status: string): string { return STATUS_LABELS[status] || status }

onMounted(() => { void init() })
</script>

<template>
  <div class="app">
    <header class="topbar">
      <div>
        <h1>Печать документов</h1>
        <p v-if="user" class="who">{{ user.first_name || user.username || 'Пользователь' }}</p>
      </div>
    </header>

    <main class="content">
      <section v-if="stage === 'loading'" class="card state">Загрузка…</section>
      <section v-else-if="stage === 'auth-error'" class="card state error">
        <h2>Вход недоступен</h2>
        <p>{{ authError }}</p>
      </section>
      <section v-else-if="stage === 'pending'" class="card state">
        <h2>Ожидает одобрения</h2>
        <p>{{ authError || 'Заявка на доступ отправлена администратору. Ожидайте одобрения.' }}</p>
      </section>
      <section v-else-if="stage === 'blocked'" class="card state error">
        <h2>Доступ заблокирован</h2>
        <p>{{ authError || 'Ваш доступ заблокирован администратором.' }}</p>
      </section>

      <template v-else>
        <div v-if="jobs.length > 1" class="jobs-strip">
          <span class="strip-label">Мои задания:</span>
          <button
            v-for="j in jobs.slice(0, 8)" :key="j.id" type="button"
            class="job-chip" :class="{ active: j.id === currentJobId }"
            @click="selectJob(j.id)"
          >
            {{ j.source_filename }} · {{ statusLabel(j.status) }}
          </button>
        </div>

        <div v-if="errorMsg" class="banner error">
          <span>{{ errorMsg }}</span>
          <button type="button" @click="errorMsg = ''">×</button>
        </div>
        <div v-if="successMsg" class="banner success">{{ successMsg }}</div>

        <section v-if="loadingJob" class="card state">Загрузка задания…</section>
        <section v-else-if="!view" class="card state">
          <p>Нет доступных заданий. Отправьте документ или текст боту в Telegram.</p>
        </section>
        <template v-else>
          <section class="card job-head">
            <div class="job-title-row">
              <h2>{{ view.job.source_filename }}</h2>
              <span class="badge" :class="'st-' + view.status">{{ statusLabel(view.status) }}</span>
            </div>
            <div class="job-meta">
              <span>{{ view.job.page_count }} стр.</span>
              <span v-if="view.job.settings_owner === 'pc'" class="owner-pc">Настройки на ПК</span>
              <span v-else class="owner-tg">Настройки в Telegram</span>
              <span>до {{ formatDate(view.job.expires_at) }}</span>
            </div>
            <p v-if="!editable && blockMessage" class="block-note">{{ blockMessage }}</p>
            <p v-if="view.job.sync_conflict" class="conflict-note">⚠ Обнаружен конфликт версий при офлайн-изменениях. Сверьте настройки на ПК.</p>
            <p v-if="view.job.status === 'failed'" class="fail-note">Печать завершилась ошибкой. Исправьте настройки на ПК и запустите печать вручную.</p>
            <p v-if="view.status === 'completed'" class="block-note">Система печати ПК завершила обработку задания.</p>
          </section>

          <div class="layout">
            <section class="card settings-card">
              <h3>Принтер и настройки</h3>
              <div v-if="editable" class="field">
                <label for="printer-select">Принтер</label>
                <select id="printer-select" v-model="selectedPrinterId" :disabled="busy || printers.length === 0" @change="onPrinterChange">
                  <option v-if="!selectedPrinterId" value="" disabled>Выберите принтер</option>
                  <option v-for="p in printers" :key="p.printer_id" :value="p.printer_id">{{ printerOptionLabel(p) }}</option>
                </select>
                <small v-if="!printers.length" class="hint">Нет опубликованных принтеров. Настройте публикацию принтера на ПК.</small>
                <small v-else-if="selectedPrinter && selectedPrinter.pc_status !== 'online'" class="hint warn">
                  ПК сейчас офлайн. Задание сохранится и будет доставлено после подключения ПК.
                </small>
              </div>
              <div v-else-if="selectedPrinter" class="field">
                <label>Принтер</label>
                <div class="readonly-value">{{ printerOptionLabel(selectedPrinter) }}</div>
              </div>

              <div v-if="selectedPrinter && !selectedPrinterUsable" class="banner error">
                Не удалось получить возможности драйвера для выбранного принтера. Настройка из Telegram недоступна — выберите другой принтер или настройте печать на ПК.
              </div>

              <div v-if="resetNotice.length" class="banner info">
                Часть настроек сброшена для выбранного принтера: {{ resetNotice.join(', ') }}. Проверьте параметры перед печатью.
              </div>

              <div v-if="settings && selectedPrinter && selectedPrinterUsable" class="summary-line">
                <span>Страниц к печати: <b>{{ selectedPages }}</b></span>
                <span v-if="physicalSheets !== null">≈ листов: <b>{{ physicalSheets }}</b> (оценка)</span>
              </div>

              <PrintSettingsForm
                v-if="settings && selectedPrinter && selectedPrinterUsable"
                :capabilities="selectedPrinter.capabilities"
                :model-value="settings"
                :page-count="view.job.page_count"
                :disabled="!editable || busy"
                @update:model-value="onSettingsUpdate"
              />
              <div v-else-if="!selectedPrinter" class="muted">Выберите опубликованный принтер, чтобы увидеть доступные настройки.</div>

              <div v-if="editable" class="actions">
                <button type="button" class="btn secondary" :disabled="!dirty || busy || !selectedPrinter || !selectedPrinterUsable || formErrors.length > 0" @click="onSave">
                  Сохранить настройки
                </button>
                <button type="button" class="btn primary" :disabled="!canConfirm" @click="onConfirm">
                  {{ busy ? 'Отправка…' : 'Подтвердить печать' }}
                </button>
              </div>
              <div v-if="editable && view.job.status === 'awaiting_configuration' && !dirty" class="hint-block">
                Проверьте настройки и нажмите «Подтвердить печать». Печать начнётся только после нажатия «Напечатать» на ПК.
              </div>
              <div class="actions delete-row">
                <button v-if="!view.job.pc_received_at && editable" type="button" class="btn danger-link" :disabled="busy" @click="onDelete">
                  Удалить задание
                </button>
                <span v-else-if="view.job.pc_received_at" class="muted small">После получения задания ПК удалить его можно только на ПК.</span>
              </div>
            </section>

            <section v-if="canPreview" class="card preview-card">
              <PdfPreview :load="loadPreview" :refresh-key="view.revision" label="Предпросмотр документа" @loaded="previewPages = $event" />
              <small v-if="previewPages" class="hint">PDF содержит {{ previewPages }} стр. Это тот же файл, который будет передан на печать.</small>
            </section>
          </div>
        </template>
      </template>
    </main>
  </div>
</template>

<style scoped>
.app { min-height: 100vh; padding-bottom: 28px; }
.topbar { padding: 14px 16px 8px; }
.topbar h1 { margin: 0; font-size: 19px; font-weight: 700; }
.who { margin: 2px 0 0; font-size: 12px; color: #718096; }
.content { padding: 8px 12px; display: flex; flex-direction: column; gap: 12px; max-width: 900px; margin: 0 auto; }
.card { background: var(--tg-theme-secondary-bg-color, #fff); border-radius: 14px; padding: 14px; box-shadow: 0 1px 4px rgba(15, 23, 42, .06); }
.state { padding: 28px 16px; text-align: center; color: #4a5568; }
.state.error { color: #c53030; }
.state h2 { margin: 0 0 8px; font-size: 18px; }
.jobs-strip { display: flex; gap: 6px; overflow-x: auto; padding-bottom: 2px; align-items: center; }
.strip-label { font-size: 12px; color: #718096; white-space: nowrap; }
.job-chip { border: 1px solid #cbd5e0; background: #fff; color: #2d3748; border-radius: 999px; padding: 5px 10px; font-size: 12px; white-space: nowrap; cursor: pointer; }
.job-chip.active { background: #2b6cb0; border-color: #2b6cb0; color: #fff; }
.job-head { display: flex; flex-direction: column; gap: 6px; }
.job-title-row { display: flex; align-items: flex-start; justify-content: space-between; gap: 10px; }
.job-title-row h2 { margin: 0; font-size: 17px; word-break: break-word; }
.job-meta { display: flex; flex-wrap: wrap; gap: 8px; font-size: 12px; color: #718096; align-items: center; }
.owner-pc { color: #975a16; font-weight: 600; }
.owner-tg { color: #2b6cb0; font-weight: 600; }
.badge { font-size: 12px; font-weight: 600; padding: 3px 8px; border-radius: 999px; background: #edf2f7; color: #4a5568; white-space: nowrap; }
.st-completed { background: #c6f6d5; color: #22543d; }
.st-failed { background: #fed7d7; color: #822727; }
.st-awaiting_configuration { background: #fefcbf; color: #744210; }
.st-queued, .st-received { background: #bee3f8; color: #2a4365; }
.st-printing { background: #e9d8fd; color: #44337a; }
.block-note, .conflict-note, .fail-note { margin: 2px 0 0; font-size: 13px; padding: 8px 10px; border-radius: 8px; }
.block-note { background: #edf2f7; color: #4a5568; }
.conflict-note { background: #feebc8; color: #7b341e; }
.fail-note { background: #fed7d7; color: #822727; }
.layout { display: grid; grid-template-columns: 1fr; gap: 12px; }
@media (min-width: 760px) { .layout { grid-template-columns: 1.15fr .85fr; align-items: start; } }
.settings-card h3 { margin: 0 0 10px; font-size: 16px; }
.field { display: flex; flex-direction: column; gap: 4px; margin-bottom: 10px; }
.field label { font-size: 13px; font-weight: 500; color: #4a5568; }
.field select { padding: 10px; border: 1px solid #cbd5e0; border-radius: 8px; font-size: 14px; min-height: 40px; width: 100%; background: #fff; color: #1a202c; }
.readonly-value { font-size: 14px; color: #2d3748; padding: 8px 10px; background: #f7fafc; border-radius: 8px; }
.hint { font-size: 12px; color: #718096; margin-top: 4px; }
.hint.warn { color: #975a16; }
.hint-block { margin-top: 10px; font-size: 12px; color: #4a5568; background: #f7fafc; padding: 8px 10px; border-radius: 8px; }
.muted { color: #718096; font-size: 13px; }
.small { font-size: 12px; }
.banner { display: flex; justify-content: space-between; gap: 8px; border-radius: 10px; padding: 10px 12px; font-size: 13px; }
.banner.error { background: #fed7d7; color: #822727; }
.banner.success { background: #c6f6d5; color: #22543d; }
.banner.info { background: #feebc8; color: #7b341e; margin: 8px 0; }
.banner button { background: none; border: none; font-size: 18px; line-height: 1; cursor: pointer; color: inherit; }
.summary-line { display: flex; flex-wrap: wrap; gap: 12px; font-size: 13px; color: #4a5568; margin-bottom: 10px; }
.actions { display: flex; gap: 8px; flex-wrap: wrap; margin-top: 14px; }
.btn { border: none; border-radius: 10px; padding: 11px 14px; font-size: 14px; font-weight: 600; cursor: pointer; min-height: 42px; }
.btn.primary { background: #2b6cb0; color: #fff; flex: 1; }
.btn.secondary { background: #e2e8f0; color: #2d3748; flex: 1; }
.btn:disabled { opacity: .5; cursor: default; }
.delete-row { margin-top: 8px; }
.btn.danger-link { background: none; color: #c53030; padding: 6px 0; min-height: 0; font-weight: 500; }
.preview-card { display: flex; flex-direction: column; gap: 8px; }
</style>
