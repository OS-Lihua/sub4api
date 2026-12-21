import { apiClient } from '../client'
import type { Account } from '@/types'

export type TicketStatus = NonNullable<Account['codex_turn_tickets']>[number] & {
  captured_at?: string
  turn_state_present: boolean
  cookie_present: boolean
  fingerprint_commit?: string
  harvest_enabled: boolean
  harvest_paused: boolean
}

export interface TicketEvent {
  id: number
  model: string
  occurred_at: string
  kind: 'success' | 'miss' | 'error' | 'invalidation'
  trigger?: string
  ticket_length?: number | null
  duration_ms?: number
  reason_code?: string
  http_status?: number | null
  response_http_status?: number | null
  proxy_name?: string
  fingerprint_commit?: string
  fingerprint_predicted_model?: string
  fingerprint_probability?: number | null
  fingerprint_matched?: boolean | null
  challenge_expected_count?: number | null
  parsed_number_count?: number | null
  turn_state_present?: boolean | null
  cookie_present?: boolean | null
  verification_method?: string
  request_kind?: string
  request_route?: string
  ticket_generation_id?: string
  original_ticket_present?: boolean
  original_cookie_present?: boolean
  returned_cookie_present?: boolean
  returned_set_cookie_count?: number
  invalidated_current?: boolean
}

export interface TicketInvalidation extends TicketEvent {
  original_ticket?: string | null
  original_cookie?: string | null
  returned_ticket: string
  returned_cookie?: string | null
  returned_set_cookies?: string[]
}

export interface TicketDiagnostic {
  model: string
  status: 'normal' | 'degraded' | 'uncertain' | 'failed'
  reason?: string
  predicted_model?: string
  upstream_model?: string
  probability?: number
  parsed_number_count?: number
  http_status?: number
  detector?: string
  fingerprint_version?: string
  decision?: 'scored' | 'partial' | 'unscorable' | 'not_model'
  used_outputs?: number
}

const base = (id: number) => `/admin/accounts/${id}`

export async function fingerprint(): Promise<{ commit: string; models: string[] }> {
  const { data } = await apiClient.get('/admin/accounts/codex-ticket-fingerprint')
  return data
}

export async function refreshFingerprint(): Promise<{ commit: string; models: string[] }> {
  const { data } = await apiClient.post('/admin/accounts/codex-ticket-fingerprint/refresh')
  return data
}

// Degradation checks use Dubias independently of the ticket fingerprint bank.
export async function diagnosticFingerprint(refresh = false, accountID?: number): Promise<{ detector: 'dubias'; commit: string; models: string[] }> {
  const path = accountID == null ? '/admin/accounts/codex-diagnostic-fingerprint' : `${base(accountID)}/codex-diagnostic-models`
  const { data } = refresh
    ? await apiClient.post(`${path}/refresh`, undefined, { timeout: 120000 })
    : await apiClient.get(path, { timeout: 120000 })
  return data
}

export async function events(id: number, params: { model?: string; filter?: string; page: number; page_size: number; start_time?: string; end_time?: string }): Promise<{ items: TicketEvent[]; total: number }> {
  const { data } = await apiClient.get(`${base(id)}/codex-ticket-events`, { params })
  return data
}

export async function invalidation(id: number, eventID: number): Promise<TicketInvalidation> {
  const { data } = await apiClient.get(`${base(id)}/codex-ticket-invalidations/${eventID}`)
  return data
}

export async function harvest(id: number, model: string): Promise<{ outcome: string; reason_code?: string }> {
  const { data } = await apiClient.post(`${base(id)}/codex-ticket-harvest`, { model }, { timeout: 120000 })
  return data
}

export async function diagnose(id: number, models: string[], signal?: AbortSignal): Promise<{ items: TicketDiagnostic[]; canceled: boolean }> {
  // Each model runs sequentially. Allow one extra minute for setup and the response.
  const timeout = models.length * 300_000 + 60_000
  const { data } = await apiClient.post(`${base(id)}/codex-ticket-diagnostic`, { models }, { timeout, signal })
  return data
}

export async function cadence(): Promise<{ retry_min_seconds: number; retry_max_seconds: number; refresh_seconds: number }> {
  const { data } = await apiClient.get('/admin/accounts/codex-ticket-cadence')
  return data
}

export async function saveCadence(value: { retry_min_seconds: number; retry_max_seconds: number; refresh_seconds: number }): Promise<void> {
  await apiClient.put('/admin/accounts/codex-ticket-cadence', value)
}

export interface TicketParticipation {
  enabled: boolean
  models: Record<string, boolean>
}

export async function saveParticipation(id: number, value: TicketParticipation): Promise<TicketParticipation> {
  const { data } = await apiClient.put(`${base(id)}/codex-ticket-participation`, value)
  return data
}
