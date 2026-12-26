import { z } from 'zod'
import { list, textSchema } from './envelope'

// Go nil 指针解码为 null，零值时间为 0001-01-01T00:00:00Z。

export const githubCtxSchema = z.object({
  event_name: z.string(),
  sha: z.string(),
  ref: z.string(),
  ref_name: z.string(),
  ref_type: z.string(),
  repository: z.string(),
  repository_owner: z.string(),
  head_ref: z.string(),
  base_ref: z.string(),
  actor: z.string(),
})

export const runSchema = z.object({
  ID: z.number(),
  RepoID: z.number(),
  Workflow: z.string(),
  WorkflowName: z.string(),
  Event: z.string(),
  Ref: z.string(),
  SHA: z.string(),
  Source: z.string(),
  PRNumber: z.number().nullable(),
  SenderLogin: z.string(),
  SenderIsBot: z.boolean(),
  CurrentRerun: z.number(),
  ConcurrencyKey: z.string().nullable(),
  CancelInProgress: z.boolean(),
  /** queued | active | succeeded | failed | cancelled | skipped */
  State: z.string(),
  ConfigError: z.string().nullable(),
  Warnings: z.string().nullable(),
  GitHubCtx: githubCtxSchema,
  Inputs: z.record(z.string(), z.string()).nullable(),
  CommitTime: z.number(),
  Priority: z.number(),
  CreatedAt: z.string(),
  FinishedAt: z.string().nullable(),
  PurgedAt: z.string().nullable(),
})
export type Run = z.infer<typeof runSchema>

export const runViewSchema = runSchema.extend({
  Repo: z.string(),
  States: list(z.string()),
  URL: z.string(),
  GitHub: z.string(),
  /** Unix 秒，End 为 0 表示未结束。 */
  Start: z.number(),
  End: z.number(),
})
export type RunView = z.infer<typeof runViewSchema>

export const progressSchema = z.object({
  /** prepare | step | upload | cleanup | complete；未知阶段为空串。 */
  Phase: z.string(),
  Detail: z.string(),
  /** 从 0 起的 step 序号，-1 表示未开始执行 step。 */
  Step: z.number(),
  PhaseStartedAt: z.number(),
  MovedAt: z.number(),
  ReportedAt: z.number(),
  /** FilesTotal/BytesTotal 不含服务端已有的 FilesSkipped。 */
  FilesTotal: z.number(),
  FilesDone: z.number(),
  FilesSkipped: z.number(),
  BytesTotal: z.number(),
  BytesDone: z.number(),
  BytesSent: z.number(),
  Retries: z.number(),
  LastError: z.string(),
})
export type Progress = z.infer<typeof progressSchema>

export const jobViewSchema = z.object({
  ID: z.number(),
  /** build | publish（workflow.JobKind） */
  Kind: z.string(),
  RunID: z.number(),
  Rerun: z.number(),
  JobKey: z.string(),
  JobName: z.string(),
  DisplayName: z.string(),
  Matrix: z.record(z.string(), z.unknown()).nullable(),
  Platform: z.string(),
  Executor: z.string(),
  ActionKey: z.string().nullable(),
  InputDigest: z.string().nullable(),
  Environment: z.string().nullable(),
  /** waiting | pending | running | succeeded | failed | timed_out | cancelled | skipped */
  State: z.string(),
  Reason: z.string().nullable(),
  WaitReason: z.string().nullish(),
  Epoch: z.number(),
  AttemptCount: z.number(),
  Priority: z.number(),
  CurrentAttemptID: z.number().nullable(),
  CancelRequested: z.boolean(),
  CancelReason: z.string().nullable(),
  ResultManifest: z.string().nullable(),
  CachedFrom: z.number().nullable(),
  ReusedFrom: z.number().nullable(),
  Follows: z.number().nullable(),
  Effects: z.boolean(),
  ForceExecute: z.boolean(),
  KeepOnFailure: z.boolean(),
  CheckRunID: z.number().nullable(),
  StartedStep: z.boolean(),
  LeaseExpiresAt: z.string().nullable(),
  QueuedAt: z.string().nullable(),
  StartedAt: z.string().nullable(),
  FinishedAt: z.string().nullable(),
  CreatedAt: z.string(),
  Runner: z.string(),
  Needs: list(z.string()),
  Started: z.number(),
  Finished: z.number(),
  /** 未执行或旧版 Runner 未上报时为 null。 */
  Progress: progressSchema.nullish(),
  WaitingOn: z.array(z.string()).nullish().transform((v) => v ?? []),
})
export type JobView = z.infer<typeof jobViewSchema>

export const mergeQueueEntrySchema = z.object({
  PR: z.number(),
  /** queued | merged | removed */
  State: z.string(),
  HeadSHA: z.string(),
  BaseRef: z.string(),
  EnqueuedBy: z.string(),
  Status: textSchema,
  Reason: textSchema,
  /** bad | warn | "" */
  StatusTone: z
    .string()
    .optional()
    .transform((v) => v ?? ''),
  /** conflict_dev | conflict_author | "" */
  Removal: z.string(),
  MergeSHA: z.string(),
  IssuesFailed: z
    .boolean()
    .optional()
    .transform((v) => v ?? false),
  EnqueuedAt: z.string(),
  FinishedAt: z.string().nullable(),
})
export type MergeQueueEntry = z.infer<typeof mergeQueueEntrySchema>

export function runTitle(r: Pick<Run, 'WorkflowName' | 'Workflow'>): string {
  return r.WorkflowName || r.Workflow
}

export function runURL(r: Pick<RunView, 'URL' | 'ID'>): string {
  return r.URL || `/runs/${r.ID}`
}
