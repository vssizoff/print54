<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import * as pdfjsLib from 'pdfjs-dist'
import workerUrl from 'pdfjs-dist/build/pdf.worker.min.mjs?url'

pdfjsLib.GlobalWorkerOptions.workerSrc = workerUrl

const props = withDefaults(defineProps<{
  load: () => Promise<ArrayBuffer | Uint8Array>
  label?: string
  refreshKey?: string | number
}>(), { label: 'Предпросмотр PDF', refreshKey: 0 })

const emit = defineEmits<{ (e: 'loaded', pageCount: number): void }>()

const wrap = ref<HTMLDivElement | null>(null)
const canvas = ref<HTMLCanvasElement | null>(null)
const page = ref(1)
const pageCount = ref(0)
const loading = ref(false)
const error = ref('')
let doc: any = null
let renderTask: any = null
let loadSeq = 0
let renderSeq = 0
let resizeObserver: ResizeObserver | null = null
let resizeRaf = 0
let lastWrapWidth = 0

async function openPdf() {
  const seq = ++loadSeq
  renderSeq++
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
  const currentDoc = doc
  const c = canvas.value
  if (!currentDoc || !c) return
  const seq = ++renderSeq
  try {
    const p = await currentDoc.getPage(page.value)
    if (seq !== renderSeq || !canvas.value || !doc) return
    const baseViewport = p.getViewport({ scale: 1 })
    if (!baseViewport.width || !baseViewport.height) return

    // Fit the page inside the preview area while preserving the PDF page's
    // exact aspect ratio. Height is bounded as well so tall pages remain fully
    // visible instead of turning into a very long strip.
    const containerWidth = wrap.value?.clientWidth || 360
    const padding = 16
    const availableWidth = Math.max(120, containerWidth - padding)
    const availableHeight = Math.max(160, window.innerHeight * 0.7 - padding)
    const scale = Math.max(
      0.05,
      Math.min(availableWidth / baseViewport.width, availableHeight / baseViewport.height, 2.2),
    )
    const viewport = p.getViewport({ scale })
    const cv = canvas.value
    if (!cv) return
    const dpr = window.devicePixelRatio || 1
    cv.width = Math.max(1, Math.floor(viewport.width * dpr))
    cv.height = Math.max(1, Math.floor(viewport.height * dpr))
    // Width is explicit; height follows aspect-ratio (also when max-width
    // shrinks the canvas), so the preview can never be stretched or squashed.
    cv.style.width = `${Math.floor(viewport.width)}px`
    cv.style.height = 'auto'
    cv.style.aspectRatio = `${viewport.width} / ${viewport.height}`

    const ctx = cv.getContext('2d')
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
  } catch (e: any) {
    if (seq === renderSeq && e?.name !== 'RenderingCancelledException') {
      console.warn('pdf page render failed', e?.message || e)
    }
  }
}

function scheduleRerender() {
  if (resizeRaf) return
  resizeRaf = requestAnimationFrame(() => {
    resizeRaf = 0
    if (doc && !loading.value) void renderPage()
  })
}

function prev() { if (page.value > 1) { page.value--; void renderPage() } }
function next() { if (page.value < pageCount.value) { page.value++; void renderPage() } }

watch(() => [props.refreshKey, props.load], () => { void openPdf() }, { immediate: true })

onMounted(() => {
  if (wrap.value) lastWrapWidth = wrap.value.clientWidth
  if (typeof ResizeObserver !== 'undefined' && wrap.value) {
    resizeObserver = new ResizeObserver((entries) => {
      const width = Math.floor(entries[0]?.contentRect.width || 0)
      if (!width || width === lastWrapWidth) return
      lastWrapWidth = width
      scheduleRerender()
    })
    resizeObserver.observe(wrap.value)
  }
  window.addEventListener('resize', scheduleRerender)
})

onBeforeUnmount(() => {
  loadSeq++
  renderSeq++
  if (resizeRaf) cancelAnimationFrame(resizeRaf)
  if (resizeObserver) resizeObserver.disconnect()
  window.removeEventListener('resize', scheduleRerender)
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
    <div ref="wrap" class="pdf-canvas-wrap">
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
.pdf-canvas-wrap { position: relative; background: #e2e8f0; border-radius: 8px; padding: 8px; min-height: 160px; display: flex; justify-content: center; align-items: flex-start; overflow: auto; max-height: 70vh; }
.pdf-canvas-wrap canvas { display: block; flex: 0 0 auto; background: #fff; box-shadow: 0 1px 6px rgba(0,0,0,.15); width: auto; height: auto; max-width: 100%; object-fit: contain; }
.pdf-state { padding: 32px 12px; color: #4a5568; font-size: 13px; }
.pdf-state.error { color: #c53030; }
</style>
