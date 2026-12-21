import { describe, expect, it, vi } from 'vitest'
import { diagnose } from '@/api/admin/codexTickets'

const { post } = vi.hoisted(() => ({ post: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: { post } }))

describe('Codex diagnostics', () => {
  it('keeps the cancellable HTTP POST open for every five-minute round plus setup', async () => {
    const { signal } = new AbortController()
    const result = { items: [], canceled: false }
    post.mockResolvedValue({ data: result })

    for (const models of [['gpt-5.4'], ['gpt-5.4', 'gpt-5.5']]) {
      await expect(diagnose(41, models, signal)).resolves.toEqual(result)
      expect(post).toHaveBeenLastCalledWith(
        '/admin/accounts/41/codex-ticket-diagnostic',
        { models },
        { timeout: models.length === 1 ? 360000 : 660000, signal }
      )
    }
  })
})
