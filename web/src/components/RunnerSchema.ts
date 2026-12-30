import { z } from 'zod'
import { isMsgKey, type MsgKey, type Params } from '../i18n/messages'
import { list, textSchema } from '../lib/envelope'

export const runningJobSchema = z.object({
  RunnerID: z.number(),
  JobID: z.number(),
  Name: z.string(),
  RunID: z.number(),
  Workflow: z.string(),
  Repo: z.string(),
  Started: z.string(),
})
export type RunningJob = z.infer<typeof runningJobSchema>

export type TFn = (id: MsgKey, params?: Params) => string

export const resourcesSchema = z.object({ CPU: z.string(), Memory: z.string() })
export type Resources = z.infer<typeof resourcesSchema>

export const capacityViewSchema = z.object({
  Machine: resourcesSchema,
  Reserved: resourcesSchema,
  Allocatable: resourcesSchema,
  Allocated: resourcesSchema,
  Nominal: resourcesSchema.nullish(),
  Limits: list(resourcesSchema.extend({ Executor: z.string() })),
  MaxJobs: z.number(),
})
export type CapacityView = z.infer<typeof capacityViewSchema>

export function resourcesText(r: Resources, t: TFn): string {
  const parts = [r.CPU && t('runner.cpu', { cpu: r.CPU }), r.Memory].filter(Boolean)
  return parts.join(' / ')
}

export function limitsText(c: CapacityView, t: TFn): string[] {
  return c.Limits.map((l) => t('runner.limit', { executor: l.Executor, resources: resourcesText(l, t) }))
}

export const upgradeRequestSchema = z.object({
  ID: z.number(),
  /** 版本号不含 v 前缀。 */
  Version: z.string(),
  From: z.string(),
  /** pending | succeeded | failed | cancelled */
  State: z.string(),
  Error: z.string(),
  Actor: z.string(),
  Created: z.string(),
  Finished: z.string().nullable(),
})
export type UpgradeRequest = z.infer<typeof upgradeRequestSchema>

export const runnerUpgradeSchema = z.object({
  /** idle | downloading | ready | draining | switching | confirmed | failed | rolled_back | manual；空串表示未上报。 */
  State: z.string(),
  Target: z.string(),
  Error: z.string(),
  Launcher: z.boolean(),
  Disabled: z.boolean(),
  Current: z.string(),
  Previous: z.string(),
  Package: z.string(),
  Latest: z.string(),
  CheckedAt: z.string().nullable(),
  CheckError: z.string(),
  CheckPending: z.boolean(),
  CanUpgrade: z.boolean(),
  Reason: textSchema,
  Request: upgradeRequestSchema.nullable(),
})
export type RunnerUpgrade = z.infer<typeof runnerUpgradeSchema>

function upgradeStepKey(state: string): MsgKey | undefined {
  const key = `upgradeStep.${state}`
  return isMsgKey(key) ? key : undefined
}

export function upgrading(u: RunnerUpgrade): UpgradeRequest | null {
  return u.Request?.State === 'pending' ? u.Request : null
}

function upToDate(version: string, u: RunnerUpgrade): boolean {
  return u.Latest !== '' && version.replace(/^v/, '') === u.Latest
}

export function upgradeStateText(r: Pick<RunnerView, 'Version' | 'Online'>, u: RunnerUpgrade, t: TFn): string {
  const req = upgrading(u)
  if (req) {
    const step = u.Target === req.Version ? upgradeStepKey(u.State) : undefined
    if (step) return t('upgradeState.step', { step: t(step), version: req.Version })
    return t(r.Online ? 'upgradeState.waiting' : 'upgradeState.waitingOffline', { version: req.Version })
  }
  if (u.Request?.State === 'failed' && !upToDate(r.Version, u)) return t('upgradeState.failed', { version: u.Request.Version })
  if (u.CanUpgrade) return t('upgradeState.available', { version: u.Latest })
  if (upToDate(r.Version, u)) return t('upgradeState.upToDate')
  return t('upgradeState.unavailable')
}

export function upgradeTone(r: Pick<RunnerView, 'Version'>, u: RunnerUpgrade): 'ok' | 'bad' | 'warn' | 'run' | 'muted' {
  if (upgrading(u)) return 'run'
  if (u.Request?.State === 'failed' && !upToDate(r.Version, u)) return 'bad'
  if (u.CanUpgrade) return 'warn'
  if (upToDate(r.Version, u)) return 'ok'
  return 'muted'
}

export function requestStateText(state: string, t: TFn): string {
  const key = `upgradeRequest.${state}`
  return isMsgKey(key) ? t(key) : state
}

export const runnerViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  Pool: z.string(),
  /** ci。 */
  Kind: z.string().default('ci'),
  URL: z.string(),
  Platforms: list(z.string()),
  Executors: list(z.string()),
  Version: z.string(),
  Revoked: z.boolean(),
  Drain: z.boolean(),
  Online: z.boolean(),
  LastSeen: z.string().nullable(),
  Jobs: list(runningJobSchema),
  /** 旧版 kiln-runner 未上报时为 null。 */
  Capacity: capacityViewSchema.nullish(),
  CacheBytes: z.number().default(0),
  CacheReportedAt: z.string().nullish(),
  Upgrade: runnerUpgradeSchema.nullish(),
  Accepting: z.boolean(),
  ConnClass: z.string(),
  Ephemeral: z.boolean().optional().default(false),
  Spot: z.boolean().optional().default(false),
})
export type RunnerView = z.infer<typeof runnerViewSchema>

export const bootingElasticSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  TemplateName: z.string(),
  ProviderKind: z.string(),
  Zone: z.string(),
  State: z.string(),
  Spot: z.boolean(),
  CreatedAt: z.string(),
})
export type BootingElastic = z.infer<typeof bootingElasticSchema>

export function elasticStateText(state: string, t: TFn): string {
  const key = `elasticState.${state}`
  return isMsgKey(key) ? t(key) : state
}

export const runnerCountsSchema = z.object({
  Total: z.number(),
  Online: z.number(),
  Accepting: z.number(),
  Paused: z.number(),
  Offline: z.number(),
  Revoked: z.number(),
  Jobs: z.number(),
})
export type RunnerCounts = z.infer<typeof runnerCountsSchema>

export type RunnerConn = Pick<RunnerView, 'Revoked' | 'Online' | 'Drain'> & Partial<Pick<RunnerView, 'Ephemeral' | 'Spot'>>

export function connLabel(r: Pick<RunnerConn, 'Revoked' | 'Online'>, t: TFn): string {
  if (r.Revoked) return t('runnerConn.revoked')
  return t(r.Online ? 'runnerConn.online' : 'runnerConn.offline')
}

export function runnerIdle(r: RunnerConn, t: TFn): string {
  if (r.Revoked) return t('runnerIdle.revoked')
  if (!r.Online) return t(r.Drain ? 'runnerIdle.offlinePaused' : 'runnerIdle.offline')
  return t(r.Drain ? 'runnerIdle.paused' : 'runnerIdle.waiting')
}
