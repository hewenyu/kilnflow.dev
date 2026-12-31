import { z } from 'zod'
import { runnerViewSchema, type TFn } from '../../components/RunnerSchema'
import { isMsgKey } from '../../i18n/messages'
import { list, textSchema } from '../../lib/envelope'

export const entrySchema = z.object({
  Kind: z.string(),
  Repo: z.string(),
  Platform: z.string(),
  Domain: z.string(),
  Name: z.string(),
  Path: z.string(),
  Size: z.number(),
  LastUsed: z.string().nullable(),
  Expires: z.string().nullable(),
})
export type Entry = z.infer<typeof entrySchema>

export const failureSchema = z.object({
  Kind: z.string(),
  Path: z.string(),
  Error: z.string(),
})
export type Failure = z.infer<typeof failureSchema>

export const purgeSchema = z.object({
  ID: z.number(),
  Repo: z.string(),
  Kinds: list(z.string()),
  Domain: z.string(),
  State: z.string(),
  Actor: z.string(),
  Created: z.string(),
  Done: z.string().nullable(),
  Removed: z.number(),
  RemovedBytes: z.number(),
  Failures: list(failureSchema),
})
export type Purge = z.infer<typeof purgeSchema>

export const runnerCacheSchema = z.object({
  Runner: runnerViewSchema,
  Generated: z.string().nullable(),
  Entries: list(entrySchema),
  TotalBytes: z.number(),
  DiskTotal: z.number(),
  DiskFree: z.number(),
  GC: z
    .object({
      At: z.string(),
      Removed: z.number(),
      RemovedBytes: z.number(),
      Failures: list(failureSchema),
    })
    .nullable(),
  Purges: list(purgeSchema),
  Kinds: list(z.string()),
  Repos: list(z.string()),
  Domains: list(z.string()),
  Repo: z.string(),
  KindsPicked: list(z.string()),
  Domain: z.string(),
  Preview: z
    .object({
      Matched: list(entrySchema),
      MatchedBytes: z.number(),
      Shared: list(entrySchema),
      Notes: list(textSchema),
      Error: textSchema,
    })
    .nullable(),
  Self: z.string(),
})
export type RunnerCacheData = z.infer<typeof runnerCacheSchema>

/** cacheKindText 返回缓存类别的名称（不认识的类别原样显示）。 */
export function cacheKindText(kind: string, t: TFn): string {
  const key = `cacheKind.${kind}`
  return isMsgKey(key) ? t(key) : kind
}

/** scopeText 返回清理范围的一句话说明，例如"仓库 a/b，类别 toolcache、git 镜像，执行身份 host"。 */
export function scopeText(repo: string, kinds: readonly string[], domain: string, t: TFn): string {
  const sep = t('list.separator')
  return [
    repo ? t('runnerCache.scopeRepo', { repo }) : t('runnerCache.scopeAllRepos'),
    kinds.length > 0
      ? t('runnerCache.scopeKinds', { kinds: kinds.map((k) => cacheKindText(k, t)).join(t('runner.enumSeparator')) })
      : t('runnerCache.scopeAllKinds'),
    domain ? t('runnerCache.scopeDomain', { domain }) : t('runnerCache.scopeAllDomains'),
  ].join(sep)
}
