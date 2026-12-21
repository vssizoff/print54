import type { Job, JobView, PublishedPrinter } from '@print54/ui'

export interface ApiErrorBody {
  error: { code: string; message: string; details?: Record<string, unknown>; request_id?: string }
}

export class ApiError extends Error {
  code: string
  details?: Record<string, unknown>
  status: number
  requestId?: string
  constructor(status: number, code: string, message: string, details?: Record<string, unknown>, requestId?: string) {
    super(message)
    this.status = status
    this.code = code
    this.details = details
    this.requestId = requestId
  }
}

const TOKEN_KEY = 'print54_access_token'

export function storedToken(): string {
  try { return sessionStorage.getItem(TOKEN_KEY) || '' } catch { return '' }
}
export function storeToken(token: string) {
  try { sessionStorage.setItem(TOKEN_KEY, token) } catch { /* ignore */ }
}

async function parseError(res: Response): Promise<ApiError> {
  let body: ApiErrorBody | null = null
  try { body = await res.json() } catch { /* ignore */ }
  if (body?.error) return new ApiError(res.status, body.error.code, body.error.message, body.error.details, body.error.request_id)
  return new ApiError(res.status, 'HTTP_' + res.status, `Ошибка сервера (${res.status})`)
}

async function request<T>(path: string, options: RequestInit = {}, token?: string): Promise<T> {
  const headers = new Headers(options.headers || {})
  if (options.body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/json')
  if (token) headers.set('Authorization', 'Bearer ' + token)
  let res: Response
  try {
    res = await fetch(path, { ...options, headers })
  } catch {
    throw new ApiError(0, 'NETWORK_ERROR', 'Нет соединения с сервером. Проверьте интернет и попробуйте снова.')
  }
  if (!res.ok) throw await parseError(res)
  return (await res.json()) as T
}

export async function authenticate(initData: string): Promise<{ access_token: string; expires_in: number; user: { telegram_id: number; status: string; username?: string; first_name?: string } }> {
  const r = await request<{ access_token: string; expires_in: number; user: { telegram_id: number; status: string; username?: string; first_name?: string } }>(
    '/api/v1/miniapp/auth', { method: 'POST', body: JSON.stringify({ init_data: initData }) },
  )
  storeToken(r.access_token)
  return r
}

export async function listPrinters(token: string): Promise<PublishedPrinter[]> {
  const r = await request<{ items: PublishedPrinter[] }>('/api/v1/miniapp/printers', {}, token)
  return r.items || []
}

export async function listJobs(token: string): Promise<Job[]> {
  const r = await request<{ items: Job[] }>('/api/v1/miniapp/jobs', {}, token)
  return r.items || []
}

export async function getJob(token: string, jobId: string): Promise<JobView> {
  return request<JobView>(`/api/v1/miniapp/jobs/${encodeURIComponent(jobId)}`, {}, token)
}

export async function updateSettings(token: string, jobId: string, body: {
  expected_revision: number; printer_id: string; capabilities_hash: string; settings: unknown
}): Promise<JobView> {
  return request<JobView>(`/api/v1/miniapp/jobs/${encodeURIComponent(jobId)}/settings`, { method: 'PUT', body: JSON.stringify(body) }, token)
}

export async function confirmJob(token: string, jobId: string, expectedRevision: number, idempotencyKey: string): Promise<JobView> {
  return request<JobView>(`/api/v1/miniapp/jobs/${encodeURIComponent(jobId)}/confirm`, {
    method: 'POST',
    headers: { 'Idempotency-Key': idempotencyKey },
    body: JSON.stringify({ expected_revision: expectedRevision, idempotency_key: idempotencyKey }),
  }, token)
}

export async function deleteJob(token: string, jobId: string): Promise<void> {
  await request<{ deleted: boolean }>(`/api/v1/miniapp/jobs/${encodeURIComponent(jobId)}`, { method: 'DELETE' }, token)
}

export async function fetchPreview(token: string, jobId: string, signal?: AbortSignal): Promise<ArrayBuffer> {
  let res: Response
  try {
    res = await fetch(`/api/v1/miniapp/jobs/${encodeURIComponent(jobId)}/preview`, {
      headers: { Authorization: 'Bearer ' + token }, signal,
    })
  } catch {
    throw new ApiError(0, 'NETWORK_ERROR', 'Не удалось загрузить предпросмотр')
  }
  if (!res.ok) throw await parseError(res)
  return await res.arrayBuffer()
}
