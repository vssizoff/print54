<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { PrintSettings, PrinterCapabilities } from './types'
import {
  COLOR_LABELS, DUPLEX_LABELS, ORIENTATION_LABELS, PARITY_LABELS, SCALING_LABELS,
  cloneSettings, parsePagesInput, serializePages, validateSettings,
} from './validation'

const props = withDefaults(defineProps<{
  capabilities: PrinterCapabilities
  modelValue: PrintSettings
  pageCount?: number
  disabled?: boolean
}>(), { pageCount: 0, disabled: false })

const emit = defineEmits<{
  (e: 'update:modelValue', value: PrintSettings): void
}>()

const pagesText = ref('')
const pagesError = ref('')
const local = computed(() => props.modelValue)

watch(() => props.modelValue.pages, (p) => {
  pagesText.value = serializePages(p)
}, { immediate: true, deep: true })

watch(() => props.modelValue.pages.mode, (mode) => {
  if (mode === 'all') { pagesText.value = ''; pagesError.value = '' }
})

function update(patch: Partial<PrintSettings>) {
  const next = cloneSettings(props.modelValue)
  Object.assign(next, patch)
  emit('update:modelValue', next)
}

function updateVendor(id: string, raw: string | boolean, type: string) {
  let value: unknown = raw
  if (type === 'integer') value = Number.parseInt(String(raw), 10)
  else if (type === 'number') value = Number.parseFloat(String(raw))
  else if (type === 'boolean') value = Boolean(raw)
  const vendor = { ...(props.modelValue.vendor_options || {}), [id]: value }
  update({ vendor_options: vendor })
}

function onPagesModeChange(v: string) {
  pagesError.value = ''
  if (v === 'all') {
    pagesText.value = ''
    update({ pages: { mode: 'all', ranges: [] } })
  } else {
    update({ pages: { mode: 'ranges', ranges: props.modelValue.pages.ranges?.length ? props.modelValue.pages.ranges : [{ from: 1, to: props.pageCount > 0 ? Math.min(1, props.pageCount) : 1 }] } })
    pagesText.value = serializePages(props.modelValue.pages)
  }
}

function onPagesInput() {
  const parsed = parsePagesInput(pagesText.value, props.pageCount)
  pagesError.value = parsed.error || ''
  if (!parsed.error) {
    update({ pages: parsed.pages })
  } else if (!pagesText.value.trim()) {
    update({ pages: { mode: 'all', ranges: [] } })
  }
}

const caps = computed(() => props.capabilities?.standard || ({} as PrinterCapabilities['standard']))
const arr = <T,>(v: T[] | null | undefined): T[] => (Array.isArray(v) ? v : [])
const mediaSizes = computed(() => arr(caps.value.media_sizes))
const duplexModes = computed(() => arr(caps.value.duplex_modes))
const colorModes = computed(() => arr(caps.value.color_modes))
const orientations = computed(() => {
  const list = arr(caps.value.orientations)
  return list.length ? list : ['auto', 'portrait', 'landscape']
})
const scalings = computed(() => {
  const list = arr(caps.value.scalings)
  return list.length ? list : ['actual', 'fit']
})
const nupOptions = computed(() => {
  const list = arr(caps.value.n_up_values)
  const set = new Set<number>([1, ...list.filter((n) => n > 0)])
  return Array.from(set).sort((a, b) => a - b)
})
const maxCopies = computed(() => (Number(caps.value.max_copies) > 0 ? Number(caps.value.max_copies) : 999))
const vendorAll = computed(() => arr(props.capabilities?.vendor_options).filter((v) => v.available !== false && v.editable !== false))
const vendorMain = computed(() => vendorAll.value.filter((v) => !v.advanced))
const vendorAdvanced = computed(() => vendorAll.value.filter((v) => v.advanced))
const errors = computed(() => validateSettings(props.capabilities, props.modelValue, props.pageCount))

function optionLabel(id: string, labels: Record<string, string>): string {
  return labels[id] || id
}
</script>

