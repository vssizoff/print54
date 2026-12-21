// Typed client for the local Print Service through Wails bindings. The desktop
// UI has no business logic: it only renders snapshots and sends operator
// commands over the local IPC socket (wrapped by the Wails service).
import * as api from '../bindings/printsystem/desktop/service/app/printuiservice'
import type { Job, PrintSettings, PrinterCapabilities } from '@print54/ui'

export interface LocalJob {
  job: Job
  local_settings?: PrintSettings
  revision: number
  settings_owner: 'telegram' | 'pc' | string
  status: string
  printer_id?: string | null
  sync_conflict: boolean
  conflict?: ConflictInfo
  downloaded: boolean
  received_acked: boolean
  local_deleted: boolean
  pdf_path?: string
  expires_at: string
  created_at: string
  updated_at: string
  attempt_count: number
  active_attempt?: string
  dirty?: boolean
  last_error?: string
  received_at?: string
}

export interface ConflictInfo {
  code: string
  message: string
  base_revision: number
  server_revision: number
  server_settings?: PrintSettings
  local_settings?: PrintSettings
  server_printer_id?: string | null
  local_printer_id?: string | null
  server_owner?: string
  detected_at: string
}

export interface LocalAttempt {
  id: string
  job_id: string
  attempt_no: number
  printer_id: string
  printer_system_name?: string
  settings_snapshot: PrintSettings
  status: string
  os_job_id?: string
  started_at: string
  submitted_at?: string
  finished_at?: string
  error_code?: string
  error_message?: string
  offline?: boolean
  server_attempt_id?: string
}

export interface LocalPrinter {
  os_printer_key: string
  system_name: string
  server_id?: string
  display_name: string
  default_name?: string
  published: boolean
  installed: boolean
  state: string
  capabilities: PrinterCapabilities
  capability_hash: string
  last_seen_at: string
  last_error?: string
  needs_sync?: boolean
}

export interface PrinterInfoView extends LocalPrinter {
  available: boolean
  status_text: string
}

export interface JobView {
  local: LocalJob
  attempts: LocalAttempt[]
  last_attempt?: LocalAttempt
  printer?: LocalPrinter
  connected: boolean
  lease_active: boolean
  offline_allowed: boolean
  needs_claim: boolean
  can_edit: boolean
  edit_block_reason?: string
  can_print: boolean
  print_block_reason?: string
  can_delete: boolean
  delete_block_reason?: string
  can_preview: boolean
  preview_block_reason?: string
  expired: boolean
}

export interface StatusDTO {
  enrolled: boolean
  server_url?: string
  pc_id?: string
  display_name?: string
  hostname?: string
  platform: string
  agent_version: string
  connected: boolean
  lease_active: boolean
  lease_until?: string
  last_heartbeat_at?: string
  last_sync_at?: string
  sync_cursor: number
  pending_events: number
  revoked: boolean
  state: 'not_enrolled' | 'revoked' | 'online' | 'offline' | string
  last_error?: string
  heartbeat_interval: string
}

export interface PreviewResult { base64: string; sha256: string }
export interface EventsPollResult { cursor: number; events: string[] }

export class ServiceError extends Error {
  code: string
  details?: Record<string, unknown>
  constructor(code: string, message: string, details?: Record<string, unknown>) {
    super(message)
    this.code = code
    this.details = details
  }
}

function parseError(e: any): ServiceError {
  const raw = String(e?.message || e || 'Неизвестная ошибка')
  const idx = raw.indexOf(': ')
  if (idx > 0 && idx < 40) {
    const code = raw.slice(0, idx)
    if (/^[A-Z][A-Z0-9_]+$/.test(code)) {
      return new ServiceError(code, raw.slice(idx + 2))
    }
  }
  return new ServiceError('INTERNAL_ERROR', raw)
}

async function wrap<T>(p: Promise<unknown>): Promise<T> {
  try {
    return await p as T
  } catch (e) {
    throw parseError(e)
  }
}

export const service = {
  status: () => wrap<StatusDTO>(api.Status()),
  enroll: (server_url: string, token: string, display_name: string) => wrap<StatusDTO>(api.Enroll({ server_url, token, display_name } as any)),
  listQueue: () => wrap<JobView[]>(api.ListQueue()),
  listHistory: (limit = 200) => wrap<JobView[]>(api.ListHistory(limit)),
  getJob: (job_id: string) => wrap<JobView>(api.GetJob(job_id)),
  openJob: (job_id: string) => wrap<JobView>(api.OpenJob(job_id)),
  saveSettings: (params: { job_id: string; expected_revision: number; printer_key: string; capabilities_hash: string; settings: PrintSettings }) =>
    wrap<JobView>(api.SaveSettings(params as any)),
  resolveConflict: (job_id: string, use_local: boolean) => wrap<JobView>(api.ResolveConflict(job_id, use_local)),
  deleteJob: (job_id: string) => wrap<JobView>(api.DeleteJob(job_id)),
  startPrint: (job_id: string) => wrap<JobView>(api.StartPrint(job_id)),
  getPreview: (job_id: string) => wrap<PreviewResult>(api.GetPreview(job_id)),
  listPrinters: () => wrap<PrinterInfoView[]>(api.ListPrinters()),
  refreshPrinters: () => wrap<PrinterInfoView[]>(api.RefreshPrinters()),
  setPrinterPublished: (os_printer_key: string, published: boolean) => wrap<PrinterInfoView[]>(api.SetPrinterPublished(os_printer_key, published)),
  renamePrinter: (os_printer_key: string, display_name: string) => wrap<PrinterInfoView[]>(api.RenamePrinter(os_printer_key, display_name)),
  pollEvents: (cursor: number) => wrap<EventsPollResult>(api.PollEvents(cursor)),
  focusWindow: () => wrap<void>(api.FocusWindow()),
}
