import { describe, expect, it } from 'vitest'
import type { RunnerCounts, RunnerView } from '../../components/RunnerSchema'
import {
  defaultRunnersUIState,
  parseRunnersUIState,
  reconcilePersistedState,
  reconcileRunnersUIState,
  type RunnersStateSource,
  type RunnersUIState,
} from './state'

function runner(overrides: Partial<RunnerView> = {}): RunnerView {
  return {
    ID: 1,
    Name: 'mini-01',
    Pool: 'default',
    Kind: 'ci',
    URL: '/runners/detail/mini-01',
    Platforms: ['darwin/arm64'],
    Executors: ['host'],
    Version: 'v0.4.2',
    Revoked: false,
    Drain: false,
    Online: true,
    LastSeen: null,
    Jobs: [],
    Capacity: null,
    CacheBytes: 0,
    CacheReportedAt: null,
    Upgrade: null,
    Accepting: true,
    ConnClass: 'ok',
    Ephemeral: false,
    Spot: false,
    ...overrides,
  }
}

function source(overrides: Partial<RunnersStateSource> = {}): RunnersStateSource {
  const counts: RunnerCounts = { Total: 1, Online: 1, Accepting: 1, Paused: 0, Offline: 0, Revoked: 0, Jobs: 0 }
  return {
    Runners: [runner()],
    Counts: counts,
    State: '',
    Pool: '',
    Pools: ['default'],
    ...overrides,
  }
}

describe('runners/state', () => {
  it('解析有效与异常的 sessionStorage 状态', () => {
    expect(parseRunnersUIState(null)).toBeNull()
    expect(parseRunnersUIState('bad')).toBeNull()
    expect(
      parseRunnersUIState({
        scope: 'busy',
        search: 'mini',
        pool: 'linux',
        platform: 'linux/amd64',
        kind: 'ephemeral',
        groupBy: 'platform',
        expandedGroups: { 'pool:linux': false, bad: 123 },
      }),
    ).toEqual({
      scope: 'busy',
      search: 'mini',
      pool: 'linux',
      platform: 'linux/amd64',
      kind: 'ephemeral',
      groupBy: 'platform',
      expandedGroups: { 'pool:linux': false },
    })
    expect(parseRunnersUIState({ scope: 'unknown', groupBy: 'invalid', kind: 'nope' })).toEqual(defaultRunnersUIState())
  })

  it('与实时数据对账：清除已失效的 pool、平台、类型与空已吊销视图', () => {
    const stale: RunnersUIState = {
      ...defaultRunnersUIState(),
      scope: 'revoked',
      pool: 'deleted-pool',
      platform: 'windows/amd64',
      kind: 'ephemeral',
    }
    const reconciled = reconcileRunnersUIState(stale, source())
    expect(reconciled.scope).toBe('active')
    expect(reconciled.pool).toBe('')
    expect(reconciled.platform).toBe('')
    expect(reconciled.kind).toBe('all')
  })

  it('保留服务端 URL 书签（?state= 与 ?pool=）对应的筛选范围，且不抹除 sessionStorage 中的 platform/kind', () => {
    const base = defaultRunnersUIState()
    expect(reconcileRunnersUIState(base, source({ State: 'revoked', Runners: [runner({ Revoked: true })] })).scope).toBe('revoked')
    expect(reconcileRunnersUIState(base, source({ State: 'offline', Runners: [runner({ Online: false })] })).scope).toBe('attention')
    expect(reconcileRunnersUIState(base, source({ State: 'busy' })).scope).toBe('busy')
    expect(reconcileRunnersUIState(base, source({ Pool: 'linux', Pools: ['default', 'linux'] })).pool).toBe('linux')

    const saved: RunnersUIState = {
      ...base,
      platform: 'darwin/arm64',
      kind: 'ephemeral',
    }
    const subset = source({ State: 'offline', Runners: [runner({ Online: false, Platforms: ['linux/amd64'], Ephemeral: false })] })
    // 持久化层原样保留用户的 platform/kind，不因 URL 子集被清空
    expect(reconcilePersistedState(saved, subset)).toEqual(saved)
    // 视图层对当前子集兜底，避免陷入空态
    const view = reconcileRunnersUIState(saved, subset)
    expect(view.scope).toBe('attention')
    expect(view.platform).toBe('')
    expect(view.kind).toBe('all')
  })
})
