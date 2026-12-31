import {
  upgradeTone,
  upgrading,
  type BootingElastic,
  type RunnerCounts,
  type RunnerView,
} from '../../components/RunnerSchema'

export type RunnerScope = 'active' | 'busy' | 'attention' | 'all' | 'revoked'
export type RunnerKindFilter = 'all' | 'persistent' | 'ephemeral'
export type RunnerGroupBy = 'pool' | 'flat' | 'platform'

export const AUTO_COLLAPSE_POOL_THRESHOLD = 3

const MEM_UNITS: Readonly<Record<string, number>> = {
  B: 1,
  KB: 1000,
  MB: 1000 ** 2,
  GB: 1000 ** 3,
  TB: 1000 ** 4,
  PB: 1000 ** 5,
  KIB: 1024,
  MIB: 1024 ** 2,
  GIB: 1024 ** 3,
  TIB: 1024 ** 4,
  PIB: 1024 ** 5,
}

export function parseCPU(raw: string): number {
  const n = Number.parseFloat(raw.trim())
  return Number.isFinite(n) && n > 0 ? n : 0
}

export function parseMemoryBytes(raw: string): number {
  const m = /^\s*([0-9]+(?:\.[0-9]+)?)\s*([A-Za-z]+)?\s*$/.exec(raw)
  if (!m) return 0
  const val = Number.parseFloat(m[1] ?? '')
  if (!Number.isFinite(val) || val <= 0) return 0
  const unit = (m[2] ?? 'B').toUpperCase()
  const factor = MEM_UNITS[unit] ?? 1
  return val * factor
}

export function formatCPUNum(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0'
  const rounded = Math.round(n * 10) / 10
  return Number.isInteger(rounded) ? String(rounded) : rounded.toFixed(1)
}

export function usagePercent(allocated: number, allocatable: number): number | null {
  if (!Number.isFinite(allocatable) || allocatable <= 0) return null
  if (!Number.isFinite(allocated) || allocated <= 0) return 0
  return Math.min(100, Math.round((allocated / allocatable) * 100))
}

export function isOffline(r: RunnerView): boolean {
  return !r.Revoked && !r.Online
}

export function isPaused(r: RunnerView): boolean {
  return !r.Revoked && r.Drain
}

export function isUpgradeFailed(r: RunnerView): boolean {
  return !r.Revoked && r.Upgrade != null && upgradeTone(r, r.Upgrade) === 'bad'
}

export function isUpgradeAvailable(r: RunnerView): boolean {
  return !r.Revoked && r.Upgrade != null && upgradeTone(r, r.Upgrade) === 'warn'
}

export function isUpgrading(r: RunnerView): boolean {
  return !r.Revoked && r.Upgrade != null && upgrading(r.Upgrade) !== null
}

export function needsAttention(r: RunnerView): boolean {
  return !r.Revoked && (!r.Online || isUpgradeFailed(r) || isUpgradeAvailable(r))
}

export function platformGroupKey(platforms: readonly string[]): string {
  if (platforms.length === 0) return '—'
  return [...platforms].sort().join(', ')
}

export function matchesSearch(r: RunnerView, rawQuery: string): boolean {
  const q = rawQuery.trim().toLowerCase()
  if (q === '') return true
  if (r.Name.toLowerCase().includes(q)) return true
  if (r.Pool.toLowerCase().includes(q)) return true
  if (r.Version.toLowerCase().includes(q)) return true
  if (r.Platforms.some((p) => p.toLowerCase().includes(q))) return true
  if (r.Executors.some((e) => e.toLowerCase().includes(q))) return true
  return r.Jobs.some(
    (j) =>
      j.Name.toLowerCase().includes(q) ||
      j.Repo.toLowerCase().includes(q) ||
      j.Workflow.toLowerCase().includes(q),
  )
}

export function matchesScope(r: RunnerView, scope: RunnerScope): boolean {
  switch (scope) {
    case 'active':
      return !r.Revoked
    case 'busy':
      return r.Jobs.length > 0
    case 'attention':
      return needsAttention(r)
    case 'revoked':
      return r.Revoked
    case 'all':
      return true
    default: {
      const _exhaustive: never = scope
      return _exhaustive
    }
  }
}

export function matchesKind(r: RunnerView, kind: RunnerKindFilter): boolean {
  switch (kind) {
    case 'all':
      return true
    case 'persistent':
      return !r.Ephemeral
    case 'ephemeral':
      return r.Ephemeral
    default: {
      const _exhaustive: never = kind
      return _exhaustive
    }
  }
}

export interface RunnerFilterInput {
  scope: RunnerScope
  search: string
  pool: string
  platform: string
  kind: RunnerKindFilter
}

export function filterRunners(runners: readonly RunnerView[], f: RunnerFilterInput): RunnerView[] {
  return runners.filter((r) => {
    if (!matchesScope(r, f.scope)) return false
    if (f.pool !== '' && r.Pool !== f.pool) return false
    if (f.platform !== '' && !r.Platforms.includes(f.platform)) return false
    if (!matchesKind(r, f.kind)) return false
    return matchesSearch(r, f.search)
  })
}

export interface FleetMetrics {
  activeTotal: number
  activeInList: number
  busyRunners: number
  attentionRunners: number
  revokedInList: number
  ephemeralCount: number
  bootingElasticCount: number
  allocatedCPU: number
  allocatableCPU: number
  hasCapacity: boolean
  noAccepting: boolean
  offlineCount: number
  upgradeFailedCount: number
  upgradeAvailableCount: number
  upgradingCount: number
  attentionDangerCount: number
  attentionWarnCount: number
  attentionTotal: number
}

