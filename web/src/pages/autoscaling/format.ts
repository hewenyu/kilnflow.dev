import type { TFn } from '../../components/RunnerSchema'
import { isMsgKey } from '../../i18n/messages'
import { toDate } from '../../lib/format'
import { formatGiB, type CloudProvider, type CloudTemplate } from './schema'

export function providerKindLabel(kind: string, t: TFn): string {
  const key = `cloudKind.${kind}`
  return isMsgKey(key) ? t(key) : kind.toUpperCase()
}

export function scaleModeLabel(mode: string, t: TFn): string {
  const key = `scaleMode.${mode}`
  return isMsgKey(key) ? t(key) : mode
}

export function networkTierOptionLabel(tier: string, t: TFn): string {
  return tier === 'PREMIUM' ? t('autoscaling.networkTierPremium') : t('autoscaling.networkTierStandard')
}

export function terminationReasonText(reason: string, t: TFn): string {
  const key = `terminationReason.${reason}`
  return isMsgKey(key) ? t(key) : reason
}

export function elasticStateVariant(state: string): 'success' | 'attention' | 'danger' | 'secondary' {
  switch (state) {
    case 'online':
      return 'success'
    case 'creating':
    case 'booting':
    case 'draining':
      return 'attention'
    case 'failed':
      return 'danger'
    default:
      return 'secondary'
  }
}

export function cacheDiskStateText(state: string, t: TFn): string {
  const key = `cacheDiskState.${state}`
  return isMsgKey(key) ? t(key) : state
}

export function cacheDiskStateVariant(state: string): 'success' | 'attention' | 'danger' | 'secondary' {
  switch (state) {
    case 'attached':
      return 'success'
    case 'creating':
    case 'deleting':
      return 'attention'
    case 'failed':
      return 'danger'
    default:
      return 'secondary'
  }
}

export function diskDeletionReasonText(reason: string, t: TFn): string {
  if (!reason) return '—'
  const key = `diskDeletionReason.${reason}`
  return isMsgKey(key) ? t(key) : reason
}

export function formatProviderDiskBudget(provider: CloudProvider, t: TFn): string {
  if (provider.MaxIdleCacheDisks === null) {
    return t('autoscaling.diskBudgetFollowMax', { max: provider.MaxInstances })
  }
  return String(provider.MaxIdleCacheDisks)
}

export function formatGlobalDiskBudget(limit: number | null | undefined, t: TFn): string {
  if (limit === null || limit === undefined) return t('autoscaling.globalDiskBudgetUnset')
  if (limit === 0) return t('autoscaling.globalDiskBudgetZero')
  return String(limit)
}

export function formatRuntime(seconds: number, t: TFn): string {
  const s = Math.max(0, Math.round(seconds))
  if (s < 60) return t('duration.seconds', { s })
  if (s < 3600) return t('duration.minutes', { m: Math.floor(s / 60), s: s % 60 })
  return t('duration.hours', { h: Math.floor(s / 3600), m: Math.floor((s % 3600) / 60) })
}

export function formatUSD(amount: number): string {
  return `$${amount.toFixed(2)}`
}

export function formatEfficiency(execSeconds: number, runtimeSeconds: number): string {
  if (runtimeSeconds <= 0) return '—'
  return `${((Math.max(0, execSeconds) / runtimeSeconds) * 100).toFixed(1)}%`
}

export function isFutureTimestamp(iso: string | null | undefined, now: number): boolean {
  const d = toDate(iso)
  return d !== null && d.getTime() > now
}

export function normalizePlatformKey(platforms: readonly string[]): string {
  const cleaned = [...new Set(platforms.map((p) => p.trim().toLowerCase()).filter(Boolean))].sort()
  return cleaned.length > 0 ? cleaned.join(', ') : '—'
}

export function formatTierCode(cpu: number, memGiB: number): string {
  return `${cpu}C${formatGiB(memGiB)}G`
}

export function formatSpecRange(templates: readonly CloudTemplate[]): string {
  if (templates.length === 0) return '—'
  const sorted = [...templates].sort((a, b) => a.CPU - b.CPU || a.MemoryGiB - b.MemoryGiB)
  const first = sorted[0]
  const last = sorted[sorted.length - 1]
  if (!first || !last) return '—'
  const lo = formatTierCode(first.CPU, first.MemoryGiB)
  const hi = formatTierCode(last.CPU, last.MemoryGiB)
  return lo === hi ? lo : `${lo}–${hi}`
}

export function formatCacheDiskSpec(sizeGB: number, diskType: string, t: TFn): string {
  return diskType ? t('autoscaling.cacheDiskValue', { size: sizeGB, type: diskType }) : t('autoscaling.cacheDiskSizeOnly', { size: sizeGB })
}

export function formatTemplateCacheDisk(tpl: CloudTemplate, t: TFn): string {
  if (!tpl.CacheDiskEnabled) return t('autoscaling.cacheDiskDisabled')
  if (tpl.CacheDiskType) return t('autoscaling.cacheDiskValue', { size: tpl.CacheDiskSizeGB, type: tpl.CacheDiskType })
  return t('autoscaling.cacheDiskValueInherit', { size: tpl.CacheDiskSizeGB, type: tpl.DiskType })
}
