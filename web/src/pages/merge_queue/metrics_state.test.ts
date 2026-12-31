import { describe, expect, it } from 'vitest'
import fixture from '../../../dev/fixtures/merge_queue.json'
import {
  collectAttentionRecords,
  computeAutoTagCounts,
  computeHistoryCounts,
  computeMetrics,
  filterAutoTagEntries,
  filterHistoryEntries,
  matchesAutoTagSearch,
  matchesEntrySearch,
  splitBranchLanes,
} from './metrics'
import { enqueuedBy, mergeQueueDataSchema } from './schema'
import { INITIAL_UI_STATE, parseUIState, reconcileUIState, type MergeQueueUIState } from './state'

const data = mergeQueueDataSchema.parse(fixture.Data)

describe('merge_queue metrics & lanes', () => {
  it('按 BaseRef 拆分目标分支泳道并保持分支出现顺序与队内顺序', () => {
    const kiln = data.Queues[0]
    if (!kiln) throw new Error('应包含 acme/kiln')
    const lanes = splitBranchLanes(kiln.Queued)
    expect(lanes.map((l) => l.baseRef)).toEqual(['main', 'dev'])
    expect(lanes[0]?.entries.map((e) => e.PR)).toEqual([104])
    expect(lanes[1]?.entries.map((e) => e.PR)).toEqual([107, 108])
  })

  it('聚合全局指标：排队数、活跃仓库与目标分支、异常计数、自动打 tag 与最近结果', () => {
    const metrics = computeMetrics(data.Queues)
    expect(metrics).toMatchObject({
      queuedCount: 3,
      activeRepoCount: 1,
      activeBranchCount: 2,
      idleRepoCount: 1,
      issuesFailedCount: 1,
      autoTagFailedCount: 1,
      conflictCount: 2,
      urgentAttentionCount: 2,
      attentionCount: 4,
      autoTagTotal: 4,
      autoTagInProgress: 1,
      autoTagPlanned: 1,
      autoTagSkipped: 1,
      recentTotal: 7,
      mergedCount: 3,
      removedCount: 4,
    })
  })

  it('collectAttentionRecords 只提取 AutoTag failed 与 IssuesFailed 项', () => {
    const items = collectAttentionRecords(data.Queues)
    expect(items).toHaveLength(2)
    expect(items.map((item) => item.kind)).toEqual(['autotag_failed', 'issues_failed'])
    expect(items[0]?.kind === 'autotag_failed' && items[0].tag.Tag).toBe('v0.4.3')
    expect(items[1]?.kind === 'issues_failed' && items[1].entry.PR).toBe(95)
  })

  it('搜索匹配 PR 号、分支、SHA、tag、label 与仓库名', () => {
    const kiln = data.Queues[0]
    if (!kiln) throw new Error('应包含 acme/kiln')
    const entry = kiln.Queued[0]
    const tag = kiln.AutoTags[1]
    if (!entry || !tag) throw new Error('缺少测试样本')

    expect(matchesEntrySearch('acme/kiln', entry, '#104')).toBe(true)
    expect(matchesEntrySearch('acme/kiln', entry, '104')).toBe(true)
    expect(matchesEntrySearch('acme/kiln', entry, 'MAIN')).toBe(true)
    expect(matchesEntrySearch('acme/kiln', entry, '9f2c4e')).toBe(true)
    expect(matchesEntrySearch('acme/kiln', entry, 'kiln')).toBe(true)
    expect(matchesEntrySearch('acme/kiln', entry, 'v9.9.9')).toBe(false)

    expect(matchesAutoTagSearch('acme/kiln', tag, 'v0.4.3')).toBe(true)
    expect(matchesAutoTagSearch('acme/kiln', tag, 'minor')).toBe(true)
    expect(matchesAutoTagSearch('acme/kiln', tag, '#116')).toBe(true)
    expect(matchesAutoTagSearch('acme/kiln', tag, '1a2b3c')).toBe(true)
    expect(matchesAutoTagSearch('acme/kiln', tag, 'nope')).toBe(false)
  })

  it('历史与自动打 tag 筛选计数准确', () => {
    expect(computeHistoryCounts(data.Queues, '')).toEqual({
      all: 7,
      merged: 3,
      removed: 4,
      conflicts: 2,
      issues: 1,
    })
    expect(computeAutoTagCounts(data.Queues, '')).toEqual({
      all: 4,
      active: 1,
      failed: 1,
      planned: 1,
      skipped: 1,
    })

    const kiln = data.Queues[0]
    if (!kiln) throw new Error('应包含 acme/kiln')
    expect(filterHistoryEntries(kiln.Recent, 'issues').map((e) => e.PR)).toEqual([95])
    expect(filterHistoryEntries(kiln.Recent, 'merged').map((e) => e.PR)).toEqual([103, 99, 95])
    expect(filterAutoTagEntries(kiln.AutoTags, 'active').map((t) => t.Tag)).toEqual(['v0.4.4'])
    expect(filterAutoTagEntries(kiln.AutoTags, 'failed').map((t) => t.Tag)).toEqual(['v0.4.3'])
  })

  it('enqueuedBy 返回双语入队说明', () => {
    expect(enqueuedBy('github:alice')).toBe('alice（加 label）')
    expect(enqueuedBy('admin')).toBe('admin')
    expect(enqueuedBy('auto')).toBe('Kiln（验证通过后自动入队）')
    expect(enqueuedBy('')).toBe('未知')
    expect(enqueuedBy('github:alice', 'en')).toBe('alice (added the label)')
    expect(enqueuedBy('admin', 'en')).toBe('admin')
    expect(enqueuedBy('auto', 'en')).toBe('Kiln (queued automatically after checks passed)')
    expect(enqueuedBy('', 'en')).toBe('unknown')
  })
})

describe('merge_queue state parsing & reconciliation', () => {
  it('parseUIState 校验损坏或不合法字段并安全回退', () => {
    expect(parseUIState(null)).toBeNull()
    expect(parseUIState([])).toBeNull()
    expect(
      parseUIState({
        tab: 'bogus',
        repo: 123,
        search: 'main',
        historyFilter: 'issues',
        autoTagFilter: 'invalid',
        expandedRepos: { a: true, b: 'nope', c: false },
      }),
    ).toEqual({
      tab: 'queued',
      repo: '',
      search: 'main',
      historyFilter: 'issues',
      autoTagFilter: 'all',
      expandedRepos: { a: true, c: false },
    })
  })

  it('reconcileUIState 在单仓库视图或目标仓库消失时重置 repo 范围，保留标签页与筛选', () => {
    const chosen: MergeQueueUIState = {
      ...INITIAL_UI_STATE,
      tab: 'autotags',
      repo: 'acme/missing',
      autoTagFilter: 'failed',
    }
    expect(reconcileUIState(chosen, data)).toEqual({
      ...chosen,
      repo: '',
    })

    const singleRepoData = { ...data, Repo: 'acme/kiln', Queues: data.Queues.slice(0, 1) }
    const withNotes: MergeQueueUIState = {
      ...INITIAL_UI_STATE,
      tab: 'history',
      repo: 'acme/notes',
      historyFilter: 'issues',
    }
    expect(reconcileUIState(withNotes, singleRepoData)).toEqual({
      ...withNotes,
      repo: '',
    })
  })
})
