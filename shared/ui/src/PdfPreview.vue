<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import * as pdfjsLib from 'pdfjs-dist'
import workerUrl from 'pdfjs-dist/build/pdf.worker.min.mjs?url'

pdfjsLib.GlobalWorkerOptions.workerSrc = workerUrl

const props = withDefaults(defineProps<{
  load: () => Promise<ArrayBuffer | Uint8Array>
  label?: string
  refreshKey?: string | number
}>(), { label: 'Предпросмотр PDF', refreshKey: 0 })

const emit = defineEmits<{ (e: 'loaded', pageCount: number): void }>()

const canvas = ref<HTMLCanvasElement | null>(null)
const page = ref(1)
const pageCount = ref(0)
const loading = ref(false)
const error = ref('')
let doc: any = null
let renderTask: any = null
let loadSeq = 0

async function openPdf() {
  const seq = ++loadSeq
  loading.value = true
  error.value = ''
  try {
    if (renderTask) { try { renderTask.cancel() } catch { /* ignore */ } renderTask = null }
    if (doc) { try { await doc.destroy() } catch { /* ignore */ } doc = null }
    const raw = await props.load()
    if (seq !== loadSeq) return
    const data = raw instanceof Uint8Array ? raw : new Uint8Array(raw)
    doc = await pdfjsLib.getDocument({ data }).promise
    if (seq !== loadSeq) { try { await doc.destroy() } catch { /* ignore */ } doc = null; return }
    pageCount.value = doc.numPages
    page.value = 1
    emit('loaded', doc.numPages)
    await renderPage()
  } catch (e: any) {
    if (seq === loadSeq) {
      error.value = 'Не удалось загрузить предпросмотр PDF'
      pageCount.value = 0
      console.warn('pdf preview failed', e?.message || e)
    }
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

async function renderPage() {
  if (!doc || !canvas.value) return
  const p = await doc.getPage(page.value)
  if (!canvas.value) return
  const viewportBase = p.getViewport({ scale: 1 })
  const containerWidth = Math.max(240, canvas.value.parentElement?.clientWidth || 360)
  const scale = Math.min(2.2, (containerWidth - 8) / viewportBase.width)
  const viewport = p.getViewport({ scale })
  const c = canvas.value
  const dpr = window.devicePixelRatio || 1
  c.width = Math.floor(viewport.width * dpr)
  c.height = Math.floor(viewport.height * dpr)
  c.style.width = `${Math.floor(viewport.width)}px`
  c.style.height = `${Math.floor(viewport.height)}px`
  const ctx = c.getContext('2d')
  if (!ctx) return
  if (renderTask) { try { renderTask.cancel() } catch { /* ignore */ } }
  const task = p.render({
    canvasContext: ctx,
    viewport,
    transform: dpr !== 1 ? [dpr, 0, 0, dpr, 0, 0] : undefined,
  })
  renderTask = task
  try {
    await task.promise
  } catch (e: any) {
    if (e?.name !== 'RenderingCancelledException') throw e
  }
}

function prev() { if (page.value > 1) { page.value--; void renderPage() } }
function next() { if (page.value < pageCount.value) { page.value++; void renderPage() } }

watch(() => [props.refreshKey, props.load], () => { void openPdf() }, { immediate: true })

onBeforeUnmount(() => {
  loadSeq++
  if (renderTask) { try { renderTask.cancel() } catch { /* ignore */ } }
  if (doc) { try { doc.destroy() } catch { /* ignore */ } }
})
</script>

<template>
  <div class="pdf-preview">
    <div class="pdf-toolbar">
      <span class="pdf-label">{{ label }}</span>
      <span v-if="pageCount" class="pdf-meta">Страница {{ page }} из {{ pageCount }}</span>
      <span class="pdf-spacer" />
      <button type="button" :disabled="page <= 1 || loading" @click="prev">‹</button>
      <button type="button" :disabled="page >= pageCount || loading" @click="next">›</button>
    </div>
    <div class="pdf-canvas-wrap">
      <div v-if="loading" class="pdf-state">Загрузка PDF…</div>
      <div v-else-if="error" class="pdf-state error">{{ error }}</div>
      <canvas v-show="!loading && !error && pageCount > 0" ref="canvas" />
    </div>
  </div>
</template>

<style scoped>
.pdf-preview { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.pdf-toolbar { display: flex; align-items: center; gap: 6px; font-size: 13px; color: #4a5568; }
.pdf-label { font-weight: 600; }
.pdf-meta { color: #718096; }
.pdf-spacer { flex: 1; }
.pdf-toolbar button { border: 1px solid #cbd5e0; background: #fff; border-radius: 6px; width: 30px; height: 28px; font-size: 18px; line-height: 1; cursor: pointer; color: #2d3748; }
.pdf-toolbar button:disabled { opacity: .4; cursor: default; }
.pdf-canvas-wrap { position: relative; background: #e2e8f0; border-radius: 8px; padding: 4px; min-height: 160px; display: flex; justify-content: center; overflow: auto; max-height: 70vh; }
.pdf-canvas-wrap canvas { display: block; background: #fff; box-shadow: 0 1px 6px rgba(0,0,0,.15); max-width: 100%; height: auto !important; }
.pdf-state { padding: 32px 12px; color: #4a5568; font-size: 13px; }
.pdf-state.error { color: #c53030; }
</style>
