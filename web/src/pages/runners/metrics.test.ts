import { describe, expect, it } from 'vitest'
import type { BootingElastic, RunnerCounts, RunnerView } from '../../components/RunnerSchema'
import {
  computeFleetMetrics,
  filterRunners,
  formatCPUNum,
  groupRunners,
  isGroupExpanded,
  matchesSearch,
  needsAttention,
  parseCPU,
  parseMemoryBytes,
  usagePercent,
} from './metrics'

function makeRunner(overrides: Partial<RunnerView> = {}): RunnerView {
  return {
    ID: 1,
    Name: 'mini-01',
    Pool: 'default',
    Kind: 'ci',
    URL: '/runners/detail/mini-01',
    Platforms: ['darwin/arm64'],
    Executors: ['host', 'oci'],
    Version: 'v0.4.2',
    Revoked: false,
    Drain: false,
    Online: true,
    LastSeen: '2026-11-05T04:55:28-08:00',
    Jobs: [],
    Capacity: {
      Machine: { CPU: '8', Memory: '16.0 GiB' },
      Reserved: { CPU: '2', Memory: '4.0 GiB' },
      Allocatable: { CPU: '6', Memory: '12.0 GiB' },
      Allocated: { CPU: '2', Memory: '3.0 GiB' },
      Limits: [],
      MaxJobs: 4,
    },
    CacheBytes: 1024,
    CacheReportedAt: '2026-11-05T04:41:10-08:00',
    Upgrade: null,
    Accepting: true,
    ConnClass: 'ok',
    Ephemeral: false,
    Spot: false,
    ...overrides,
  }
}

