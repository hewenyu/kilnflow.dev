import { useCallback, useEffect } from 'react'
import type { RunnerCounts, RunnerView } from '../../components/RunnerSchema'
import { useSessionState } from '../../lib/sessionState'
import {
  collectAvailablePlatforms,
  collectAvailablePools,
  type RunnerGroupBy,
  type RunnerKindFilter,
  type RunnerScope,
} from './metrics'

export const RUNNERS_UI_STORAGE_KEY = 'kiln.runners.ui.v1'

export interface RunnersUIState {
  scope: RunnerScope
  search: string
  pool: string
  platform: string
  kind: RunnerKindFilter
  groupBy: RunnerGroupBy
  expandedGroups: Record<string, boolean>
}

export interface RunnersStateSource {
  Runners: readonly RunnerView[]
  Counts: RunnerCounts
  State: string
  Pool: string
  Pools: readonly string[]
}

function isPlainRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function isRunnerScope(v: unknown): v is RunnerScope {
  return v === 'active' || v === 'busy' || v === 'attention' || v === 'all' || v === 'revoked'
}

function isRunnerKindFilter(v: unknown): v is RunnerKindFilter {
  return v === 'all' || v === 'persistent' || v === 'ephemeral'
}

function isRunnerGroupBy(v: unknown): v is RunnerGroupBy {
  return v === 'pool' || v === 'flat' || v === 'platform'
}

function parseExpanded(raw: unknown): Record<string, boolean> {
  if (!isPlainRecord(raw)) return {}
  const out: Record<string, boolean> = {}
  for (const [k, v] of Object.entries(raw)) {
    if (typeof v === 'boolean') out[k] = v
  }
  return out
}

export function defaultRunnersUIState(): RunnersUIState {
  return {
    scope: 'active',
    search: '',
    pool: '',
    platform: '',
    kind: 'all',
    groupBy: 'pool',
    expandedGroups: {},
  }
}

export function parseRunnersUIState(raw: unknown): RunnersUIState | null {
  if (!isPlainRecord(raw)) return null
  const base = defaultRunnersUIState()
  return {
    scope: isRunnerScope(raw.scope) ? raw.scope : base.scope,
    search: typeof raw.search === 'string' ? raw.search : base.search,
    pool: typeof raw.pool === 'string' ? raw.pool : base.pool,
    platform: typeof raw.platform === 'string' ? raw.platform : base.platform,
    kind: isRunnerKindFilter(raw.kind) ? raw.kind : base.kind,
    groupBy: isRunnerGroupBy(raw.groupBy) ? raw.groupBy : base.groupBy,
    expandedGroups: parseExpanded(raw.expandedGroups),
  }
}

export function serverStateToScope(serverState: string): RunnerScope | null {
  switch (serverState) {
    case 'revoked':
      return 'revoked'
    case 'busy':
      return 'busy'
    case 'offline':
      return 'attention'
    case 'online':
    case 'accepting':
    case 'paused':
      return 'active'
    default:
      return null
  }
}

export function reconcilePersistedState(state: RunnersUIState, data: RunnersStateSource): RunnersUIState {
  if (data.State !== '' || data.Pool !== '') {
    return state
  }

  let { scope, pool, platform, kind } = state

  if (scope === 'revoked' && data.Counts.Revoked === 0 && !data.Runners.some((r) => r.Revoked)) {
    scope = 'active'
  }

  const availablePools = collectAvailablePools(data.Pools, data.Runners)
  if (pool !== '' && !availablePools.includes(pool)) {
    pool = ''
  }

  const availablePlatforms = collectAvailablePlatforms(data.Runners)
  if (platform !== '' && !availablePlatforms.includes(platform)) {
    platform = ''
  }

  const hasEphemeral = data.Runners.some((r) => r.Ephemeral)
  const hasPersistent = data.Runners.some((r) => !r.Ephemeral)
  if (kind === 'ephemeral' && !hasEphemeral) kind = 'all'
  else if (kind === 'persistent' && !hasPersistent) kind = 'all'

  if (scope === state.scope && pool === state.pool && platform === state.platform && kind === state.kind) {
    return state
  }
  return { ...state, scope, pool, platform, kind }
}

