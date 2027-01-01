import { z } from 'zod'
import { fieldError, formStateSchema, list, type FormState } from '../../lib/envelope'

export const providerViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  Kind: z.string(),
  AuthMode: z.string().optional(),
  Enabled: z.boolean(),
  MaxInstances: z.number(),
  MaxIdleCacheDisks: z.number().nullable().optional().default(null),
  IdleCacheDisks: z.number().optional().default(0),
  ProjectID: z.string(),
  Network: z.string(),
  Subnetwork: z.string(),
  ClusterTag: z.string(),
  CredentialsHint: z.string(),
  HasCredentials: z.boolean(),
  LastError: z.string(),
  LastCheckedAt: z.string().nullable().optional(),
})
export type CloudProvider = z.infer<typeof providerViewSchema>

export const templateViewSchema = z.object({
  ID: z.number(),
  ProviderID: z.number(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  Name: z.string(),
  Pool: z.string(),
  ScaleMode: z.string(),
  Platforms: list(z.string()),
  Executors: list(z.string()),
  CPU: z.number(),
  MemoryGiB: z.number(),
  SchedulableMemoryGiB: z.number().optional(),
  Spot: z.boolean(),
  HourlyCostUSD: z.number(),
  OSLicensePerVCPUHourlyUSD: z.number().optional().default(0),
  DiskGBMonthlyUSD: z.number().optional().default(0),
  EphemeralIPHourlyUSD: z.number().optional().default(0),
  MinBillingSeconds: z.number().optional().default(60),
  Priority: z.number(),
  MaxInstances: z.number(),
  QueueGraceSeconds: z.number(),
  IdleTimeoutSeconds: z.number(),
  FirstIdleTimeoutSeconds: z.number(),
  FastIdleTimeoutSeconds: z.number().optional().default(60),
  MaxLifetimeSeconds: z.number(),
  MachineType: z.string(),
  Image: z.string(),
  DiskSizeGB: z.number(),
  DiskType: z.string(),
  CacheDiskEnabled: z.boolean().optional().default(false),
  CacheDiskSizeGB: z.number().optional().default(0),
  CacheDiskType: z.string().optional().default(''),
  Zones: list(z.string()),
  ExternalIP: z.boolean(),
  NetworkTier: z.string().optional().default('STANDARD'),
  RunnerDownloadURL: z.string(),
  CooldownUntil: z.string().nullable().optional(),
  LastError: z.string(),
})
export type CloudTemplate = z.infer<typeof templateViewSchema>

export const instanceViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  TemplateName: z.string(),
  Zone: z.string(),
  CacheDiskName: z.string().optional().default(''),
  State: z.string(),
  Spot: z.boolean(),
  TriggerReason: z.string(),
  TerminationReason: z.string(),
  JobsExecuted: z.number(),
  CreatedAt: z.string(),
  BootedAt: z.string().nullable().optional(),
  ZoneFallbackNote: z.string().optional().default(''),
  LastError: z.string(),
})
export type CloudInstance = z.infer<typeof instanceViewSchema>

export const cacheDiskViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  TemplateName: z.string(),
  Zone: z.string(),
  SizeGB: z.number(),
  DiskType: z.string(),
  ArchKey: z.string().optional().default(''),
  State: z.string(),
  AttachedInstanceName: z.string(),
  BootFailures: z.number(),
  CooldownUntil: z.string().nullable().optional(),
  LastUsedAt: z.string(),
  CreatedAt: z.string(),
  DeletedAt: z.string().nullable().optional(),
  DeletionReason: z.string().optional().default(''),
  ErrorKind: z.string().optional().default(''),
  LastError: z.string(),
})
export type CloudCacheDisk = z.infer<typeof cacheDiskViewSchema>

export const usageViewSchema = z.object({
  Month: z.string(),
  ProviderKind: z.string(),
  ProviderName: z.string(),
  TemplateName: z.string(),
  Spot: z.boolean(),
  Launches: z.number(),
  Failures: z.number(),
  Preemptions: z.number(),
  JobsExecuted: z.number(),
  RuntimeSeconds: z.number(),
  ExecSeconds: z.number().optional().default(0),
  ComputeCostUSD: z.number().optional().default(0),
  LicenseCostUSD: z.number().optional().default(0),
  DiskCostUSD: z.number().optional().default(0),
  IPCostUSD: z.number().optional().default(0),
  EstimatedCostUSD: z.number(),
})
export type CloudUsage = z.infer<typeof usageViewSchema>

export const monthSummarySchema = z.object({
  Month: z.string(),
  ActiveInstances: z.number(),
  BootingInstances: z.number(),
  Launches: z.number(),
  Preemptions: z.number(),
  RuntimeSeconds: z.number(),
  ExecSeconds: z.number().optional().default(0),
  ComputeCostUSD: z.number().optional().default(0),
  LicenseCostUSD: z.number().optional().default(0),
  DiskCostUSD: z.number().optional().default(0),
  IPCostUSD: z.number().optional().default(0),
  EstimatedCostUSD: z.number(),
})
export type CloudMonthSummary = z.infer<typeof monthSummarySchema>

