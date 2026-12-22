import type { PageRange, PagesSpec, PrintSettings, PrinterCapabilities, StandardCapabilities } from './types'

type CapsLike = Partial<PrinterCapabilities> | null | undefined
type StandardLike = Partial<StandardCapabilities>

function standardOf(caps: CapsLike): StandardLike {
  const s = caps && caps.standard
  return s && typeof s === 'object' ? s : {}
}

function list<T>(v: T[] | null | undefined): T[] {
  return Array.isArray(v) ? v : []
}

// A printer is usable in the Mini App only when the service published a
// capability snapshot that contains the core standard options. Failed driver
// reads are stored as zero-value JSON snapshots (with null arrays), so this
// guard must never throw and should gate selection/confirmation.
export function hasUsableCapabilities(caps: CapsLike): boolean {
  if (!caps || caps.schema_version !== 1 || !(caps.adapter || '').trim()) return false
  const s = standardOf(caps)
  return list(s.media_sizes).length > 0 && list(s.duplex_modes).length > 0 && list(s.color_modes).length > 0
}

export function defaultSettingsForCapabilities(caps: CapsLike): PrintSettings {
  const d = caps?.defaults || ({} as PrinterCapabilities['defaults'])
  const s = standardOf(caps)
  const first = <T>(arr: T[] | null | undefined, fallback: T): T => {
    const items = list(arr)
    return items.length > 0 ? items[0] : fallback
  }
  const mediaSizes = list(s.media_sizes)
  const orientations = list(s.orientations)
  const scalings = list(s.scalings)
  const qualities = list(s.qualities)
  const trays = list(s.input_trays)
  const rawMaxCopies = Number(s.max_copies)
  const maxCopies = Number.isFinite(rawMaxCopies) && rawMaxCopies > 0 ? rawMaxCopies : 99
  const media = first(mediaSizes.map((m) => m.id), 'iso_a4_210x297mm')
  const vendor: Record<string, unknown> = {}
  for (const v of list(caps?.vendor_options)) {
    if (v.available !== false) vendor[v.id] = v.default
  }
  return {
    copies: clamp(d.copies ?? 1, 1, maxCopies),
    pages: { mode: 'all', ranges: [] },
    orientation: d.orientation || (orientations.includes('auto') ? 'auto' : first(orientations, 'auto')),
    duplex: d.duplex || first(s.duplex_modes, 'one-sided'),
    color_mode: d.color_mode || first(s.color_modes, 'monochrome'),
    media_size_id: d.media_size_id || media,
    scaling: d.scaling || (scalings.length ? first(scalings, 'actual') : 'actual'),
    quality_id: d.quality_id ?? (qualities.length ? qualities[0].id : null),
    input_tray_id: d.input_tray_id ?? (trays.length ? trays[0].id : null),
    n_up: d.n_up ?? 1,
    page_parity: 'all',
    reverse_order: false,
    collate: d.collate ?? true,
    vendor_options: vendor,
  }
}

function clamp(n: number, lo: number, hi: number): number {
  if (!Number.isFinite(n)) return lo
  return Math.min(hi, Math.max(lo, Math.trunc(n)))
}

export function cloneSettings(s: PrintSettings): PrintSettings {
  return JSON.parse(JSON.stringify(s)) as PrintSettings
}