<template>
  <div class="ps-form" :class="{ disabled }">
    <div class="ps-grid">
      <label class="ps-field">
        <span>Копии</span>
        <input
          type="number" min="1" :max="maxCopies" :disabled="disabled"
          :value="local.copies"
          @input="update({ copies: Math.max(1, Math.min(maxCopies, Number(($event.target as HTMLInputElement).value) || 1)) })"
        />
      </label>

      <label class="ps-field">
        <span>Формат бумаги</span>
        <select :disabled="disabled" :value="local.media_size_id" @change="update({ media_size_id: ($event.target as HTMLSelectElement).value })">
          <option v-for="m in mediaSizes" :key="m.id" :value="m.id">{{ m.label || m.id }}</option>
        </select>
      </label>

      <label class="ps-field">
        <span>Двусторонняя печать</span>
        <select :disabled="disabled || duplexModes.length <= 1" :value="local.duplex" @change="update({ duplex: ($event.target as HTMLSelectElement).value })">
          <option v-for="d in duplexModes" :key="d" :value="d">{{ DUPLEX_LABELS[d] || d }}</option>
        </select>
      </label>

      <label class="ps-field">
        <span>Цвет</span>
        <select :disabled="disabled || colorModes.length <= 1" :value="local.color_mode" @change="update({ color_mode: ($event.target as HTMLSelectElement).value })">
          <option v-for="c in colorModes" :key="c" :value="c">{{ COLOR_LABELS[c] || c }}</option>
        </select>
      </label>

      <label class="ps-field">
        <span>Ориентация</span>
        <select :disabled="disabled" :value="local.orientation" @change="update({ orientation: ($event.target as HTMLSelectElement).value })">
          <option v-for="o in orientations" :key="o" :value="o">{{ ORIENTATION_LABELS[o] || o }}</option>
        </select>
      </label>

      <label class="ps-field">
        <span>Страниц на листе (N-up)</span>
        <select :disabled="disabled || nupOptions.length <= 1" :value="local.n_up" @change="update({ n_up: Number(($event.target as HTMLSelectElement).value) })">
          <option v-for="n in nupOptions" :key="n" :value="n">{{ n }}</option>
        </select>
      </label>

      <label class="ps-field">
        <span>Страницы</span>
        <select :disabled="disabled" :value="local.pages.mode === 'ranges' ? 'ranges' : 'all'" @change="onPagesModeChange(($event.target as HTMLSelectElement).value)">
          <option value="all">Все страницы</option>
          <option value="ranges">Диапазоны</option>
        </select>
      </label>

      <label v-if="local.pages.mode === 'ranges'" class="ps-field">
        <span>Диапазоны (например, 1-3, 5)</span>
        <input
          type="text" inputmode="numeric" :disabled="disabled"
          :value="pagesText" placeholder="1-3, 5"
          @input="pagesText = ($event.target as HTMLInputElement).value; onPagesInput()"
        />
        <small v-if="pagesError" class="ps-error">{{ pagesError }}</small>
      </label>
    </div>

    <details class="ps-advanced" :open="false">
      <summary>Дополнительно</summary>
      <div class="ps-grid">
        <label class="ps-field">
          <span>Масштабирование</span>
          <select :disabled="disabled || scalings.length <= 1" :value="local.scaling" @change="update({ scaling: ($event.target as HTMLSelectElement).value })">
            <option v-for="sc in scalings" :key="sc" :value="sc">{{ SCALING_LABELS[sc] || sc }}</option>
          </select>
        </label>

        <label v-if="arr(caps.qualities).length" class="ps-field">
          <span>Качество</span>
          <select :disabled="disabled" :value="local.quality_id || ''" @change="update({ quality_id: ($event.target as HTMLSelectElement).value || null })">
            <option v-for="q in arr(caps.qualities)" :key="q.id" :value="q.id">{{ q.label || q.id }}</option>
          </select>
        </label>

        <label v-if="arr(caps.input_trays).length" class="ps-field">
          <span>Лоток</span>
          <select :disabled="disabled" :value="local.input_tray_id || ''" @change="update({ input_tray_id: ($event.target as HTMLSelectElement).value || null })">
            <option v-for="t in arr(caps.input_trays)" :key="t.id" :value="t.id">{{ t.label || t.id }}</option>
          </select>
        </label>

        <label class="ps-field">
          <span>Чётность страниц</span>
          <select :disabled="disabled" :value="local.page_parity" @change="update({ page_parity: ($event.target as HTMLSelectElement).value })">
            <option v-for="(label, key) in PARITY_LABELS" :key="key" :value="key">{{ label }}</option>
          </select>
        </label>

        <label class="ps-check">
          <input type="checkbox" :disabled="disabled" :checked="local.reverse_order" @change="update({ reverse_order: ($event.target as HTMLInputElement).checked })" />
          <span>Обратный порядок страниц</span>
        </label>

        <label class="ps-check">
          <input type="checkbox" :disabled="disabled" :checked="local.collate" @change="update({ collate: ($event.target as HTMLInputElement).checked })" />
          <span>Сортировка копий (collate)</span>
        </label>

        <label v-for="v in vendorMain" :key="v.id" class="ps-field" :class="{ wide: v.type === 'string' }">
          <span>{{ v.label }}</span>
          <input v-if="v.type === 'boolean'" type="checkbox" :disabled="disabled" :checked="Boolean(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).checked, v.type)" />
          <select v-else-if="v.type === 'enum'" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLSelectElement).value, v.type)">
            <option v-for="opt in v.values || []" :key="opt.id" :value="opt.id">{{ opt.label || opt.id }}</option>
          </select>
          <input v-else-if="v.type === 'integer' || v.type === 'number'" type="number" :min="v.min" :max="v.max" :step="v.type === 'integer' ? 1 : 'any'" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).value, v.type)" />
          <input v-else type="text" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).value, v.type)" />
        </label>
      </div>

      <div v-if="vendorAdvanced.length" class="ps-subadvanced">
        <h4>Параметры драйвера</h4>
        <div class="ps-grid">
          <label v-for="v in vendorAdvanced" :key="v.id" class="ps-field">
            <span>{{ v.label }}<template v-if="v.group"> · {{ v.group }}</template></span>
            <input v-if="v.type === 'boolean'" type="checkbox" :disabled="disabled" :checked="Boolean(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).checked, v.type)" />
            <select v-else-if="v.type === 'enum'" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLSelectElement).value, v.type)">
              <option v-for="opt in v.values || []" :key="opt.id" :value="opt.id">{{ opt.label || opt.id }}</option>
            </select>
            <input v-else-if="v.type === 'integer' || v.type === 'number'" type="number" :min="v.min" :max="v.max" :step="v.type === 'integer' ? 1 : 'any'" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).value, v.type)" />
            <input v-else type="text" :disabled="disabled" :value="String(local.vendor_options?.[v.id] ?? v.default)" @change="updateVendor(v.id, ($event.target as HTMLInputElement).value, v.type)" />
          </label>
        </div>
      </div>
    </details>

    <ul v-if="errors.length" class="ps-errors">
      <li v-for="e in errors" :key="e">{{ e }}</li>
    </ul>
  </div>
