import { z } from 'zod'
import { defaultLocale, msg, translate, type Locale } from '../../i18n/messages'
import { list } from '../../lib/envelope'
import { reportSchema } from './report'

export const aiRequestSchema = z.object({
  ID: z.number(),
  Type: z.string(),
  Repo: z.string(),
  Event: z.string(),
  Ref: z.string(),
  SHA: z.string(),
  Trigger: z.string(),
  Sender: z.string(),
  /** queued | active | succeeded | failed | cancelled | skipped */
  State: z.string(),
  PRNumber: z.number(),
  WorkItemID: z.number(),
  WorkItemURL: z.string(),
  /** select | fix */
  DevMode: z.string(),
  DevRound: z.number(),
  RerunOf: z.number(),
  ConfigError: z.string(),
  Warnings: z.string(),
  Created: z.string(),
  Finished: z.string().nullable(),
  Purged: z.string().nullable(),
})
export type AIRequest = z.infer<typeof aiRequestSchema>

export const aiTaskSchema = z.object({
  ID: z.number(),
  RequestID: z.number(),
  Key: z.string(),
  DisplayName: z.string(),
  Platforms: list(z.string()),
  Platform: z.string(),
  Agent: z.string(),
  /** waiting | pending | running | succeeded | failed | timed_out | cancelled | skipped */
  State: z.string(),
  Reason: z.string(),
  ReusedFrom: z.number(),
  AttemptCount: z.number(),
  Runner: z.string(),
  CancelRequested: z.boolean(),
  Created: z.string(),
  Started: z.string().nullable(),
  Finished: z.string().nullable(),
})
export type AITask = z.infer<typeof aiTaskSchema>

export function taskPlatform(t: Pick<AITask, 'Platform' | 'Platforms'>, locale: Locale = defaultLocale): string {
  return t.Platform || t.Platforms.join(translate(locale, msg('aiTask.platformOr')))
}

export const orcaBindingSchema = z.object({
  runtime_id: z.string().optional(),
  start_request_id: z.string().optional(),
  run_id: z.string().optional(),
  task_id: z.string().optional(),
  dispatch_id: z.string().optional(),
  worktree_path: z.string().optional(),
  worktree_name: z.string().optional(),
})
export type OrcaBinding = z.infer<typeof orcaBindingSchema>

/** Started、Finished 为 Unix 秒（0 表示未结束）。 */
export const aiAttemptSchema = z.object({
  ID: z.number(),
  Epoch: z.number(),
  N: z.number(),
  Runner: z.string(),
  Platform: z.string(),
  /** 空串表示仍在执行。 */
  Outcome: z.string(),
  ErrorClass: z.string(),
  Message: z.string(),
  RunnerVersion: z.string(),
  AgentVersion: z.string(),
  AgentModel: z.string(),
  Orca: orcaBindingSchema,
  Stage: z.string(),
  Text: z.string(),
  Started: z.number(),
  Finished: z.number(),
  Current: z.boolean(),
})
export type AIAttempt = z.infer<typeof aiAttemptSchema>

export const aiReportSchema = z.object({
  /** 0 表示 v1 报告格式。 */
  version: z.number(),
  /** no_issues | issues_found | incomplete */
  verdict: z.string(),
  summary: z.string(),
  scope: z.string(),
  findings: list(
    z.object({
      title: z.string(),
      /** high | medium | low */
      severity: z.string(),
      /** reproduced | code_evidence | suspicion */
      evidence: z.string(),
      /** line 为 0 表示文件级问题。 */
      path: z.string(),
      line: z.number(),
      scenario: z.string(),
      actual: z.string(),
      expected: z.string(),
      impact: z.string(),
      proof: z.string(),
      fix: z.string(),
      /** v1 为完整说明，v2 为补充说明。 */
      body: z.string(),
    }),
  ),
  /** kind: change | suite | mutation; result: passed | failed | not_run */
  checks: list(z.object({ kind: z.string(), title: z.string(), result: z.string(), detail: z.string() })),
  unverified: list(z.string()),
  env_notes: list(z.string()),
  preexisting: list(z.object({ title: z.string(), path: z.string(), line: z.number(), detail: z.string() })),
  /** outcome: passed | failed | env_resolved | expected_failure | no_match | explore；v1 为空。 */
  commands_run: list(z.object({ command: z.string(), exit_code: z.number(), outcome: z.string(), note: z.string() })),
})
export type AIReport = z.infer<typeof aiReportSchema>

export const aiReviewSchema = z.object({
  Agent: z.string(),
  Verdict: z.string(),
  Report: aiReportSchema,
  PRNumber: z.number(),
  HeadSHA: z.string(),
  BaseSHA: z.string(),
  /** none | pending | published | failed */
  ReviewState: z.string(),
  ReviewURL: z.string(),
  ReviewError: z.string(),
  Created: z.string(),
})
export type AIReview = z.infer<typeof aiReviewSchema>

export const aiDevelopSchema = z.object({
  Reports: list(reportSchema),
  WorkItemURL: z.string(),
})
export type AIDevelop = z.infer<typeof aiDevelopSchema>

export const aiRunningTaskSchema = z.object({
  RunnerID: z.number(),
  TaskID: z.number(),
  RequestID: z.number(),
  Type: z.string(),
  Name: z.string(),
  Repo: z.string(),
  Orca: orcaBindingSchema,
  Stage: z.string(),
  Text: z.string(),
  TaskURL: z.string(),
  Started: z.string(),
})
export type AIRunningTask = z.infer<typeof aiRunningTaskSchema>

export const aiAgentSchema = z.object({
  Agent: z.string(),
  Name: z.string(),
  Version: z.string(),
  /** available | unavailable | backoff | unknown */
  State: z.string(),
  Reason: z.string(),
  CheckedAt: z.string().nullable(),
  BackoffUntil: z.string().nullable(),
})
export type AIAgent = z.infer<typeof aiAgentSchema>

export const aiRunnerSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  Role: z.string(),
  Version: z.string(),
  Platform: z.string(),
  Protocol: z.number(),
  NeedsUpgrade: z.boolean(),
  HostID: z.string(),
  Revoked: z.boolean(),
  Drain: z.boolean(),
  Online: z.boolean(),
  Capacity: z.number(),
  LastSeen: z.string().nullable(),
  /** ready | unavailable | unknown */
  OrcaState: z.string(),
  OrcaReason: z.string(),
  OrcaVersion: z.string(),
  OrcaRuntimeID: z.string(),
  DockerState: z.string(),
  DockerReason: z.string(),
  /** 旧连接器未上报时为 unknown。 */
  ToolchainState: z.string(),
  ToolchainReason: z.string(),
  ReportedAt: z.string().nullable(),
  Agents: list(aiAgentSchema),
  Tasks: list(aiRunningTaskSchema),
  Accepting: z.boolean(),
  ConnClass: z.string(),
})
export type AIRunner = z.infer<typeof aiRunnerSchema>

export const aiRunnerCountsSchema = z.object({
  Total: z.number(),
  Online: z.number(),
  Accepting: z.number(),
  Paused: z.number(),
  Offline: z.number(),
  Revoked: z.number(),
  Tasks: z.number(),
})
export type AIRunnerCounts = z.infer<typeof aiRunnerCountsSchema>

export const aiRequestURL = (id: number) => `/ai/requests/${id}`
export const aiTaskURL = (id: number) => `/ai/tasks/${id}`
export const aiRunnerURL = (name: string) => `/ai/runners/${encodeURIComponent(name)}`