export function reconcileRunnersUIState(state: RunnersUIState, data: RunnersStateSource): RunnersUIState {
  const cleaned = reconcilePersistedState(state, data)
  const forcedScope = serverStateToScope(data.State)
  const scope = forcedScope ?? cleaned.scope
  const pool = data.Pool !== '' ? data.Pool : cleaned.pool

  const availablePlatforms = collectAvailablePlatforms(data.Runners)
  const platform = cleaned.platform !== '' && !availablePlatforms.includes(cleaned.platform) ? '' : cleaned.platform

  const hasEphemeral = data.Runners.some((r) => r.Ephemeral)
  const hasPersistent = data.Runners.some((r) => !r.Ephemeral)
  let kind = cleaned.kind
  if (kind === 'ephemeral' && !hasEphemeral) kind = 'all'
  else if (kind === 'persistent' && !hasPersistent) kind = 'all'

  if (scope === cleaned.scope && pool === cleaned.pool && platform === cleaned.platform && kind === cleaned.kind) {
    return cleaned
  }
  return { ...cleaned, scope, pool, platform, kind }
}

export function useRunnersUIState(data: RunnersStateSource) {
  const [rawState, setRawState] = useSessionState<RunnersUIState>(
    RUNNERS_UI_STORAGE_KEY,
    defaultRunnersUIState(),
    parseRunnersUIState,
  )

  const persisted = reconcilePersistedState(rawState, data)
  const state = reconcileRunnersUIState(persisted, data)

  useEffect(() => {
    if (persisted !== rawState) {
      setRawState(persisted)
    }
  }, [persisted, rawState, setRawState])

  const setScope = useCallback(
    (scope: RunnerScope) => {
      setRawState((prev) => ({ ...prev, scope }))
    },
    [setRawState],
  )

  const setSearch = useCallback(
    (search: string) => {
      setRawState((prev) => ({ ...prev, search }))
    },
    [setRawState],
  )

  const setPool = useCallback(
    (pool: string) => {
      setRawState((prev) => ({ ...prev, pool }))
    },
    [setRawState],
  )

  const setPlatform = useCallback(
    (platform: string) => {
      setRawState((prev) => ({ ...prev, platform }))
    },
    [setRawState],
  )

  const setKind = useCallback(
    (kind: RunnerKindFilter) => {
      setRawState((prev) => ({ ...prev, kind }))
    },
    [setRawState],
  )

  const setGroupBy = useCallback(
    (groupBy: RunnerGroupBy) => {
      setRawState((prev) => ({ ...prev, groupBy }))
    },
    [setRawState],
  )

  const setGroupExpanded = useCallback(
    (key: string, expanded: boolean) => {
      setRawState((prev) => ({
        ...prev,
        expandedGroups: { ...prev.expandedGroups, [key]: expanded },
      }))
    },
    [setRawState],
  )

  const setManyGroupsExpanded = useCallback(
    (entries: readonly [string, boolean][]) => {
      setRawState((prev) => {
        const next = { ...prev.expandedGroups }
        for (const [k, v] of entries) next[k] = v
        return { ...prev, expandedGroups: next }
      })
    },
    [setRawState],
  )

  const resetFilters = useCallback(() => {
    setRawState((prev) => ({
      ...prev,
      scope: 'active',
      search: '',
      pool: '',
      platform: '',
      kind: 'all',
    }))
  }, [setRawState])

  return {
    state,
    setScope,
    setSearch,
    setPool,
    setPlatform,
    setKind,
    setGroupBy,
    setGroupExpanded,
    setManyGroupsExpanded,
    resetFilters,
  }
}
