import { z } from 'zod'
import { defaultLocale, type Locale } from '../i18n/locale-id'
import { msg, translate, type MsgKey, type Params } from '../i18n/messages'
import { list } from './envelope'
import { enumLabel } from './format'
import { lookup } from './lookup'

const aiDevIssueSchema = z.object({
  Number: z.number(),
  Title: z.string(),
  /** full | partial | none；未交付时为空。 */
  Resolution: z.string(),
  Active: z.boolean(),
  Closed: z.boolean(),
})
export type AIDevIssue = z.infer<typeof aiDevIssueSchema>

export const aiDevItemSchema = z.object({
  ID: z.number(),
  Repo: z.string(),
  State: z.string(),
  Active: z.boolean(),
  Retryable: z.boolean(),
  Issues: list(aiDevIssueSchema),
  PR: z.number(),
  Branch: z.string(),
  HeadSHA: z.string(),
  FixRounds: z.number(),
  /** 冲突返修与审计返修分开计数，上限均为 MaxFixRounds。 */
  ConflictRounds: z.number(),
  MaxFixRounds: z.number(),
  Agent: z.string(),
  /** design | implement */
  Phase: z.string(),
  DesignFirst: z.boolean(),
  DesignPR: z.number(),
  ImplRound: z.number(),
  NextRound: z.boolean(),
  Hold: z.boolean(),
  RequirementsChanged: z.boolean(),
  Reason: z.string(),
  Created: z.string(),
  Updated: z.string(),
  Finished: z.string().nullable(),
  URL: z.string(),
})
export type AIDevItem = z.infer<typeof aiDevItemSchema>

const poolIssueSchema = z.object({
  Number: z.number(),
  Title: z.string(),
  URL: z.string(),
  /** candidate | claimed | skip_label | waiting | skipped */
  Status: z.string(),
  WorkItem: z.number().nullable(),
  Reason: z.string(),
  WaitingOn: list(z.number()),
  ReadyAt: z.string(),
})
export type PoolIssue = z.infer<typeof poolIssueSchema>

export const poolSchema = z.object({
  Issues: list(poolIssueSchema),
  SyncedAt: z.string().nullable(),
})

type LabelVariant = 'secondary' | 'accent' | 'success' | 'attention' | 'danger' | 'done'

const stateVariants: Record<string, LabelVariant> = {
  developing: 'attention',
  delivering: 'attention',
  pr_open: 'accent',
  fixing: 'attention',
  blocked: 'danger',
  merged: 'done',
  stopped: 'secondary',
  no_change: 'secondary',
}

export function workItemState(state: string, locale: Locale = defaultLocale): { text: string; variant: LabelVariant } {
  return { text: enumLabel(locale, 'workItemState', state), variant: lookup(stateVariants, state) ?? 'secondary' }
}

const poolVariants: Record<string, LabelVariant> = {
  candidate: 'accent',
  claimed: 'attention',
  skip_label: 'secondary',
  waiting: 'secondary',
  skipped: 'secondary',
}

export function poolStatus(status: string, locale: Locale = defaultLocale): { text: string; variant: LabelVariant } {
  return { text: enumLabel(locale, 'poolStatus', status), variant: lookup(poolVariants, status) ?? 'secondary' }
}

export function resolution(r: string, locale: Locale = defaultLocale): string {
  return r === '' ? '' : enumLabel(locale, 'resolution', r)
}

const tr = (locale: Locale, id: MsgKey, params?: Params) => translate(locale, msg(id, params))

export function phaseText(phase: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'workItemPhase', phase)
}

export function workItemPhase(it: Pick<AIDevItem, 'Phase' | 'DesignFirst' | 'ImplRound'>, locale: Locale = defaultLocale): string {
  let p = ''
  if (it.Phase === 'design') p = tr(locale, 'workItemPhase.design')
  else if (it.DesignFirst) p = tr(locale, 'workItemPhase.implement')
  if (it.ImplRound > 1) p = tr(locale, 'workItemPhase.round', { phase: p || tr(locale, 'workItemPhase.implement'), round: it.ImplRound })
  return p
}

export function workItemMode(it: Pick<AIDevItem, 'DesignFirst'>, locale: Locale = defaultLocale): string {
  return tr(locale, it.DesignFirst ? 'workItemMode.designFirst' : 'workItemMode.onePR')
}

export function retryText(it: Pick<AIDevItem, 'NextRound'>, locale: Locale = defaultLocale): string {
  return tr(locale, it.NextRound ? 'workItem.retryNextRound' : 'workItem.retryFix')
}

export function fixRounds(it: Pick<AIDevItem, 'FixRounds' | 'ConflictRounds' | 'MaxFixRounds'>, locale: Locale = defaultLocale): string {
  const parts: string[] = []
  if (it.FixRounds > 0) parts.push(tr(locale, 'workItem.fixRounds', { n: it.FixRounds, max: it.MaxFixRounds }))
  if (it.ConflictRounds > 0) parts.push(tr(locale, 'workItem.conflictRounds', { n: it.ConflictRounds, max: it.MaxFixRounds }))
  return parts.join(' · ')
}

export const occupancySchema = z.object({
  Occupant: z.number(),
  Phase: z.string(),
  State: z.string(),
  Reason: z.string(),
  /** 排在占用者之后的未结束工作项（历史并发数据兼容）。 */
  Waiting: list(z.number()),
})
export type Occupancy = z.infer<typeof occupancySchema>