</template>

<style scoped>
.ps-form { display: flex; flex-direction: column; gap: 12px; }
.ps-form.disabled { opacity: .75; }
.ps-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 10px 12px; }
.ps-field { display: flex; flex-direction: column; gap: 4px; font-size: 13px; color: var(--ps-label, #4a5568); }
.ps-field > span { font-weight: 500; }
.ps-field input[type="checkbox"] { width: 20px; height: 20px; align-self: flex-start; }
.ps-field input, .ps-field select { padding: 9px 10px; border: 1px solid var(--ps-border, #cbd5e0); border-radius: 8px; font-size: 14px; background: #fff; color: #1a202c; min-height: 38px; box-sizing: border-box; width: 100%; }
.ps-check { display: flex; align-items: center; gap: 8px; font-size: 13px; color: var(--ps-label, #2d3748); align-self: end; min-height: 38px; }
.ps-check input { width: 18px; height: 18px; }
.ps-advanced { border: 1px solid var(--ps-border, #e2e8f0); border-radius: 10px; padding: 8px 12px; background: var(--ps-panel, #f8fafc); }
.ps-advanced summary { cursor: pointer; font-weight: 600; font-size: 14px; color: #2d3748; padding: 4px 0; }
.ps-subadvanced { margin-top: 10px; }
.ps-subadvanced h4 { margin: 0 0 8px; font-size: 13px; color: #4a5568; }
.ps-error { color: #c53030; font-size: 12px; }
.ps-errors { margin: 0; padding-left: 18px; color: #c53030; font-size: 13px; }
</style>
