// API client for the daemon dashboard. Every mutating request carries the
// custom header the Go side requires, which also prevents cross-origin
// requests (browsers cannot send it without a CORS preflight, and the
// daemon never grants one).

export interface AccountStatus {
  name: string
  id: string
  home: string
  weight: number
  enabled: boolean
  signed_in: boolean
  cooldown_ms: number
  last_error?: string
  active_sessions: number
}

export interface Status {
  ok: boolean
  version: string
  pid: number
  socket: string
  uptime_seconds: number
  connections: number
  sessions: number
  accounts: AccountStatus[]
  dashboard_url?: string
  error?: string
}

export interface Usage {
  [key: string]: unknown
}

export interface SessionRecord {
  id: string
  account: string
  account_id: string
  generation: number
  title?: string
  cwd?: string
  live: boolean
  prompted: boolean
  created_at: string
  updated_at: string
  ended_at?: string
}

export class ApiError extends Error {
  readonly status: number

  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {}
  let payload: string | undefined
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json'
    headers['X-Agy-Dashboard'] = '1'
    payload = JSON.stringify(body)
  }
  const res = await fetch(path, { method, headers, body: payload })
  const text = await res.text()
  if (!res.ok) {
    let message = text || res.statusText
    try {
      const parsed = JSON.parse(text) as { error?: string }
      if (parsed.error) message = parsed.error
    } catch {
      // keep the raw body
    }
    throw new ApiError(res.status, message)
  }
  return (text ? JSON.parse(text) : undefined) as T
}

export const api = {
  status: () => request<Status>('GET', '/api/status'),
  accounts: () => request<AccountStatus[]>('GET', '/api/accounts'),
  usage: (name: string) =>
    request<Usage>('GET', `/api/accounts/${encodeURIComponent(name)}/usage`),
  sessions: () => request<SessionRecord[]>('GET', '/api/sessions'),
  reload: () => request<{ ok: boolean }>('POST', '/api/reload', {}),
  addAccount: (body: { name: string; weight?: number; home?: string }) =>
    request<{ name: string; id: string; home: string; weight: number }>(
      'POST',
      '/api/accounts',
      body,
    ),
  patchAccount: (name: string, body: { weight?: number; enabled?: boolean }) =>
    request<{ name: string; weight: number; enabled: boolean }>(
      'PATCH',
      `/api/accounts/${encodeURIComponent(name)}`,
      body,
    ),
  deleteAccount: (name: string, opts: { force?: boolean; delete_home?: boolean }) =>
    request<{ name: string; home_deleted?: string }>(
      'DELETE',
      `/api/accounts/${encodeURIComponent(name)}`,
      opts,
    ),
}
