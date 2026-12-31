import { z } from 'zod'
import { defaultLocale, msg, translate, type Locale } from '../../i18n/messages'
import { formStateSchema, list, textSchema } from '../../lib/envelope'
import { mergeQueueEntrySchema } from '../../lib/schemas'

export const mergeConfigPath = '.kiln/merge.yml'

export const autoTagSchema = z.object({
  SHA: z.string(),
  PR: z.number(),
  BaseRef: z.string(),
  Labels: list(z.string()),
  MergedBy: z.string(),
  SenderIsBot: z
    .boolean()
    .optional()
    .transform((v) => v ?? false),
  Source: z.string(),
  State: z.string(),
  Tag: z.string(),
  Reason: textSchema,
  Tries: z.number(),
  Created: z.string(),
  Updated: z.string(),
  Retryable: z.boolean(),
})
export type AutoTag = z.infer<typeof autoTagSchema>

export const queueSchema = z.object({
  Repo: z.string(),
  URL: z.string(),
  Queued: list(mergeQueueEntrySchema),
  Recent: list(mergeQueueEntrySchema),
  AutoTags: list(autoTagSchema)
    .optional()
    .transform((v) => v ?? []),
})
export type Queue = z.infer<typeof queueSchema>

export const mergeQueueDataSchema = z.object({
  Repo: z.string(),
  Queues: list(queueSchema),
  Repos: list(z.string()),
  Label: z.string(),
  GitHub: z.string(),
  Form: formStateSchema.optional().transform((v) => v ?? null),
})
export type MergeQueueData = z.infer<typeof mergeQueueDataSchema>

export function enqueuedBy(by: string, locale: Locale = defaultLocale): string {
  if (by.startsWith('github:')) return translate(locale, msg('mergeQueue.byLabel', { login: by.slice('github:'.length) }))
  if (by === 'auto') return translate(locale, msg('mergeQueue.byAuto'))
  return by || translate(locale, msg('mergeQueue.byUnknown'))
}
