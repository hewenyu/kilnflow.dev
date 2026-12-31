import { upgradeTone, type RunnerUpgrade, type RunnerView } from '../../components/RunnerSchema'

export type UpgradeStatusFilter = 'all' | 'available' | 'running' | 'failed' | 'upToDate' | 'unsupported'
export type UpgradeStatusBucket = Exclude<UpgradeStatusFilter, 'all'>

export interface UpgradeUIState {
  query: string
  status: UpgradeStatusFilter
  pool: string
}

export const UPGRADE_STORAGE_KEY = 'kiln.settings.upgrade.ui.v1'

export function defaultUpgradeUIState(): UpgradeUIState {
  return { query: '', status: 'all', pool: '' }
}

function isUpgradeStatusFilter(v: unknown): v is UpgradeStatusFilter {
  return (
    v === 'all' ||
    v === 'available' ||
    v === 'running' ||
    v === 'failed' ||
    v === 'upToDate' ||
    v === 'unsupported'
  )
}

export function parseUpgradeUIState(raw: unknown): UpgradeUIState | null {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return null
  const base = defaultUpgradeUIState()
  const rec: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(raw)) rec[k] = v
  const query = typeof rec.query === 'string' ? rec.query : base.query
  const status = isUpgradeStatusFilter(rec.status) ? rec.status : base.status
  const pool = typeof rec.pool === 'string' ? rec.pool : base.pool
  return { query, status, pool }
}

/** runnerFailureMessage 返回该 Runner 的升级失败/回滚原因或版本检查失败原文。 */
export function runnerFailureMessage(u: RunnerUpgrade | null | undefined): string {
  if (!u) return ''
  return u.Error || u.Request?.Error || ''
}

export function hasUpgradeAttention(r: RunnerView): boolean {
  const u = r.Upgrade
  if (!u) return false
  if (upgradeTone(r, u) === 'bad') return true
  if (u.CheckError !== '') return true
  return false
}

export function classifyRunnerUpgrade(r: RunnerView): UpgradeStatusBucket {
  const u = r.Upgrade
  if (!u) return 'unsupported'
  const tone = upgradeTone(r, u)
  if (tone === 'bad' || u.CheckError !== '') return 'failed'
  if (tone === 'run' || u.CheckPending) return 'running'
  if (tone === 'warn') return 'available'
  if (tone === 'ok') return 'upToDate'
  return 'unsupported'
}

const urgencyRank: Readonly<Record<UpgradeStatusBucket, number>> = {
  failed: 0,
  running: 1,
  available: 2,
  upToDate: 3,
  unsupported: 4,
}

export function sortRunnersByUrgency(runners: readonly RunnerView[]): RunnerView[] {
  return [...runners].sort((a, b) => {
    const rankDiff = urgencyRank[classifyRunnerUpgrade(a)] - urgencyRank[classifyRunnerUpgrade(b)]
    if (rankDiff !== 0) return rankDiff
    return a.Name.localeCompare(b.Name)
  })
}

export function matchesUpgradeSearch(r: RunnerView, normalizedQuery: string): boolean {
  if (!normalizedQuery) return true
  const u = r.Upgrade
  const haystack = [
    r.Name,
    r.Pool,
    r.Version,
    ...r.Platforms,
    u?.Latest ?? '',
    u?.Current ?? '',
    u?.Package ?? '',
    u?.Error ?? '',
    u?.Request?.Error ?? '',
    u?.CheckError ?? '',
  ]
  return haystack.some((part) => part.toLowerCase().includes(normalizedQuery))
}

export function registryHost(url: string): string {
  try {
    return new URL(url).host || url
  } catch {
    return url
  }
}

export function hasUpgradeDetails(u: RunnerUpgrade | null | undefined): boolean {
  if (!u) return false
  return Boolean(u.Package || u.Previous || u.Request || u.CheckedAt || u.Current)
}
