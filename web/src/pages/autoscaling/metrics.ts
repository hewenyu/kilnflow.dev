import { isFutureTimestamp, normalizePlatformKey } from './format'
import type {
  AutoscalingData,
  CloudCacheDisk,
  CloudInstance,
  CloudMonthSummary,
  CloudProvider,
  CloudTemplate,
  CloudUsage,
} from './schema'

export interface ScopeFilter {
  cloudKind: string | null
  providerID: number | null
}

export interface ScopedAutoscaling {
  providers: readonly CloudProvider[]
  templates: readonly CloudTemplate[]
  instances: readonly CloudInstance[]
  cacheDisks: readonly CloudCacheDisk[]
  monthlyUsage: readonly CloudUsage[]
  summary: CloudMonthSummary
  selectedProvider: CloudProvider | null
  isScoped: boolean
}

export function extractCloudKinds(data: AutoscalingData): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  const add = (k: string) => {
    if (k && !seen.has(k)) {
      seen.add(k)
      out.push(k)
    }
  }
  for (const p of data.Providers) add(p.Kind)
  for (const t of data.Templates) add(t.ProviderKind)
  for (const i of data.Instances) add(i.ProviderKind)
  for (const d of data.CacheDisks) add(d.ProviderKind)
  for (const u of data.MonthlyUsage) add(u.ProviderKind)
  return out
}

export function isActiveInstanceState(state: string): boolean {
  return state === 'creating' || state === 'booting' || state === 'online' || state === 'draining'
}

export function scopeAutoscalingData(data: AutoscalingData, scope: ScopeFilter): ScopedAutoscaling {
  const selectedProvider = scope.providerID !== null ? (data.Providers.find((p) => p.ID === scope.providerID) ?? null) : null
  const isScoped = scope.cloudKind !== null || selectedProvider !== null

  if (!isScoped) {
    return {
      providers: data.Providers,
      templates: data.Templates,
      instances: data.Instances,
      cacheDisks: data.CacheDisks,
      monthlyUsage: data.MonthlyUsage,
      summary: data.CurrentMonth,
      selectedProvider: null,
      isScoped: false,
    }
  }

  const matchProvRef = (provName: string, provKind: string): boolean => {
    if (selectedProvider) return provName === selectedProvider.Name && provKind === selectedProvider.Kind
    if (scope.cloudKind !== null) return provKind === scope.cloudKind
    return true
  }

  const providers = data.Providers.filter((p) => {
    if (selectedProvider) return p.ID === selectedProvider.ID
    if (scope.cloudKind !== null) return p.Kind === scope.cloudKind
    return true
  })

  const templates = data.Templates.filter((tpl) => {
    if (selectedProvider) return tpl.ProviderID === selectedProvider.ID
    if (scope.cloudKind !== null) return tpl.ProviderKind === scope.cloudKind
    return true
  })

  const instances = data.Instances.filter((i) => matchProvRef(i.ProviderName, i.ProviderKind))
  const cacheDisks = data.CacheDisks.filter((d) => matchProvRef(d.ProviderName, d.ProviderKind))
  const monthlyUsage = data.MonthlyUsage.filter((u) => matchProvRef(u.ProviderName, u.ProviderKind))

  const curMonth = data.CurrentMonth.Month
  const curUsage = monthlyUsage.filter((u) => u.Month === curMonth)
  const summary: CloudMonthSummary = {
    Month: curMonth,
    ActiveInstances: instances.filter((i) => isActiveInstanceState(i.State)).length,
    BootingInstances: instances.filter((i) => i.State === 'creating' || i.State === 'booting').length,
    Launches: curUsage.reduce((acc, u) => acc + u.Launches, 0),
    Preemptions: curUsage.reduce((acc, u) => acc + u.Preemptions, 0),
    RuntimeSeconds: curUsage.reduce((acc, u) => acc + u.RuntimeSeconds, 0),
    ExecSeconds: curUsage.reduce((acc, u) => acc + u.ExecSeconds, 0),
    ComputeCostUSD: curUsage.reduce((acc, u) => acc + u.ComputeCostUSD, 0),
    LicenseCostUSD: curUsage.reduce((acc, u) => acc + u.LicenseCostUSD, 0),
    DiskCostUSD: curUsage.reduce((acc, u) => acc + u.DiskCostUSD, 0),
    IPCostUSD: curUsage.reduce((acc, u) => acc + u.IPCostUSD, 0),
    EstimatedCostUSD: curUsage.reduce((acc, u) => acc + u.EstimatedCostUSD, 0),
  }

  return {
    providers,
    templates,
    instances,
    cacheDisks,
    monthlyUsage,
    summary,
    selectedProvider,
    isScoped: true,
  }
}

export type HealthIssue =
  | {
      id: string
      kind: 'provider_error'
      severity: 'danger'
      providerID: number
      providerKind: string
      providerName: string
      resourceName: string
      detail: string
    }
  | {
      id: string
      kind: 'template_error'
      severity: 'danger'
      providerID: number
      providerKind: string
      providerName: string
      templateID: number
      platformKey: string
      resourceName: string
      detail: string
    }
  | {
      id: string
      kind: 'template_cooldown'
      severity: 'attention'
      providerID: number
      providerKind: string
      providerName: string
      templateID: number
      platformKey: string
      resourceName: string
      until: string
    }
  | {
      id: string
      kind: 'disk_error'
      severity: 'danger'
      providerID: number | null
      providerKind: string
      providerName: string
      resourceName: string
      detail: string
      bootFailures: number
    }
  | {
      id: string
      kind: 'disk_attention'
      severity: 'attention'
      providerID: number | null
      providerKind: string
      providerName: string
      resourceName: string
      bootFailures: number
      until: string | null
    }

