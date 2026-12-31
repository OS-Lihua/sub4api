import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AccountStatusIndicator from '../AccountStatusIndicator.vue'
import type { Account } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

vi.mock('@/utils/format', async () => {
  const actual = await vi.importActual<typeof import('@/utils/format')>('@/utils/format')
  return {
    ...actual,
    formatCountdown: () => '1h'
  }
})

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'account',
    platform: 'antigravity',
    type: 'oauth',
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: true,
    created_at: '2026-03-15T00:00:00Z',
    updated_at: '2026-03-15T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

describe('AccountStatusIndicator', () => {
  it('shows the predicted model only for an active automatic degradation block', async () => {
    const account = makeAccount({
      platform: 'openai',
      temp_unschedulable_until: '2099-01-01T00:00:00Z',
      temp_unschedulable_reason: JSON.stringify({
        source: 'auto_degradation_check',
        probe_results: [
          { model: 'gpt-6-astra', predicted_model: 'gpt-5.6-sol' },
          { model: 'gpt-6-astra' },
          null
        ]
      })
    })
    const wrapper = mount(AccountStatusIndicator, {
      props: { account },
      global: { stubs: { Icon: true } }
    })
    expect(wrapper.text()).toContain('gpt-6-astra → gpt-5.6-sol')
    await wrapper.setProps({
      account: { ...account, temp_unschedulable_until: '2000-01-01T00:00:00Z' }
    })
    expect(wrapper.text()).not.toContain('gpt-5.6-sol')
    wrapper.unmount()
  })

  it('shows passive degradation details when temp-unschedulable and amber signal badge before blocking', () => {
    const blockedWrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          platform: 'openai',
          temp_unschedulable_until: '2099-01-01T00:00:00Z',
          temp_unschedulable_reason: JSON.stringify({
            source: 'passive_degradation_check',
            model: 'gpt-6.3-astra',
            consecutive_degraded: 3,
            threshold: 3,
            reason: 'safety_buffering_absent_and_top_p_098'
          })
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(blockedWrapper.text()).toContain('gpt-6.3-astra · 3/3 · safety_buffering_absent_and_top_p_098')
    blockedWrapper.unmount()

    const signalWrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          platform: 'openai',
          extra: {
            codex_passive_degradation: {
              status: 'degraded',
              consecutive_degraded: 2,
              threshold: 3,
              model: 'gpt-6.3-astra',
              transport: 'http',
              detail: 'HTTP 响应缺少 x-codex-safety-buffering-enabled 且 top_p=0.98'
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(signalWrapper.text()).toContain('admin.accounts.status.passiveDegradationSignal')
    expect(signalWrapper.text()).toContain('gpt-6.3-astra · HTTP · 2/3')
    signalWrapper.unmount()
  })

  it.each([
    'legacy block',
    '{broken',
    'null',
    JSON.stringify({ source: 'auto_degradation_check', probe_results: {} }),
    JSON.stringify({
      source: 'other',
      probe_results: [{ model: 'gpt-6-astra', predicted_model: 'gpt-5.6-sol' }]
    })
  ])('does not invent predicted models for unsupported reasons: %s', (reason) => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          temp_unschedulable_until: '2099-01-01T00:00:00Z',
          temp_unschedulable_reason: reason
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(wrapper.text()).not.toContain('→')
    wrapper.unmount()
  })

  it('Claude 5 系列模型限流时显示 Opus 和 Sonnet 的短别名', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          extra: {
            model_rate_limits: {
              'claude-opus-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5-5': {
                rate_limited_at: '2026-09-28T00:00:00Z',
                rate_limit_reset_at: '2099-09-28T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('COpus5')
    expect(wrapper.text()).toContain('CSon5')
    expect(wrapper.text()).toContain('CSon55')
    expect(wrapper.text()).not.toContain('claude-sonnet-5')
  })

  it('Grok 账号额度限流时显示自动恢复时间而非临时不可调度', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 5,
          name: 'grok-free-1',
          platform: 'grok',
          rate_limited_at: '2026-07-11T12:00:00Z',
          rate_limit_reset_at: '2099-07-11T13:00:00Z',
          temp_unschedulable_until: '2099-07-11T12:30:00Z',
          temp_unschedulable_reason: 'legacy grok rate limited'
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.find('.badge-warning').text()).toBe('admin.accounts.status.rateLimited')
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimitedAutoResume')
    expect(wrapper.text()).not.toContain('admin.accounts.status.tempUnschedulable')
  })

  it('模型限流 + overages 启用 + 无 AICredits key → 显示 ⚡ (credits_active)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 1,
          name: 'ag-1',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('⚡')
    expect(wrapper.text()).toContain('CSon45')
  })

  it('模型限流 + overages 未启用 → 普通限流样式（无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 2,
          name: 'ag-2',
          extra: {
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
  })

  it('AICredits key 生效 → 显示积分已用尽 (credits_exhausted)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 3,
          name: 'ag-3',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })

  it('模型限流 + overages 启用 + AICredits key 生效 → 普通限流样式（积分耗尽，无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 4,
          name: 'ag-4',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              },
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    // 模型限流 + 积分耗尽 → 不应显示 ⚡
    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
    // AICredits 积分耗尽状态应显示
    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })

  it('锁存熔断（circuit_open=true）→ 显示降智已熔断及下次探针复检时间', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 9,
          name: 'oa-cb',
          platform: 'openai',
          type: 'oauth',
          temp_unschedulable_until: '2099-12-30T12:45:00Z',
          temp_unschedulable_reason: JSON.stringify({
            source: 'auto_degradation_check',
            status: 'degraded',
            circuit_open: true,
            recheck_at_unix: 4102316700,
            models: ['gpt-6.3-astra'],
            probe_results: [
              { model: 'gpt-6.3-astra', status: 'degraded', predicted_model: 'luna' }
            ]
          })
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('admin.accounts.status.degradationCircuitBroken')
    expect(wrapper.text()).toContain('gpt-6.3-astra → luna')
    expect(wrapper.text()).toContain('admin.accounts.status.degradationRecheckAt')
  })

  it('被动降智信号到期后自动隐藏（支持 expires_at 与旧版 observed_at 30 分钟超时消退）', () => {
    const expiredByExpiresAt = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 10,
          platform: 'openai',
          extra: {
            codex_passive_degradation: {
              status: 'degraded',
              consecutive_degraded: 208,
              threshold: 3,
              observed_at: new Date().toISOString(),
              expires_at: new Date(Date.now() - 1000).toISOString()
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(expiredByExpiresAt.text()).not.toContain('admin.accounts.status.passiveDegradationSignal')
    expiredByExpiresAt.unmount()

    const expiredLegacyRow = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 11,
          platform: 'openai',
          extra: {
            codex_passive_degradation: {
              status: 'degraded',
              consecutive_degraded: 208,
              threshold: 3,
              observed_at: new Date(Date.now() - 31 * 60 * 1000).toISOString()
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(expiredLegacyRow.text()).not.toContain('admin.accounts.status.passiveDegradationSignal')
    expiredLegacyRow.unmount()

    const activeFreshRow = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 12,
          platform: 'openai',
          extra: {
            codex_passive_degradation: {
              status: 'degraded',
              consecutive_degraded: 2,
              threshold: 3,
              observed_at: new Date(Date.now() - 5 * 60 * 1000).toISOString(),
              expires_at: new Date(Date.now() + 25 * 60 * 1000).toISOString()
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(activeFreshRow.text()).toContain('admin.accounts.status.passiveDegradationSignal')
    activeFreshRow.unmount()
  })
})
