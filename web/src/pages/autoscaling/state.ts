import { useCallback, useEffect, useState } from 'react'
import type { AutoscalingData, FailedTarget } from './schema'

export type AutoscalingTab = 'overview' | 'templates' | 'providers' | 'runtime' | 'usage'
export type TemplateGroupBy = 'provider' | 'platform'
export type RuntimeSubTab = 'instances' | 'disks'
export type UsageViewMode = 'template' | 'provider'

export const ALL_MONTHS_VALUE = '__all__'

export interface AutoscalingUIState {
  tab: AutoscalingTab
  cloudKind: string | null
  providerID: number | null
  templateGroupBy: TemplateGroupBy
  expandedGroups: Record<string, boolean>
  runtimeSubTab: RuntimeSubTab
  usageMonth: string
  usageView: UsageViewMode
}

const STORAGE_KEY = 'kiln.autoscaling.ui.v1'

function isAutoscalingTab(v: unknown): v is AutoscalingTab {
  return v === 'overview' || v === 'templates' || v === 'providers' || v === 'runtime' || v === 'usage'
}

function isTemplateGroupBy(v: unknown): v is TemplateGroupBy {
  return v === 'provider' || v === 'platform'
}

function isRuntimeSubTab(v: unknown): v is RuntimeSubTab {
  return v === 'instances' || v === 'disks'
}