// Mirrors contracts.ResetUnsupportedSettings: unsupported values fall back to
// the new printer defaults and are reported so the UI can explain the reset.
export function resetUnsupportedSettings(old: PrintSettings, caps: CapsLike): { settings: PrintSettings; reset: string[] } {
  const def = defaultSettingsForCapabilities(caps)
  const out = cloneSettings(old)
  out.vendor_options = {}
  const reset: string[] = []
  const st = standardOf(caps)
  const mediaSizes = list(st.media_sizes)
  const qualities = list(st.qualities)
  const trays = list(st.input_trays)
  const nUpValues = list(st.n_up_values)
  const vendorSchemas = list(caps?.vendor_options)
  const hasStr = (v: string, arr: string[] | undefined) => !arr || arr.length === 0 || arr.includes(v)
  if (!hasStr(out.orientation, list(st.orientations))) { out.orientation = def.orientation; reset.push('orientation') }
  if (!hasStr(out.duplex, list(st.duplex_modes))) { out.duplex = def.duplex; reset.push('duplex') }
  if (!hasStr(out.color_mode, list(st.color_modes))) { out.color_mode = def.color_mode; reset.push('color_mode') }
  if (!mediaSizes.some((m) => m.id === out.media_size_id)) { out.media_size_id = def.media_size_id; reset.push('media_size_id') }
  if (!hasStr(out.scaling, list(st.scalings))) { out.scaling = def.scaling; reset.push('scaling') }
  if (!qualities.length) {
    if (out.quality_id !== null && out.quality_id !== undefined) reset.push('quality_id')
    out.quality_id = def.quality_id
  } else if (!out.quality_id || !qualities.some((q) => q.id === out.quality_id)) {
    out.quality_id = def.quality_id
    reset.push('quality_id')
  }
  if (out.input_tray_id && !trays.some((t) => t.id === out.input_tray_id)) {
    out.input_tray_id = def.input_tray_id
    reset.push('input_tray_id')
  }
  if (out.n_up !== 1 && !nUpValues.includes(out.n_up)) { out.n_up = def.n_up; reset.push('n_up') }
  if (!['all', 'odd', 'even'].includes(out.page_parity)) { out.page_parity = 'all'; reset.push('page_parity') }
  const rawMaxCopies = Number(st.max_copies)
  const maxCopies = Number.isFinite(rawMaxCopies) && rawMaxCopies > 0 ? rawMaxCopies : 999
  if (out.copies < 1 || out.copies > maxCopies) { out.copies = def.copies; reset.push('copies') }
  for (const [k, v] of Object.entries(old.vendor_options || {})) {
    const schema = vendorSchemas.find((x) => x.id === k)
    if (!schema || schema.available === false || schema.editable === false || !vendorValueValid(schema, v)) {
      reset.push('vendor_options.' + k)
      continue
    }
    out.vendor_options[k] = v
  }
  for (const schema of vendorSchemas) {
    if (schema.available === false) continue
    if (!(schema.id in out.vendor_options)) out.vendor_options[schema.id] = schema.default
  }
  return { settings: out, reset }
}

function vendorValueValid(schema: { type: string; values?: { id: string }[]; min?: number; max?: number }, v: unknown): boolean {
  switch (schema.type) {
    case 'boolean': return typeof v === 'boolean'
    case 'enum': return typeof v === 'string' && !!schema.values?.some((x) => x.id === v)
    case 'integer': return typeof v === 'number' && Number.isInteger(v) && (schema.min === undefined || v >= schema.min) && (schema.max === undefined || v <= schema.max)
    case 'number': return typeof v === 'number' && Number.isFinite(v) && (schema.min === undefined || v >= schema.min) && (schema.max === undefined || v <= schema.max)
    case 'string': return typeof v === 'string'
    default: return false
  }
}

export function serializePages(pages: PagesSpec): string {
  if (!pages || pages.mode !== 'ranges') return ''
  return (pages.ranges || []).map((r) => (r.from === r.to ? String(r.from) : `${r.from}-${r.to}`)).join(', ')
}

export function parsePagesInput(text: string, pageCount?: number): { pages: PagesSpec; error?: string } {
  const trimmed = text.trim()
  if (!trimmed) return { pages: { mode: 'all', ranges: [] } }
  const ranges: PageRange[] = []
  for (const rawPart of trimmed.split(',')) {
    const part = rawPart.trim()
    if (!part) return { pages: { mode: 'all', ranges: [] }, error: 'Пустой диапазон страниц' }
    const m = /^(\d+)(?:\s*-\s*(\d+))?$/.exec(part)
    if (!m) return { pages: { mode: 'all', ranges: [] }, error: `Некорректный диапазон «${part}»` }
    const from = Number(m[1])
    const to = m[2] ? Number(m[2]) : from
    if (from < 1 || to < from) return { pages: { mode: 'all', ranges: [] }, error: `Некорректный диапазон «${part}»` }
    if (pageCount && pageCount > 0 && to > pageCount) return { pages: { mode: 'all', ranges: [] }, error: `Страница ${to} вне документа (всего ${pageCount})` }
    ranges.push({ from, to })
  }
  return { pages: { mode: 'ranges', ranges } }
}

