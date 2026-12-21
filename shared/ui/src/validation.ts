import type { PageRange, PagesSpec, PrintSettings, PrinterCapabilities } from './types'

export function defaultSettingsForCapabilities(caps: PrinterCapabilities): PrintSettings {
  const d = caps.defaults || {}
  const s = caps.standard || ({} as PrinterCapabilities['standard'])
  const first = <T>(arr: T[] | undefined, fallback: T): T => (arr && arr.length > 0 ? arr[0] : fallback)
  const media = first((s.media_sizes || []).map((m) => m.id), 'iso_a4_210x297mm')
  const orientations = s.orientations || []
  const scalings = s.scalings || []
  const vendor: Record<string, unknown> = {}
  for (const v of caps.vendor_options || []) {
    if (v.available !== false) vendor[v.id] = v.default
  }
  return {
    copies: clamp(d.copies ?? 1, 1, s.max_copies && s.max_copies > 0 ? s.max_copies : 99),
    pages: { mode: 'all', ranges: [] },
    orientation: d.orientation || (orientations.includes('auto') ? 'auto' : first(orientations, 'auto')),
    duplex: d.duplex || first(s.duplex_modes, 'one-sided'),
    color_mode: d.color_mode || first(s.color_modes, 'monochrome'),
    media_size_id: d.media_size_id || media,
    scaling: d.scaling || (scalings.length ? first(scalings, 'actual') : 'actual'),
    quality_id: d.quality_id ?? (s.qualities && s.qualities.length ? s.qualities[0].id : null),
    input_tray_id: d.input_tray_id ?? (s.input_trays && s.input_trays.length ? s.input_trays[0].id : null),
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
export function resetUnsupportedSettings(old: PrintSettings, caps: PrinterCapabilities): { settings: PrintSettings; reset: string[] } {
  const def = defaultSettingsForCapabilities(caps)
  const out = cloneSettings(old)
  out.vendor_options = {}
  const reset: string[] = []
  const hasStr = (v: string, arr: string[] | undefined) => !arr || arr.length === 0 || arr.includes(v)
  if (!hasStr(out.orientation, caps.standard.orientations)) { out.orientation = def.orientation; reset.push('orientation') }
  if (!hasStr(out.duplex, caps.standard.duplex_modes)) { out.duplex = def.duplex; reset.push('duplex') }
  if (!hasStr(out.color_mode, caps.standard.color_modes)) { out.color_mode = def.color_mode; reset.push('color_mode') }
  if (!(caps.standard.media_sizes || []).some((m) => m.id === out.media_size_id)) { out.media_size_id = def.media_size_id; reset.push('media_size_id') }
  if (!hasStr(out.scaling, caps.standard.scalings)) { out.scaling = def.scaling; reset.push('scaling') }
  if (!(caps.standard.qualities || []).length) {
    if (out.quality_id !== null && out.quality_id !== undefined) reset.push('quality_id')
    out.quality_id = def.quality_id
  } else if (!out.quality_id || !caps.standard.qualities.some((q) => q.id === out.quality_id)) {
    out.quality_id = def.quality_id
    reset.push('quality_id')
  }
  if (out.input_tray_id && !(caps.standard.input_trays || []).some((t) => t.id === out.input_tray_id)) {
    out.input_tray_id = def.input_tray_id
    reset.push('input_tray_id')
  }
  if (out.n_up !== 1 && !(caps.standard.n_up_values || []).includes(out.n_up)) { out.n_up = def.n_up; reset.push('n_up') }
  if (!['all', 'odd', 'even'].includes(out.page_parity)) { out.page_parity = 'all'; reset.push('page_parity') }
  const maxCopies = caps.standard.max_copies > 0 ? caps.standard.max_copies : 999
  if (out.copies < 1 || out.copies > maxCopies) { out.copies = def.copies; reset.push('copies') }
  for (const [k, v] of Object.entries(old.vendor_options || {})) {
    const schema = (caps.vendor_options || []).find((x) => x.id === k)
    if (!schema || schema.available === false || schema.editable === false || !vendorValueValid(schema, v)) {
      reset.push('vendor_options.' + k)
      continue
    }
    out.vendor_options[k] = v
  }
  for (const schema of caps.vendor_options || []) {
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

export function validateSettings(caps: PrinterCapabilities, s: PrintSettings, pageCount?: number): string[] {
  const errors: string[] = []
  const maxCopies = caps.standard.max_copies > 0 ? caps.standard.max_copies : 999
  if (s.copies < 1 || s.copies > maxCopies) errors.push(`Число копий должно быть от 1 до ${maxCopies}`)
  if (s.pages.mode === 'ranges') {
    if (!s.pages.ranges.length) errors.push('Укажите диапазоны страниц')
    for (const r of s.pages.ranges) {
      if (r.from < 1 || r.to < r.from || (pageCount && pageCount > 0 && r.to > pageCount)) errors.push('Диапазон страниц вне документа')
    }
  }
  if (!caps.standard.media_sizes.some((m) => m.id === s.media_size_id)) errors.push('Формат бумаги не поддерживается принтером')
  if (!caps.standard.duplex_modes.includes(s.duplex)) errors.push('Дуплекс не поддерживается принтером')
  if (!caps.standard.color_modes.includes(s.color_mode)) errors.push('Цветной режим не поддерживается принтером')
  for (const schema of caps.vendor_options || []) {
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
