import { useCallback, useMemo } from 'react'
import { useSessionState } from '../../lib/sessionState'
import type { MergeQueueData } from './schema'

export type MergeQueueTab = 'queued' | 'history' | 'autotags'
export type HistoryFilter = 'all' | 'merged' | 'removed' | 'issues'
export type AutoTagFilter = 'all' | 'active' | 'failed' | 'planned' | 'skipped'

export interface MergeQueueUIState {
  tab: MergeQueueTab
  repo: string
  search: string
  historyFilter: HistoryFilter
  autoTagFilter: AutoTagFilter
  expandedRepos: Record<string, boolean>
}

export const STORAGE_KEY = 'kiln.mergeQueue.ui.v1'

export const INITIAL_UI_STATE: MergeQueueUIState = {
  tab: 'queued',
  repo: '',
  search: '',
  historyFilter: 'all',
  autoTagFilter: 'all',
  expandedRepos: {},
}

function isTab(v: unknown): v is MergeQueueTab {
  return v === 'queued' || v === 'history' || v === 'autotags'
}

function isHistoryFilter(v: unknown): v is HistoryFilter {
  return v === 'all' || v === 'merged' || v === 'removed' || v === 'issues'
}

function isAutoTagFilter(v: unknown): v is AutoTagFilter {
  return v === 'all' || v === 'active' || v === 'failed' || v === 'planned' || v === 'skipped'
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function parseExpanded(raw: unknown): Record<string, boolean> {
  if (!isRecord(raw)) return {}
  const out: Record<string, boolean> = {}
  for (const [k, v] of Object.entries(raw)) {
    if (typeof v === 'boolean') out[k] = v
  }
  return out
}

export function parseUIState(raw: unknown): MergeQueueUIState | null {
  if (!isRecord(raw)) return null
  return {
    tab: isTab(raw.tab) ? raw.tab : INITIAL_UI_STATE.tab,
    repo: typeof raw.repo === 'string' ? raw.repo : INITIAL_UI_STATE.repo,
    search: typeof raw.search === 'string' ? raw.search : INITIAL_UI_STATE.search,
    historyFilter: isHistoryFilter(raw.historyFilter) ? raw.historyFilter : INITIAL_UI_STATE.historyFilter,
    autoTagFilter: isAutoTagFilter(raw.autoTagFilter) ? raw.autoTagFilter : INITIAL_UI_STATE.autoTagFilter,
    expandedRepos: parseExpanded(raw.expandedRepos),
  }
}

export function reconcileUIState(state: MergeQueueUIState, data: MergeQueueData): MergeQueueUIState {
  let repo = state.repo
  if (data.Repo !== '') {
    repo = ''
  } else if (repo !== '' && !data.Queues.some((q) => q.Repo === repo)) {
    repo = ''
  }

  if (repo === state.repo) return state
  return { ...state, repo }
}

export interface JumpTarget {
  tab: MergeQueueTab
  repo?: string
  search?: string
  historyFilter?: HistoryFilter
  autoTagFilter?: AutoTagFilter
}

export function useMergeQueueUIState(data: MergeQueueData) {
  const [rawState, setRawState] = useSessionState(STORAGE_KEY, INITIAL_UI_STATE, parseUIState)
  const state = useMemo(() => reconcileUIState(rawState, data), [rawState, data])

  const setTab = useCallback(
    (tab: MergeQueueTab) => {
      setRawState((prev) => ({ ...prev, tab }))
    },
    [setRawState],
  )

  const setRepo = useCallback(
    (repo: string) => {
      setRawState((prev) => ({ ...prev, repo }))
    },
    [setRawState],
  )

  const setSearch = useCallback(
    (search: string) => {
      setRawState((prev) => ({ ...prev, search }))
    },
    [setRawState],
  )

  const setHistoryFilter = useCallback(
    (historyFilter: HistoryFilter) => {
      setRawState((prev) => ({ ...prev, historyFilter }))
    },
    [setRawState],
  )

  const setAutoTagFilter = useCallback(
    (autoTagFilter: AutoTagFilter) => {
      setRawState((prev) => ({ ...prev, autoTagFilter }))
    },
    [setRawState],
  )

  const toggleGroupExpanded = useCallback(
    (groupKey: string, currentOpen: boolean) => {
      setRawState((prev) => ({
        ...prev,
        expandedRepos: { ...prev.expandedRepos, [groupKey]: !currentOpen },
      }))
    },
    [setRawState],
  )

  const clearGlobalFilters = useCallback(() => {
    setRawState((prev) => ({ ...prev, repo: '', search: '' }))
  }, [setRawState])

  const jumpTo = useCallback(
    (target: JumpTarget) => {
      setRawState((prev) => ({
        ...prev,
        tab: target.tab,
        repo: target.repo !== undefined ? target.repo : prev.repo,
        search: target.search !== undefined ? target.search : prev.search,
        historyFilter: target.historyFilter ?? prev.historyFilter,
        autoTagFilter: target.autoTagFilter ?? prev.autoTagFilter,
      }))
    },
    [setRawState],
  )

  return {
    state,
    setTab,
    setRepo,
    setSearch,
    setHistoryFilter,
    setAutoTagFilter,
    toggleGroupExpanded,
    clearGlobalFilters,
    jumpTo,
  }
}