export function validateSettings(caps: CapsLike, s: PrintSettings, pageCount?: number): string[] {
  if (!hasUsableCapabilities(caps)) {
    return ['Возможности драйвера принтера недоступны. Выберите другой принтер или настройте печать на ПК.']
  }
  const st = standardOf(caps)
  const errors: string[] = []
  const rawMaxCopies = Number(st.max_copies)
  const maxCopies = Number.isFinite(rawMaxCopies) && rawMaxCopies > 0 ? rawMaxCopies : 999
  if (s.copies < 1 || s.copies > maxCopies) errors.push(`Число копий должно быть от 1 до ${maxCopies}`)
  if (s.pages.mode === 'ranges') {
    if (!list(s.pages.ranges).length) errors.push('Укажите диапазоны страниц')
    for (const r of list(s.pages.ranges)) {
      if (r.from < 1 || r.to < r.from || (pageCount && pageCount > 0 && r.to > pageCount)) errors.push('Диапазон страниц вне документа')
    }
  }
  if (!list(st.media_sizes).some((m) => m.id === s.media_size_id)) errors.push('Формат бумаги не поддерживается принтером')
  if (!list(st.duplex_modes).includes(s.duplex)) errors.push('Дуплекс не поддерживается принтером')
  if (!list(st.color_modes).includes(s.color_mode)) errors.push('Цветной режим не поддерживается принтером')
  for (const schema of list(caps?.vendor_options)) {
    if (schema.available === false || schema.editable === false) continue
    if (!vendorValueValid(schema, s.vendor_options?.[schema.id])) errors.push(`Некорректное значение «${schema.label}»`)
  }
  return errors
}

export function selectedPageCount(s: PrintSettings, totalPages: number): number {
  if (s.pages.mode !== 'ranges' || !s.pages.ranges.length) return totalPages
  let n = 0
  for (const r of s.pages.ranges) n += Math.max(0, Math.min(r.to, totalPages) - Math.max(1, r.from) + 1)
  return n
}

// Estimated physical sheets for standard N-up/duplex combinations. We show it
// separately from document pages and label it as an estimate.
export function estimatePhysicalSheets(s: PrintSettings, totalPages: number): number | null {
  const parity = s.page_parity || 'all'
  let pages = selectedPageCount(s, totalPages)
  if (parity === 'odd') pages = Math.ceil(pages / 2)
  if (parity === 'even') pages = Math.floor(pages / 2)
  const nup = s.n_up && s.n_up > 0 ? s.n_up : 1
  let sidesPerSheet = 1
  if (s.duplex === 'two-sided-long-edge' || s.duplex === 'two-sided-short-edge') sidesPerSheet = 2
  const sides = Math.ceil(pages / nup)
  const sheetsPerCopy = Math.ceil(sides / sidesPerSheet)
  const copies = Math.max(1, s.copies || 1)
  const total = sheetsPerCopy * copies
  return Number.isFinite(total) ? total : null
}

export const DUPLEX_LABELS: Record<string, string> = {
  'one-sided': 'Односторонняя',
  'two-sided-long-edge': 'Двусторонняя (по длинному краю)',
  'two-sided-short-edge': 'Двусторонняя (по короткому краю)',
}
export const COLOR_LABELS: Record<string, string> = { monochrome: 'Чёрно-белая', color: 'Цветная' }
export const ORIENTATION_LABELS: Record<string, string> = { auto: 'Авто', portrait: 'Книжная', landscape: 'Альбомная' }
export const SCALING_LABELS: Record<string, string> = { actual: 'Фактический размер', fit: 'По размеру страницы' }
export const PARITY_LABELS: Record<string, string> = { all: 'Все страницы', odd: 'Нечётные', even: 'Чётные' }
export const STATUS_LABELS: Record<string, string> = {
  awaiting_configuration: 'Ожидает настройки',
  queued: 'В очереди',
  received: 'Получено ПК',
  printing: 'Печатается',
  failed: 'Ошибка печати',
  completed: 'Обработано спулером',
  cancelled: 'Отменено',
  deleted_on_pc: 'Удалено на ПК',
  expired: 'Срок хранения истёк',
}