export const autoscalingSchema = z.object({
  Section: z.string().optional().default('autoscaling'),
  Configured: z.boolean(),
  GlobalEnabled: z.boolean(),
  GlobalMaxIdleCacheDisks: z.number().nullable().optional().default(null),
  IdleCacheDisks: z.number().optional().default(0),
  SupportedKinds: list(z.string()),
  Providers: list(providerViewSchema),
  Templates: list(templateViewSchema),
  Instances: list(instanceViewSchema),
  CacheDisks: list(cacheDiskViewSchema).optional().default([]),
  MonthlyUsage: list(usageViewSchema),
  CurrentMonth: monthSummarySchema,
  Form: formStateSchema.optional().default(null),
})
export type AutoscalingData = z.infer<typeof autoscalingSchema>

export const scaleModes = ['off', 'missing_only', 'auto'] as const
export const networkTiers = ['STANDARD', 'PREMIUM'] as const
export const cooldownTickMs = 30_000

export const templateBillingFields = [
  'hourly_cost_usd',
  'os_license_per_vcpu_hourly_usd',
  'disk_gb_monthly_usd',
  'ephemeral_ip_hourly_usd',
  'min_billing_seconds',
  'priority',
] as const

export const templateTimeoutNetworkFields = [
  'queue_grace_seconds',
  'idle_timeout_seconds',
  'first_idle_timeout_seconds',
  'fast_idle_timeout_seconds',
  'max_lifetime_seconds',
  'network_tier',
  'external_ip',
  'runner_download_url',
] as const

export interface FailedTarget {
  kind: 'provider' | 'template'
  editID: number | null
}

const templateHeuristicKeys = [
  'provider_id',
  'machine_type',
  'scale_mode',
  'platforms',
  'executors',
  'cpu',
  'memory_gib',
  'cache_disk_enabled',
  'cache_disk_size_gb',
  'cache_disk_type',
  'fast_idle_timeout_seconds',
  'network_tier',
  'os_license_per_vcpu_hourly_usd',
  'disk_gb_monthly_usd',
  'ephemeral_ip_hourly_usd',
  'min_billing_seconds',
  'zones',
  'image',
] as const

const providerHeuristicKeys = [
  'project_id',
  'kind',
  'cluster_tag',
  'credentials_json',
  'network',
  'subnetwork',
  'max_idle_cache_disks',
] as const

export function detectFailedForm(form: FormState): FailedTarget | null {
  if (!form?.Failed) return null
  const vals = form.Values
  const errs = form.Errors
  const rawID = vals?.id?.trim() ?? ''
  const editID = /^\d+$/.test(rawID) ? Number(rawID) : null
  const explicit = vals?.form_kind
  if (explicit === 'provider') return { kind: 'provider', editID }
  if (explicit === 'template') return { kind: 'template', editID }
  const keys = new Set([...Object.keys(vals ?? {}), ...Object.keys(errs ?? {})])
  if (templateHeuristicKeys.some((k) => keys.has(k))) return { kind: 'template', editID }
  if (providerHeuristicKeys.some((k) => keys.has(k))) return { kind: 'provider', editID }
  return null
}

export function hasAnyFieldError(form: FormState, fields: readonly string[]): boolean {
  if (!form?.Failed) return false
  return fields.some((f) => fieldError(form, f) !== undefined)
}

export function estimatedSchedulableMemoryGiB(memGiB: number): number {
  if (!Number.isFinite(memGiB) || memGiB <= 0) return memGiB
  const bytesPerGiB = 1024 ** 3
  const memBytes = Math.round(memGiB * bytesPerGiB)
  const deduct = Math.min(512 * 1024 ** 2, Math.floor(memBytes / 16))
  return Math.max(memBytes - deduct, 0) / bytesPerGiB
}

export function formatGiB(v: number): string {
  if (!Number.isFinite(v)) return '0'
  return String(Number(v.toFixed(2)))
}

export function formVal(form: FormState, name: string, fallback: string): string {
  if (form?.Values && Object.hasOwn(form.Values, name)) return form.Values[name] ?? ''
  return fallback
}

export function formBool(form: FormState, name: string, fallback: boolean): boolean {
  if (form?.Values && Object.hasOwn(form.Values, name)) return form.Values[name] === 'true'
  return fallback
}

export function fieldErrProps(form: FormState, name: string) {
  const err = fieldError(form, name)
  return {
    err,
    validationStatus: err ? ('error' as const) : undefined,
    'aria-invalid': err ? true : undefined,
  }
}
