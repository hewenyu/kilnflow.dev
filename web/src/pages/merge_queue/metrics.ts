import { lookup } from '../../lib/lookup'
import type { MergeQueueEntry } from '../../lib/schemas'
import type { AutoTag, Queue } from './schema'
import type { AutoTagFilter, HistoryFilter } from './state'

export const IDLE_REPOS_GROUP_KEY = '__idle__'

export const historyGroupKey = (repo: string) => `history:${repo}`
export const autoTagGroupKey = (repo: string) => `autotags:${repo}`

const knownRemovals: Readonly<Record<string, true>> = {
  conflict_author: true,
}

export interface BranchLane {
  baseRef: string
  entries: readonly MergeQueueEntry[]
}

export function splitBranchLanes(entries: readonly MergeQueueEntry[]): BranchLane[] {
  const byBranch = new Map<string, MergeQueueEntry[]>()
  for (const entry of entries) {
    const bucket = byBranch.get(entry.BaseRef)
    if (bucket) {
      bucket.push(entry)
    } else {
      byBranch.set(entry.BaseRef, [entry])
    }
  }
  return [...byBranch.entries()].map(([baseRef, list]) => ({ baseRef, entries: list }))
}

export function isIssueProblem(entry: MergeQueueEntry): boolean {
  return entry.IssuesFailed || (entry.State === 'merged' && (entry.StatusTone === 'bad' || entry.StatusTone === 'warn'))
}

export function isConflictRemoval(entry: MergeQueueEntry): boolean {
  return entry.State !== 'merged' && lookup(knownRemovals, entry.Removal) === true
}

export function isAutoTagActive(tag: AutoTag): boolean {
  return tag.State === 'pending' || tag.State === 'tagging' || tag.State === 'tagged'
}

function normalizeQuery(search: string): string {
  return search.trim().toLowerCase()
}

export function matchesEntrySearch(repo: string, entry: MergeQueueEntry, search: string): boolean {
  const q = normalizeQuery(search)
  if (!q) return true
  const prText = `#${entry.PR}`
  return (
    repo.toLowerCase().includes(q) ||
    prText.includes(q) ||
    entry.BaseRef.toLowerCase().includes(q) ||
    entry.HeadSHA.toLowerCase().includes(q) ||
    entry.MergeSHA.toLowerCase().includes(q) ||
    entry.EnqueuedBy.toLowerCase().includes(q)
  )
}

export function matchesAutoTagSearch(repo: string, tag: AutoTag, search: string): boolean {
  const q = normalizeQuery(search)
  if (!q) return true
  const prText = `#${tag.PR}`
  return (
    repo.toLowerCase().includes(q) ||
    prText.includes(q) ||
    tag.Tag.toLowerCase().includes(q) ||
    tag.SHA.toLowerCase().includes(q) ||
    tag.BaseRef.toLowerCase().includes(q) ||
    tag.MergedBy.toLowerCase().includes(q) ||
    tag.Labels.some((label) => label.toLowerCase().includes(q))
  )
}

export function filterHistoryEntries(entries: readonly MergeQueueEntry[], filter: HistoryFilter): MergeQueueEntry[] {
  switch (filter) {
    case 'all':
      return [...entries]
    case 'merged':
      return entries.filter((e) => e.State === 'merged')
    case 'removed':
      return entries.filter((e) => e.State !== 'merged')
    case 'issues':
      return entries.filter(isIssueProblem)
    default: {
      const _exhaustive: never = filter
      return _exhaustive
    }
  }
}

export function filterAutoTagEntries(tags: readonly AutoTag[], filter: AutoTagFilter): AutoTag[] {
  switch (filter) {
    case 'all':
      return [...tags]
    case 'active':
      return tags.filter(isAutoTagActive)
    case 'failed':
      return tags.filter((t) => t.State === 'failed')
    case 'planned':
      return tags.filter((t) => t.State === 'planned')
    case 'skipped':
      return tags.filter((t) => t.State === 'skipped')
    default: {
      const _exhaustive: never = filter
      return _exhaustive
    }
  }
}

export interface QueueMetrics {
  queuedCount: number
  activeRepoCount: number
  activeBranchCount: number
  idleRepoCount: number
  issuesFailedCount: number
  autoTagFailedCount: number
  conflictCount: number
  attentionCount: number
  urgentAttentionCount: number
  autoTagTotal: number
  autoTagInProgress: number
  autoTagPlanned: number
  autoTagSkipped: number
  recentTotal: number
  mergedCount: number
  removedCount: number
}

