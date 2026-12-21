// Shared TypeScript mirrors of shared/contracts Go types. Both Mini App and
// desktop UI use these models; never define a divergent settings model.

export interface PageRange { from: number; to: number }
export interface PagesSpec { mode: 'all' | 'ranges' | string; ranges: PageRange[] }

export interface PrintSettings {
  copies: number
  pages: PagesSpec
  orientation: string
  duplex: string
  color_mode: string
  media_size_id: string
  scaling: string
  quality_id: string | null
  input_tray_id: string | null
  n_up: number
  page_parity: 'all' | 'odd' | 'even' | string
  reverse_order: boolean
  collate: boolean
  vendor_options: Record<string, unknown>
}

export interface MediaSize { id: string; label: string; width_um?: number; height_um?: number }
export interface OptionValue { id: string; label: string }
export interface VendorOptionSchema {
  id: string
  label: string
  type: 'boolean' | 'enum' | 'integer' | 'number' | 'string' | string
  values?: OptionValue[]
  min?: number
  max?: number
  default: unknown
  advanced: boolean
  available: boolean
  editable: boolean
  group?: string
}

export interface StandardCapabilities {
  media_sizes: MediaSize[]
  duplex_modes: string[]
  color_modes: string[]
  qualities: OptionValue[]
  input_trays: OptionValue[]
  orientations?: string[]
  scalings?: string[]
  max_copies: number
  n_up_values: number[]
}

export interface CapabilityDefaults {
  copies?: number
  orientation?: string
  duplex?: string
  color_mode?: string
  media_size_id?: string
  scaling?: string
  quality_id?: string | null
  input_tray_id?: string | null
  n_up?: number
  collate?: boolean | null
  vendor_options?: Record<string, unknown>
}

export interface PrinterCapabilities {
  schema_version: number
  adapter: string
  capability_hash?: string
  defaults: CapabilityDefaults
  standard: StandardCapabilities
  vendor_options: VendorOptionSchema[]
}

export interface PublishedPrinter {
  printer_id: string
  printer_name: string
  system_name?: string
  pc_id: string
  pc_name: string
  pc_status: 'online' | 'offline' | 'revoked' | 'unknown' | string
  printer_status: 'ready' | 'busy' | 'offline' | 'stopped' | 'error' | 'unknown' | string
  capabilities_hash: string
  capabilities: PrinterCapabilities
  last_seen_at: string
}

export interface PrintAttempt {
  id: string
  job_id: string
  attempt_no: number
  pc_id: string
  printer_id: string
  settings_snapshot: PrintSettings
  status: string
  os_job_id: string | null
  started_at: string
  submitted_at?: string
  finished_at?: string
  error_code?: string | null
  error_message?: string | null
  raw_status?: Record<string, unknown>
}

export interface Job {
  id: string
  user_telegram_id: number
  pc_id: string | null
  printer_id: string | null
  source_filename: string
  source_mime: string
  source_size: number
  source_sha256: string
  pdf_sha256: string
  page_count: number
  settings: PrintSettings
  settings_schema_version: number
  capabilities_hash?: string
  revision: number
  status: string
  settings_owner: 'telegram' | 'pc' | string
  pc_received_at?: string
  pc_claimed_at?: string
  created_at: string
  updated_at: string
  expires_at: string
  expiry_warning_sent_at?: string
  completed_at?: string
  deleted_at?: string
  sync_conflict: boolean
  attempt_count?: number
  last_attempt?: PrintAttempt | null
  attempts?: PrintAttempt[]
}

export interface JobView {
  job: Job
  status: string
  revision: number
  settings_owner: string
  settings: PrintSettings
  editable: boolean
  edit_block_reason?: string
  printer?: PublishedPrinter
}
