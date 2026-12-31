import { toDate } from '../../lib/format'
import type { Entry, RunnerCacheData } from './schema'

export const CACHE_STORAGE_KEY = 'kiln.runnerCache.ui.v1'
export const SHARED_REPO_FILTER = '__shared__'

export type CacheTab = 'inventory' | 'purge' | 'history'
export type CacheSortBy = 'size' | 'lastUsed' | 'name'
export type CacheGroupBy = 'flat' | 'kind' | 'repo'

export interface CacheUIState {
  tab: CacheTab
  search: string
  kind: string
  repo: string
  sortBy: CacheSortBy
  groupBy: CacheGroupBy
}

export interface PurgeScopeDraft {
  repo: string
  kinds: string[]
  domain: string
}

export interface CategorySlice {
  kind: string
  bytes: number
  count: number
  pct: number
  pctRounded: number
}

export interface EntryGroup {
  key: string
  entries: Entry[]
  bytes: number
  pctRounded: number
}

export interface DiskMetrics {
  usedPct: number
  freePct: number
  tone: 'ok' | 'warn' | 'danger'
}

export function defaultCacheUIState(): CacheUIState {
  return {
    tab: 'inventory',
    search: '',
    kind: '',
    repo: '',
    sortBy: 'size',
    groupBy: 'flat',
  }
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function isCacheTab(v: unknown): v is CacheTab {
  return v === 'inventory' || v === 'purge' || v === 'history'
}

function isCacheSortBy(v: unknown): v is CacheSortBy {
  return v === 'size' || v === 'lastUsed' || v === 'name'
}

function isCacheGroupBy(v: unknown): v is CacheGroupBy {
  return v === 'flat' || v === 'kind' || v === 'repo'
}

export function parseCacheUIState(raw: unknown): CacheUIState | null {
  if (!isRecord(raw)) return null
  const base = defaultCacheUIState()
  return {
    tab: isCacheTab(raw.tab) ? raw.tab : base.tab,
    search: typeof raw.search === 'string' ? raw.search : base.search,
    kind: typeof raw.kind === 'string' ? raw.kind : base.kind,
    repo: typeof raw.repo === 'string' ? raw.repo : base.repo,
    sortBy: isCacheSortBy(raw.sortBy) ? raw.sortBy : base.sortBy,
    groupBy: isCacheGroupBy(raw.groupBy) ? raw.groupBy : base.groupBy,
  }
}

export function entryKinds(entries: readonly Entry[]): string[] {
  const seen = new Set<string>()
  for (const e of entries) {
    if (e.Kind) seen.add(e.Kind)
  }
  return Array.from(seen)
}

export function entryRepos(entries: readonly Entry[]): { repos: string[]; hasShared: boolean } {
  const repos = new Set<string>()
  let hasShared = false
  for (const e of entries) {
    if (e.Repo) repos.add(e.Repo)
    else hasShared = true
  }
  return { repos: Array.from(repos).sort((a, b) => a.localeCompare(b)), hasShared }
}

export function reconcileCacheUIState(
  state: CacheUIState,
  data: RunnerCacheData,
  canPurge: boolean,
  autoActivatePurge: boolean,
): CacheUIState {
  let tab = state.tab
  if (autoActivatePurge && canPurge) tab = 'purge'
  else if (tab === 'purge' && !canPurge) tab = 'inventory'

  const kinds = new Set(entryKinds(data.Entries))
  const kind = state.kind !== '' && kinds.has(state.kind) ? state.kind : ''

  const { repos, hasShared } = entryRepos(data.Entries)
  const repoSet = new Set(repos)
  const repo =
    state.repo === SHARED_REPO_FILTER
      ? hasShared
        ? SHARED_REPO_FILTER
        : ''
      : state.repo !== '' && repoSet.has(state.repo)
        ? state.repo
        : ''

  if (tab === state.tab && kind === state.kind && repo === state.repo) return state
  return { ...state, tab, kind, repo }
}

export function buildCategoryBreakdown(entries: readonly Entry[], totalBytes: number): CategorySlice[] {
  const map = new Map<string, { bytes: number; count: number }>()
  let sumBytes = 0
  for (const e of entries) {
    const cur = map.get(e.Kind) ?? { bytes: 0, count: 0 }
    cur.bytes += e.Size
    cur.count += 1
    sumBytes += e.Size
    map.set(e.Kind, cur)
  }
  const denom = totalBytes > 0 ? totalBytes : sumBytes
  return Array.from(map, ([kind, stats]) => {
    const pct = denom > 0 ? (stats.bytes / denom) * 100 : 0
    return {
      kind,
      bytes: stats.bytes,
      count: stats.count,
      pct,
      pctRounded: Math.round(pct),
    }
  }).sort((a, b) => b.bytes - a.bytes || b.count - a.count || a.kind.localeCompare(b.kind))
}

export function diskMetrics(diskFree: number, diskTotal: number): DiskMetrics {
  if (diskTotal <= 0) return { usedPct: 0, freePct: 0, tone: 'ok' }
  const freeRatio = Math.max(0, Math.min(1, diskFree / diskTotal))
  const usedPct = Math.max(0, Math.min(100, ((diskTotal - diskFree) / diskTotal) * 100))
  const freePct = Math.round(freeRatio * 100)
  const tone = freeRatio < 0.05 ? 'danger' : freeRatio < 0.15 ? 'warn' : 'ok'
  return { usedPct, freePct, tone }
}

export function filterEntries(
  entries: readonly Entry[],
  filters: Pick<CacheUIState, 'search' | 'kind' | 'repo'>,
): Entry[] {
  const q = filters.search.trim().toLowerCase()
  return entries.filter((e) => {
    if (filters.kind && e.Kind !== filters.kind) return false
    if (filters.repo === SHARED_REPO_FILTER) {
      if (e.Repo !== '') return false
    } else if (filters.repo && e.Repo !== filters.repo) {
      return false
    }
    if (!q) return true
    return (
      e.Name.toLowerCase().includes(q) ||
      e.Path.toLowerCase().includes(q) ||
      e.Repo.toLowerCase().includes(q) ||
      e.Kind.toLowerCase().includes(q) ||
      e.Platform.toLowerCase().includes(q) ||
      e.Domain.toLowerCase().includes(q)
    )
  })
}

function lastUsedMs(e: Entry): number {
  const d = toDate(e.LastUsed)
  return d ? d.getTime() : -1
}

export function sortEntries(entries: readonly Entry[], sortBy: CacheSortBy): Entry[] {
  return [...entries].sort((a, b) => {
    switch (sortBy) {
      case 'size':
        return b.Size - a.Size || (a.Name || a.Path).localeCompare(b.Name || b.Path) || a.Path.localeCompare(b.Path)
      case 'lastUsed':
        return lastUsedMs(b) - lastUsedMs(a) || b.Size - a.Size || a.Path.localeCompare(b.Path)
      case 'name':
        return (a.Name || a.Path).localeCompare(b.Name || b.Path) || b.Size - a.Size || a.Path.localeCompare(b.Path)
      default: {
        const _exhaustive: never = sortBy
        return _exhaustive
      }
    }
  })
}

export function groupEntries(
  entries: readonly Entry[],
  groupBy: Exclude<CacheGroupBy, 'flat'>,
  totalBytes: number,
): EntryGroup[] {
  const map = new Map<string, { entries: Entry[]; bytes: number }>()
  for (const e of entries) {
    const key = groupBy === 'kind' ? e.Kind : e.Repo
    const cur = map.get(key) ?? { entries: [], bytes: 0 }
    cur.entries.push(e)
    cur.bytes += e.Size
    map.set(key, cur)
  }
  return Array.from(map, ([key, group]) => ({
    key,
    entries: group.entries,
    bytes: group.bytes,
    pctRounded: totalBytes > 0 ? Math.round((group.bytes / totalBytes) * 100) : 0,
  })).sort((a, b) => b.bytes - a.bytes || b.entries.length - a.entries.length || a.key.localeCompare(b.key))
}

export function buildScopeDraft(entry: Entry, data: Pick<RunnerCacheData, 'Repos' | 'Kinds' | 'Domains'>): PurgeScopeDraft {
  return {
    repo: entry.Repo && data.Repos.includes(entry.Repo) ? entry.Repo : '',
    kinds: entry.Kind && data.Kinds.includes(entry.Kind) ? [entry.Kind] : [],
    domain: entry.Domain && data.Domains.includes(entry.Domain) ? entry.Domain : '',
  }
}