export function computeMetrics(queues: readonly Queue[]): QueueMetrics {
  let queuedCount = 0
  let activeRepoCount = 0
  let activeBranchCount = 0
  let idleRepoCount = 0
  let issuesFailedCount = 0
  let autoTagFailedCount = 0
  let conflictCount = 0
  let autoTagTotal = 0
  let autoTagInProgress = 0
  let autoTagPlanned = 0
  let autoTagSkipped = 0
  let recentTotal = 0
  let mergedCount = 0
  let removedCount = 0

  for (const q of queues) {
    if (q.Queued.length > 0) {
      queuedCount += q.Queued.length
      activeRepoCount += 1
      activeBranchCount += splitBranchLanes(q.Queued).length
    } else {
      idleRepoCount += 1
    }

    for (const e of q.Recent) {
      recentTotal += 1
      if (e.State === 'merged') {
        mergedCount += 1
      } else {
        removedCount += 1
        if (isConflictRemoval(e)) conflictCount += 1
      }
      if (e.IssuesFailed) issuesFailedCount += 1
    }

    for (const a of q.AutoTags) {
      autoTagTotal += 1
      if (isAutoTagActive(a)) autoTagInProgress += 1
      else if (a.State === 'failed') autoTagFailedCount += 1
      else if (a.State === 'planned') autoTagPlanned += 1
      else if (a.State === 'skipped') autoTagSkipped += 1
    }
  }

  const urgentAttentionCount = autoTagFailedCount + issuesFailedCount
  const attentionCount = urgentAttentionCount + conflictCount

  return {
    queuedCount,
    activeRepoCount,
    activeBranchCount,
    idleRepoCount,
    issuesFailedCount,
    autoTagFailedCount,
    conflictCount,
    attentionCount,
    urgentAttentionCount,
    autoTagTotal,
    autoTagInProgress,
    autoTagPlanned,
    autoTagSkipped,
    recentTotal,
    mergedCount,
    removedCount,
  }
}

export type AttentionRecord =
  | {
      kind: 'autotag_failed'
      key: string
      repo: string
      repoURL: string
      tag: AutoTag
    }
  | {
      kind: 'issues_failed'
      key: string
      repo: string
      repoURL: string
      entry: MergeQueueEntry
    }

export function collectAttentionRecords(queues: readonly Queue[]): AttentionRecord[] {
  const out: AttentionRecord[] = []
  for (const q of queues) {
    for (const tag of q.AutoTags) {
      if (tag.State === 'failed') {
        out.push({
          kind: 'autotag_failed',
          key: `autotag:${q.Repo}:${tag.SHA}`,
          repo: q.Repo,
          repoURL: q.URL,
          tag,
        })
      }
    }
    for (const entry of q.Recent) {
      if (entry.IssuesFailed) {
        out.push({
          kind: 'issues_failed',
          key: `issues:${q.Repo}:${entry.PR}:${entry.EnqueuedAt}`,
          repo: q.Repo,
          repoURL: q.URL,
          entry,
        })
      }
    }
  }
  return out
}

export interface HistoryCounts {
  all: number
  merged: number
  removed: number
  conflicts: number
  issues: number
}

export function computeHistoryCounts(queues: readonly Queue[], search: string): HistoryCounts {
  let all = 0
  let merged = 0
  let removed = 0
  let conflicts = 0
  let issues = 0

  for (const q of queues) {
    for (const e of q.Recent) {
      if (!matchesEntrySearch(q.Repo, e, search)) continue
      all += 1
      if (e.State === 'merged') {
        merged += 1
      } else {
        removed += 1
        if (isConflictRemoval(e)) conflicts += 1
      }
      if (isIssueProblem(e)) issues += 1
    }
  }

  return { all, merged, removed, conflicts, issues }
}

export interface AutoTagCounts {
  all: number
  active: number
  failed: number
  planned: number
  skipped: number
}

export function computeAutoTagCounts(queues: readonly Queue[], search: string): AutoTagCounts {
  let all = 0
  let active = 0
  let failed = 0
  let planned = 0
  let skipped = 0

  for (const q of queues) {
    for (const a of q.AutoTags) {
      if (!matchesAutoTagSearch(q.Repo, a, search)) continue
      all += 1
      if (isAutoTagActive(a)) active += 1
      else if (a.State === 'failed') failed += 1
      else if (a.State === 'planned') planned += 1
      else if (a.State === 'skipped') skipped += 1
    }
  }

  return { all, active, failed, planned, skipped }
}