describe('runners/metrics', () => {
  it('解析 CPU、内存并计算分配百分比', () => {
    expect(parseCPU('8')).toBe(8)
    expect(parseCPU('1.5')).toBe(1.5)
    expect(parseCPU('')).toBe(0)
    expect(formatCPUNum(8.0)).toBe('8')
    expect(formatCPUNum(2.5)).toBe('2.5')
    expect(parseMemoryBytes('2.0 GiB')).toBe(2 * 1024 ** 3)
    expect(parseMemoryBytes('512 MiB')).toBe(512 * 1024 ** 2)
    expect(parseMemoryBytes('0 MiB')).toBe(0)
    expect(parseMemoryBytes('bad')).toBe(0)
    expect(usagePercent(2, 8)).toBe(25)
    expect(usagePercent(12, 8)).toBe(100)
    expect(usagePercent(0, 0)).toBeNull()
  })

  it('客户端搜索匹配名称、pool、平台、executor、版本及运行中任务名/仓库/workflow', () => {
    const r = makeRunner({
      Name: 'mac-builder',
      Pool: 'macos',
      Platforms: ['darwin/arm64'],
      Executors: ['host', 'buildkit'],
      Version: 'v0.9.1',
      Jobs: [
        {
          RunnerID: 1,
          JobID: 10,
          Name: 'compile-bin',
          RunID: 42,
          Workflow: 'Release',
          Repo: 'acme/kiln',
          Started: '2026-11-05T04:50:00-08:00',
        },
      ],
    })
    for (const q of ['MAC-BUILDER', 'macos', 'arm64', 'buildkit', '0.9.1', 'compile', 'acme/kiln', 'release']) {
      expect(matchesSearch(r, q)).toBe(true)
    }
    expect(matchesSearch(r, 'windows')).toBe(false)
  })

  it('scope=active 默认隐藏已吊销；attention 捕获离线、升级失败与可升级', () => {
    const healthy = makeRunner({ ID: 1, Name: 'ok-1' })
    const paused = makeRunner({ ID: 2, Name: 'paused-1', Drain: true, Accepting: false })
    const offline = makeRunner({ ID: 3, Name: 'off-1', Online: false, Accepting: false })
    const revoked = makeRunner({ ID: 4, Name: 'rev-1', Revoked: true, Online: false, Accepting: false })
    const upgradable = makeRunner({
      ID: 5,
      Name: 'up-1',
      Upgrade: {
        State: 'idle',
        Target: '',
        Error: '',
        Launcher: true,
        Disabled: false,
        Current: '0.4.2',
        Previous: '',
        Package: 'pkg',
        Latest: '0.4.3',
        CheckedAt: null,
        CheckError: '',
        CheckPending: false,
        CanUpgrade: true,
        Reason: '',
        Request: null,
      },
    })

    const all = [healthy, paused, offline, revoked, upgradable]
    expect(filterRunners(all, { scope: 'active', search: '', pool: '', platform: '', kind: 'all' }).map((r) => r.Name)).toEqual([
      'ok-1',
      'paused-1',
      'off-1',
      'up-1',
    ])
    expect(filterRunners(all, { scope: 'revoked', search: '', pool: '', platform: '', kind: 'all' }).map((r) => r.Name)).toEqual([
      'rev-1',
    ])
    expect(needsAttention(paused)).toBe(false)
    expect(filterRunners(all, { scope: 'attention', search: '', pool: '', platform: '', kind: 'all' }).map((r) => r.Name)).toEqual([
      'off-1',
      'up-1',
    ])
  })

  it('超过 3 个 pool 时仅自动展开有任务或异常的 pool，空闲健康 pool 默认折叠，筛选时全部自动展开', () => {
    const job = {
      RunnerID: 1,
      JobID: 1,
      Name: 'test',
      RunID: 1,
      Workflow: 'CI',
      Repo: 'acme/kiln',
      Started: '2026-11-05T04:50:00-08:00',
    }
    const runners = [
      makeRunner({ ID: 1, Name: 'a-1', Pool: 'alpha', Jobs: [job] }),
      makeRunner({ ID: 2, Name: 'b-1', Pool: 'beta', Online: false, Accepting: false }),
      makeRunner({ ID: 3, Name: 'c-1', Pool: 'gamma' }),
      makeRunner({ ID: 4, Name: 'd-1', Pool: 'delta' }),
    ]
    const groups = groupRunners(runners, 'pool')
    expect(groups.map((g) => g.title)).toEqual(['alpha', 'beta', 'delta', 'gamma'])
    const byTitle = new Map(groups.map((g) => [g.title, g]))
    const alpha = byTitle.get('alpha')
    const beta = byTitle.get('beta')
    const delta = byTitle.get('delta')
    const gamma = byTitle.get('gamma')
    if (!alpha || !beta || !delta || !gamma) throw new Error('缺少分组')

    expect(isGroupExpanded(alpha, groups.length, {}, false)).toBe(true)
    expect(isGroupExpanded(beta, groups.length, {}, false)).toBe(true)
    expect(isGroupExpanded(delta, groups.length, {}, false)).toBe(false)
    expect(isGroupExpanded(gamma, groups.length, {}, false)).toBe(false)

    // 手动展开后遵循用户选择
    expect(isGroupExpanded(gamma, groups.length, { [gamma.key]: true }, false)).toBe(true)
    // 搜索/筛选激活时默认展开，但显式折叠覆盖仍生效
    expect(isGroupExpanded(gamma, groups.length, {}, true)).toBe(true)
    expect(isGroupExpanded(gamma, groups.length, { [gamma.key]: false }, true)).toBe(false)
  })

  it('汇总全量态势指标（CPU、弹性启动中、需关注计数）', () => {
    const counts: RunnerCounts = { Total: 3, Online: 1, Accepting: 0, Paused: 1, Offline: 1, Revoked: 1, Jobs: 1 }
    const booting: BootingElastic[] = [
      { ID: 9, Name: 'ep-9', TemplateName: 'linux-4c', ProviderKind: 'gcp', Zone: 'us-central1-a', State: 'booting', Spot: true, CreatedAt: '2026-11-05T04:55:00Z' },
    ]
    const runners = [
      makeRunner({ ID: 1, Name: 'r1', Drain: true, Accepting: false, Ephemeral: true }),
      makeRunner({ ID: 2, Name: 'r2', Online: false, Accepting: false }),
      makeRunner({ ID: 3, Name: 'r3', Revoked: true, Online: false, Accepting: false, Capacity: null }),
    ]
    const m = computeFleetMetrics(runners, counts, booting)
    expect(m.activeTotal).toBe(2)
    expect(m.noAccepting).toBe(true)
    expect(m.ephemeralCount).toBe(1)
    expect(m.bootingElasticCount).toBe(1)
    expect(m.allocatedCPU).toBe(4)
    expect(m.allocatableCPU).toBe(12)
    expect(m.attentionDangerCount).toBe(1)
    expect(m.attentionWarnCount).toBe(1)
    expect(m.attentionTotal).toBe(2)
  })
})
