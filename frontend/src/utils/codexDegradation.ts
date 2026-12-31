export interface PassiveDegradationSignalView {
  consecutive: number
  threshold: number
  headline: string
  detail: string
}

/** 缺省信号过期时长（30 分钟）：用于兼容升级前未写 expires_at 的历史被动降智记录。 */
export const CODEX_PASSIVE_SIGNAL_DEFAULT_TTL_MS = 30 * 60 * 1000

function parseNonZeroTimestampMs(value: unknown): number | null {
  if (typeof value !== 'string') return null
  const trimmed = value.trim()
  if (!trimmed || trimmed.startsWith('0001-01-01')) return null
  const ms = Date.parse(trimmed)
  return Number.isFinite(ms) ? ms : null
}

export function extractActivePassiveDegradationSignal(
  extra: Record<string, unknown> | undefined,
  nowMs: number = Date.now()
): PassiveDegradationSignalView | null {
  const raw = extra?.codex_passive_degradation
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null

  const state = raw as Record<string, unknown>
  if (state.status !== 'degraded') return null
  if (state.blocked_until) return null

  const consecutive = typeof state.consecutive_degraded === 'number' ? state.consecutive_degraded : 0
  if (consecutive <= 0) return null

  const expiresMs = parseNonZeroTimestampMs(state.expires_at)
  if (expiresMs !== null) {
    if (expiresMs <= nowMs) return null
  } else {
    const observedMs = parseNonZeroTimestampMs(state.observed_at)
    if (observedMs !== null && nowMs - observedMs >= CODEX_PASSIVE_SIGNAL_DEFAULT_TTL_MS) {
      return null
    }
  }

  const threshold = typeof state.threshold === 'number' && state.threshold > 0 ? state.threshold : 3
  const model = typeof state.model === 'string' ? state.model.trim() : ''
  const transport = typeof state.transport === 'string' ? state.transport.trim() : ''
  const detail = typeof state.detail === 'string' ? state.detail.trim() : ''
  const headline = [model, transport ? transport.toUpperCase() : '', `${consecutive}/${threshold}`]
    .filter(Boolean)
    .join(' · ')

  return { consecutive, threshold, headline, detail }
}

export function hasActivePassiveDegradationSignal(
  extra: Record<string, unknown> | undefined,
  nowMs: number = Date.now()
): boolean {
  return extractActivePassiveDegradationSignal(extra, nowMs) !== null
}
