import type { TFn } from '../../components/RunnerSchema'
import { isFutureTimestamp, normalizePlatformKey, scaleModeLabel } from './format'
import { isActiveInstanceState } from './metrics'
import { scaleModes, type CloudInstance, type CloudProvider, type CloudTemplate } from './schema'

export interface PlatformCluster {
  key: string
  platformKey: string
  templates: CloudTemplate[]
  activeInstances: number
  alertCount: number
  kinds: string[]
}

export interface AccountBucket {
  provider: CloudProvider | null
  providerID: number
  providerName: string
  providerKind: string
  accountKey: string
  clusters: PlatformCluster[]
  templateCount: number
  activeInstances: number
  alertCount: number
}

export interface TemplateFilterInput {
  query: string
  platform: string
  mode: string
  spot: 'all' | 'spot' | 'ondemand'
  onlyAlerts: boolean
}

export const AUTO_COLLAPSE_ACCOUNT_THRESHOLD = 3

export function templateHasAlert(tpl: CloudTemplate, now: number): boolean {
  return tpl.LastError !== '' || isFutureTimestamp(tpl.CooldownUntil, now)
}

export function filterTemplates(
  templates: readonly CloudTemplate[],
  filter: TemplateFilterInput,
  now: number,
): CloudTemplate[] {
  const q = filter.query.trim().toLowerCase()
  return templates.filter((tpl) => {
    if (filter.platform && normalizePlatformKey(tpl.Platforms) !== filter.platform) return false
    if (filter.mode && tpl.ScaleMode !== filter.mode) return false
    if (filter.spot === 'spot' && !tpl.Spot) return false
    if (filter.spot === 'ondemand' && tpl.Spot) return false
    if (filter.onlyAlerts && !templateHasAlert(tpl, now)) return false
    if (q) {
      const hay = [tpl.Name, tpl.MachineType, tpl.Pool, tpl.ProviderName, ...tpl.Zones, ...tpl.Platforms].join(' ').toLowerCase()
      if (!hay.includes(q)) return false
    }
    return true
  })
}

export function buildActiveByTemplate(instances: readonly CloudInstance[]): Map<string, number> {
  const map = new Map<string, number>()
  for (const inst of instances) {
    if (!isActiveInstanceState(inst.State)) continue
    const k = `${inst.ProviderKind}\0${inst.ProviderName}\0${inst.TemplateName}`
    map.set(k, (map.get(k) ?? 0) + 1)
  }
  return map
}

export function activeTemplateCount(map: ReadonlyMap<string, number>, tpl: CloudTemplate): number {
  return map.get(`${tpl.ProviderKind}\0${tpl.ProviderName}\0${tpl.Name}`) ?? 0
}

export function buildAccountBuckets(
  templates: readonly CloudTemplate[],
  providers: readonly CloudProvider[],
  activeMap: ReadonlyMap<string, number>,
  now: number,
): AccountBucket[] {
  const providerByID = new Map<number, CloudProvider>()
  for (const p of providers) providerByID.set(p.ID, p)

  const byProv = new Map<number, CloudTemplate[]>()
  for (const tpl of templates) {
    const arr = byProv.get(tpl.ProviderID) ?? []
    arr.push(tpl)
    byProv.set(tpl.ProviderID, arr)
  }

  const buckets: AccountBucket[] = []
  for (const [providerID, list] of byProv.entries()) {
    const first = list[0]
    if (!first) continue
    const byPlat = new Map<string, CloudTemplate[]>()
    for (const tpl of list) {
      const pk = normalizePlatformKey(tpl.Platforms)
      const arr = byPlat.get(pk) ?? []
      arr.push(tpl)
      byPlat.set(pk, arr)
    }
    const clusters: PlatformCluster[] = [...byPlat.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([platformKey, items]) => ({
        key: `plat:${providerID}:${platformKey}`,
        platformKey,
        templates: items,
        activeInstances: items.reduce((acc, item) => acc + activeTemplateCount(activeMap, item), 0),
        alertCount: items.filter((item) => templateHasAlert(item, now)).length,
        kinds: [first.ProviderKind],
      }))
    const prov = providerByID.get(providerID) ?? null
    buckets.push({
      provider: prov,
      providerID,
      providerName: prov?.Name ?? first.ProviderName,
      providerKind: prov?.Kind ?? first.ProviderKind,
      accountKey: `acct:${providerID}`,
      clusters,
      templateCount: list.length,
      activeInstances: clusters.reduce((acc, c) => acc + c.activeInstances, 0),
      alertCount: clusters.reduce((acc, c) => acc + c.alertCount, 0) + (prov?.LastError ? 1 : 0),
    })
  }
  return buckets
}

export function buildCrossPlatformClusters(
  templates: readonly CloudTemplate[],
  activeMap: ReadonlyMap<string, number>,
  now: number,
): PlatformCluster[] {
  const byPlat = new Map<string, CloudTemplate[]>()
  for (const tpl of templates) {
    const pk = normalizePlatformKey(tpl.Platforms)
    const arr = byPlat.get(pk) ?? []
    arr.push(tpl)
    byPlat.set(pk, arr)
  }
  return [...byPlat.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([platformKey, items]) => ({
      key: `xplat:${platformKey}`,
      platformKey,
      templates: items,
      activeInstances: items.reduce((acc, item) => acc + activeTemplateCount(activeMap, item), 0),
      alertCount: items.filter((item) => templateHasAlert(item, now)).length,
      kinds: [...new Set(items.map((item) => item.ProviderKind))],
    }))
}

export function buildModeSummary(templates: readonly CloudTemplate[], t: TFn): string {
  const counts: Record<string, number> = { auto: 0, missing_only: 0, off: 0 }
  for (const tpl of templates) counts[tpl.ScaleMode] = (counts[tpl.ScaleMode] ?? 0) + 1
  const parts: string[] = []
  for (const mode of scaleModes) {
    const n = counts[mode] ?? 0
    if (n > 0) parts.push(`${scaleModeLabel(mode, t)} ${n}`)
  }
  return parts.join(' / ')
}

export function buildSpotSummary(templates: readonly CloudTemplate[], t: TFn): string {
  const spotCount = templates.filter((tpl) => tpl.Spot).length
  const onDemandCount = templates.length - spotCount
  if (spotCount > 0 && onDemandCount > 0) {
    return t('autoscaling.clusterSpotMixed', { spot: spotCount, onDemand: onDemandCount })
  }
  return spotCount > 0 ? t('runnerType.spot') : t('autoscaling.onDemand')
}