export interface HealthSummary {
  items: readonly HealthIssue[]
  total: number
  dangerCount: number
  attentionCount: number
  providerCount: number
  templateCount: number
  runtimeCount: number
}

export function collectHealthIssues(
  scoped: Pick<ScopedAutoscaling, 'providers' | 'templates' | 'cacheDisks'>,
  allProviders: readonly CloudProvider[],
  now: number,
): HealthSummary {
  const providerIDByRef = new Map<string, number>()
  for (const p of allProviders) providerIDByRef.set(`${p.Kind}\0${p.Name}`, p.ID)

  const items: HealthIssue[] = []
  let providerCount = 0
  let templateCount = 0
  let runtimeCount = 0

  for (const p of scoped.providers) {
    if (p.LastError) {
      providerCount++
      items.push({
        id: `prov-${p.ID}`,
        kind: 'provider_error',
        severity: 'danger',
        providerID: p.ID,
        providerKind: p.Kind,
        providerName: p.Name,
        resourceName: p.Name,
        detail: p.LastError,
      })
    }
  }

  for (const tpl of scoped.templates) {
    const platformKey = normalizePlatformKey(tpl.Platforms)
    if (tpl.LastError) {
      templateCount++
      items.push({
        id: `tpl-err-${tpl.ID}`,
        kind: 'template_error',
        severity: 'danger',
        providerID: tpl.ProviderID,
        providerKind: tpl.ProviderKind,
        providerName: tpl.ProviderName,
        templateID: tpl.ID,
        platformKey,
        resourceName: tpl.Name,
        detail: tpl.LastError,
      })
    }
    if (tpl.CooldownUntil && isFutureTimestamp(tpl.CooldownUntil, now)) {
      templateCount++
      items.push({
        id: `tpl-cool-${tpl.ID}`,
        kind: 'template_cooldown',
        severity: 'attention',
        providerID: tpl.ProviderID,
        providerKind: tpl.ProviderKind,
        providerName: tpl.ProviderName,
        templateID: tpl.ID,
        platformKey,
        resourceName: tpl.Name,
        until: tpl.CooldownUntil,
      })
    }
  }

  for (const disk of scoped.cacheDisks) {
    const providerID = providerIDByRef.get(`${disk.ProviderKind}\0${disk.ProviderName}`) ?? null
    const inCooldown = Boolean(disk.CooldownUntil && isFutureTimestamp(disk.CooldownUntil, now))
    const isDiskFault =
      disk.ErrorKind === 'disk_fault' ||
      (disk.ErrorKind === '' && (disk.State === 'failed' || Boolean(disk.LastError)))
    if (isDiskFault) {
      runtimeCount++
      items.push({
        id: `disk-err-${disk.ID}`,
        kind: 'disk_error',
        severity: 'danger',
        providerID,
        providerKind: disk.ProviderKind,
        providerName: disk.ProviderName,
        resourceName: disk.Name,
        detail: disk.LastError,
        bootFailures: disk.BootFailures,
      })
    } else if (disk.BootFailures > 0 || inCooldown) {
      runtimeCount++
      items.push({
        id: `disk-attn-${disk.ID}`,
        kind: 'disk_attention',
        severity: 'attention',
        providerID,
        providerKind: disk.ProviderKind,
        providerName: disk.ProviderName,
        resourceName: disk.Name,
        bootFailures: disk.BootFailures,
        until: inCooldown ? (disk.CooldownUntil ?? null) : null,
      })
    }
  }

  const dangerCount = items.filter((i) => i.severity === 'danger').length
  const attentionCount = items.length - dangerCount
  return {
    items,
    total: items.length,
    dangerCount,
    attentionCount,
    providerCount,
    templateCount,
    runtimeCount,
  }
}

export interface FleetProviderRow {
  provider: CloudProvider
  templateCount: number
  platforms: readonly string[]
  activeInstances: number
  monthCostUSD: number
  issueCount: number
}

export interface FleetKindGroup {
  kind: string
  rows: readonly FleetProviderRow[]
}

export function buildFleetSummary(
  providers: readonly CloudProvider[],
  templates: readonly CloudTemplate[],
  instances: readonly CloudInstance[],
  usage: readonly CloudUsage[],
  currentMonth: string,
  healthItems: readonly HealthIssue[],
): FleetKindGroup[] {
  const byKind = new Map<string, FleetProviderRow[]>()

  for (const provider of providers) {
    const provTemplates = templates.filter((t) => t.ProviderID === provider.ID)
    const platforms = [...new Set(provTemplates.flatMap((t) => t.Platforms.map((p) => p.trim().toLowerCase()).filter(Boolean)))].sort()
    const activeInstances = instances.filter(
      (i) => i.ProviderName === provider.Name && i.ProviderKind === provider.Kind && isActiveInstanceState(i.State),
    ).length
    const monthCostUSD = usage
      .filter((u) => u.Month === currentMonth && u.ProviderName === provider.Name && u.ProviderKind === provider.Kind)
      .reduce((acc, u) => acc + u.EstimatedCostUSD, 0)
    const issueCount = healthItems.filter((item) =>
      item.providerID !== null
        ? item.providerID === provider.ID
        : item.providerName === provider.Name && item.providerKind === provider.Kind,
    ).length
    const list = byKind.get(provider.Kind) ?? []
    list.push({
      provider,
      templateCount: provTemplates.length,
      platforms,
      activeInstances,
      monthCostUSD,
      issueCount,
    })
    byKind.set(provider.Kind, list)
  }

  return [...byKind.entries()].map(([kind, rows]) => ({ kind, rows }))
}