function isUsageViewMode(v: unknown): v is UsageViewMode {
  return v === 'template' || v === 'provider'
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

export function defaultUIState(): AutoscalingUIState {
  return {
    tab: 'overview',
    cloudKind: null,
    providerID: null,
    templateGroupBy: 'provider',
    expandedGroups: {},
    runtimeSubTab: 'instances',
    usageMonth: '',
    usageView: 'template',
  }
}

function parseExpanded(raw: unknown): Record<string, boolean> {
  if (!isRecord(raw)) return {}
  const out: Record<string, boolean> = {}
  for (const [k, v] of Object.entries(raw)) {
    if (typeof v === 'boolean') out[k] = v
  }
  return out
}

export function loadUIState(): AutoscalingUIState {
  const base = defaultUIState()
  try {
    const raw = window.sessionStorage.getItem(STORAGE_KEY)
    if (!raw) return base
    const parsed: unknown = JSON.parse(raw)
    if (!isRecord(parsed)) return base
    const tab = isAutoscalingTab(parsed.tab) ? parsed.tab : base.tab
    const cloudKind = typeof parsed.cloudKind === 'string' && parsed.cloudKind !== '' ? parsed.cloudKind : null
    const providerID = typeof parsed.providerID === 'number' && Number.isInteger(parsed.providerID) ? parsed.providerID : null
    const templateGroupBy = isTemplateGroupBy(parsed.templateGroupBy) ? parsed.templateGroupBy : base.templateGroupBy
    const runtimeSubTab = isRuntimeSubTab(parsed.runtimeSubTab) ? parsed.runtimeSubTab : base.runtimeSubTab
    const usageMonth = typeof parsed.usageMonth === 'string' ? parsed.usageMonth : base.usageMonth
    const usageView = isUsageViewMode(parsed.usageView) ? parsed.usageView : base.usageView
    return {
      tab,
      cloudKind,
      providerID,
      templateGroupBy,
      expandedGroups: parseExpanded(parsed.expandedGroups),
      runtimeSubTab,
      usageMonth,
      usageView,
    }
  } catch {
    return base
  }
}

export function saveUIState(state: AutoscalingUIState): void {
  try {
    window.sessionStorage.setItem(STORAGE_KEY, JSON.stringify(state))
  } catch {
    // 浏览器禁用或隐私模式不可写存储时退化为内存态
  }
}

export function reconcileUIState(state: AutoscalingUIState, data: AutoscalingData, failed: FailedTarget | null): AutoscalingUIState {
  let { tab, cloudKind, providerID } = state
  if (failed?.kind === 'provider') tab = 'providers'
  else if (failed?.kind === 'template') tab = 'templates'

  const kinds = new Set<string>()
  for (const p of data.Providers) if (p.Kind) kinds.add(p.Kind)
  for (const t of data.Templates) if (t.ProviderKind) kinds.add(t.ProviderKind)
  for (const i of data.Instances) if (i.ProviderKind) kinds.add(i.ProviderKind)
  for (const d of data.CacheDisks) if (d.ProviderKind) kinds.add(d.ProviderKind)
  for (const u of data.MonthlyUsage) if (u.ProviderKind) kinds.add(u.ProviderKind)

  if (cloudKind !== null && !kinds.has(cloudKind)) cloudKind = null

  if (providerID !== null) {
    const prov = data.Providers.find((p) => p.ID === providerID)
    if (!prov) {
      providerID = null
    } else if (cloudKind !== null && prov.Kind !== cloudKind) {
      providerID = null
    }
  }

  if (tab === state.tab && cloudKind === state.cloudKind && providerID === state.providerID) return state
  return { ...state, tab, cloudKind, providerID }
}

export interface JumpTarget {
  tab: AutoscalingTab
  cloudKind?: string | null
  providerID?: number | null
  runtimeSubTab?: RuntimeSubTab
  expandGroupKeys?: readonly string[]
}

export function useAutoscalingUIState(data: AutoscalingData, failed: FailedTarget | null) {
  const [rawState, setRawState] = useState<AutoscalingUIState>(() => reconcileUIState(loadUIState(), data, failed))

  const state = reconcileUIState(rawState, data, null)

  useEffect(() => {
    saveUIState(state)
  }, [state])

  const setTab = useCallback((tab: AutoscalingTab) => {
    setRawState((prev) => ({ ...prev, tab }))
  }, [])

  const setCloudKind = useCallback((cloudKind: string | null) => {
    setRawState((prev) => ({
      ...prev,
      cloudKind,
      providerID: null,
    }))
  }, [])

  const setProviderScope = useCallback((providerID: number | null, providerKind?: string | null) => {
    setRawState((prev) => ({
      ...prev,
      providerID,
      cloudKind: providerID === null ? prev.cloudKind : (providerKind ?? prev.cloudKind),
    }))
  }, [])

  const clearScope = useCallback(() => {
    setRawState((prev) => ({ ...prev, cloudKind: null, providerID: null }))
  }, [])

  const setTemplateGroupBy = useCallback((templateGroupBy: TemplateGroupBy) => {
    setRawState((prev) => ({ ...prev, templateGroupBy }))
  }, [])

  const setGroupExpanded = useCallback((key: string, expanded: boolean) => {
    setRawState((prev) => ({
      ...prev,
      expandedGroups: { ...prev.expandedGroups, [key]: expanded },
    }))
  }, [])

  const setManyGroupsExpanded = useCallback((entries: readonly [string, boolean][]) => {
    setRawState((prev) => {
      const next = { ...prev.expandedGroups }
      for (const [k, v] of entries) next[k] = v
      return { ...prev, expandedGroups: next }
    })
  }, [])

  const setRuntimeSubTab = useCallback((runtimeSubTab: RuntimeSubTab) => {
    setRawState((prev) => ({ ...prev, runtimeSubTab }))
  }, [])

  const setUsageMonth = useCallback((usageMonth: string) => {
    setRawState((prev) => ({ ...prev, usageMonth }))
  }, [])

  const setUsageView = useCallback((usageView: UsageViewMode) => {
    setRawState((prev) => ({ ...prev, usageView }))
  }, [])

  const jumpTo = useCallback((target: JumpTarget) => {
    setRawState((prev) => {
      const expandedGroups = target.expandGroupKeys
        ? Object.assign({ ...prev.expandedGroups }, Object.fromEntries(target.expandGroupKeys.map((k) => [k, true])))
        : prev.expandedGroups
      return {
        ...prev,
        tab: target.tab,
        cloudKind: target.cloudKind !== undefined ? target.cloudKind : prev.cloudKind,
        providerID: target.providerID !== undefined ? target.providerID : prev.providerID,
        runtimeSubTab: target.runtimeSubTab ?? prev.runtimeSubTab,
        expandedGroups,
      }
    })
  }, [])

  return {
    state,
    setTab,
    setCloudKind,
    setProviderScope,
    clearScope,
    setTemplateGroupBy,
    setGroupExpanded,
    setManyGroupsExpanded,
    setRuntimeSubTab,
    setUsageMonth,
    setUsageView,
    jumpTo,
  }
}