export function computeFleetMetrics(
  runners: readonly RunnerView[],
  counts: RunnerCounts,
  bootingElastic: readonly BootingElastic[],
): FleetMetrics {
  let activeInList = 0
  let busyRunners = 0
  let attentionRunners = 0
  let revokedInList = 0
  let ephemeralCount = 0
  let allocatedCPU = 0
  let allocatableCPU = 0
  let hasCapacity = false
  let upgradeFailedCount = 0
  let upgradeAvailableCount = 0
  let upgradingCount = 0

  for (const r of runners) {
    if (r.Revoked) {
      revokedInList++
    } else {
      activeInList++
      if (r.Ephemeral) ephemeralCount++
      if (r.Capacity) {
        hasCapacity = true
        allocatedCPU += parseCPU(r.Capacity.Allocated.CPU)
        allocatableCPU += parseCPU(r.Capacity.Allocatable.CPU)
      }
      if (isUpgradeFailed(r)) upgradeFailedCount++
      if (isUpgradeAvailable(r)) upgradeAvailableCount++
      if (isUpgrading(r)) upgradingCount++
      if (needsAttention(r)) attentionRunners++
    }
    if (r.Jobs.length > 0) busyRunners++
  }

  const activeTotal = Math.max(0, counts.Total - counts.Revoked)
  const noAccepting = counts.Total > 0 && counts.Accepting === 0
  const offlineCount = counts.Offline
  const attentionDangerCount = (noAccepting ? 1 : 0) + upgradeFailedCount
  const attentionWarnCount = offlineCount + upgradeAvailableCount
  const attentionTotal = attentionDangerCount + attentionWarnCount

  return {
    activeTotal: activeTotal || activeInList,
    activeInList,
    busyRunners,
    attentionRunners,
    revokedInList,
    ephemeralCount,
    bootingElasticCount: bootingElastic.length,
    allocatedCPU,
    allocatableCPU,
    hasCapacity,
    noAccepting,
    offlineCount,
    upgradeFailedCount,
    upgradeAvailableCount,
    upgradingCount,
    attentionDangerCount,
    attentionWarnCount,
    attentionTotal,
  }
}

export interface RunnerGroup {
  key: string
  title: string
  runners: RunnerView[]
  onlineCount: number
  jobCount: number
  offlineCount: number
  failedUpgradeCount: number
  attentionCount: number
  allocatedCPU: number
  allocatableCPU: number
  hasCapacity: boolean
}

function sortGroupRunners(list: RunnerView[]): RunnerView[] {
  return [...list].sort((a, b) => {
    const aRev = a.Revoked ? 1 : 0
    const bRev = b.Revoked ? 1 : 0
    if (aRev !== bRev) return aRev - bRev
    return a.Name.localeCompare(b.Name)
  })
}

export function groupRunners(runners: readonly RunnerView[], groupBy: Exclude<RunnerGroupBy, 'flat'>): RunnerGroup[] {
  const buckets = new Map<string, RunnerView[]>()
  for (const r of runners) {
    const title = groupBy === 'pool' ? r.Pool : platformGroupKey(r.Platforms)
    const bucket = buckets.get(title)
    if (bucket) bucket.push(r)
    else buckets.set(title, [r])
  }

  const titles = [...buckets.keys()].sort((a, b) => a.localeCompare(b))
  return titles.map((title) => {
    const items = sortGroupRunners(buckets.get(title) ?? [])
    let onlineCount = 0
    let jobCount = 0
    let offlineCount = 0
    let failedUpgradeCount = 0
    let attentionCount = 0
    let allocatedCPU = 0
    let allocatableCPU = 0
    let hasCapacity = false

    for (const r of items) {
      jobCount += r.Jobs.length
      if (!r.Revoked) {
        if (r.Online) onlineCount++
        else offlineCount++
        if (isUpgradeFailed(r)) failedUpgradeCount++
        if (needsAttention(r)) attentionCount++
        if (r.Capacity) {
          hasCapacity = true
          allocatedCPU += parseCPU(r.Capacity.Allocated.CPU)
          allocatableCPU += parseCPU(r.Capacity.Allocatable.CPU)
        }
      }
    }

    return {
      key: `${groupBy}:${title}`,
      title,
      runners: items,
      onlineCount,
      jobCount,
      offlineCount,
      failedUpgradeCount,
      attentionCount,
      allocatedCPU,
      allocatableCPU,
      hasCapacity,
    }
  })
}

export function isGroupExpanded(
  group: RunnerGroup,
  totalGroups: number,
  expandedGroups: Readonly<Record<string, boolean>>,
  forceExpand: boolean,
): boolean {
  if (Object.hasOwn(expandedGroups, group.key)) return Boolean(expandedGroups[group.key])
  if (forceExpand || totalGroups <= 1) return true
  if (totalGroups > AUTO_COLLAPSE_POOL_THRESHOLD && group.jobCount === 0 && group.attentionCount === 0) return false
  return true
}

export function runnerURL(name: string): string {
  return `/runners/detail/${encodeURIComponent(name)}`
}

export function runnersURL(state: string, pool: string): string {
  const q = new URLSearchParams()
  if (state) q.set('state', state)
  if (pool) q.set('pool', pool)
  const s = q.toString()
  return s ? `/runners?${s}` : '/runners'
}

export function collectAvailablePools(pools: readonly string[], runners: readonly RunnerView[]): string[] {
  const set = new Set<string>(pools)
  for (const r of runners) if (r.Pool) set.add(r.Pool)
  return [...set].sort((a, b) => a.localeCompare(b))
}

export function collectAvailablePlatforms(runners: readonly RunnerView[]): string[] {
  const set = new Set<string>()
  for (const r of runners) {
    for (const p of r.Platforms) if (p) set.add(p)
  }
  return [...set].sort((a, b) => a.localeCompare(b))
}
