import { randomUUID } from 'node:crypto';
import { lstat, mkdir, readdir, readFile, rename, rm, stat, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { type DoneOutcome, doneOutcomes } from './done.js';
import { errMessage } from './errors.js';
import { KeyedMutex } from './mutex.js';
import type { TaskKind } from './reclaim.js';
import { type EnsuredTool, parseEnv, type ToolchainRecord } from './toolchain.js';

// 本机执行日志（docs/spec/08-orca.md §2.3，PLAN #33.4）。

export interface BindingRecord {
  runtimeId: string;
  startRequestId: string;
  runId: string;
  taskId: string;
  dispatchId: string;
  worktreePath: string;
  worktreeName: string;
}

export interface ClaimRecord {
  workItemId: string;
  branch: string;
  phase: string;
  issues: number[];
  /** 领取成功时给 Agent 的完整回复（含占位符替换），用于重试幂等重放。 */
  reply?: string;
}

/** kiln-orca task done 校验通过后记下的请求（PLAN #33.5）：同参数重跑沿用 retryRequest。 */
export interface DoneRecord {
  retryRequest: string;
  outcome: DoneOutcome;
  summary: string;
}

export interface ToolReply {
  code: number;
  output: string;
}

/** Agent 结束或被停后确定的结论（推送/checkpoint 前写入，恢复时不再重验）。 */
export interface VerdictRecord {
  outcome: number;
  errorClass: string;
  message: string;
  reviewReport?: string;
  deliveryReport?: string;
  push: boolean;
  checkpoint: boolean;
  stopAgent: boolean;
}

/** 待确认释放的 Orca 终端（PLAN #33.4，不占容量，超保留期放弃）。 */
export interface ReleaseRecord {
  dispatchId: string;
  since: number;
}

/** 待回收的 Orca 工作区与本地分支（PLAN #33.10，不占容量，超保留期放弃）。 */
export interface ReclaimRecord {
  since: number;
  repo: string;
  clone: string;
  kind?: TaskKind;
  start?: string;
  pushed?: string;
}

/** 待提交的 Complete 请求（推送/checkpoint 后写入，恢复时逐字重发）。 */
export interface CompleteRecord {
  outcome: number;
  errorClass: string;
  message: string;
  agentVersion: string;
  binding: BindingRecord;
  reviewReport?: string;
  delivery?: { report: string; branch: string; sha: string; checkpoint: boolean };
}

export interface JournalRecord {
  attemptId: string;
  epoch: string;
  spec: string;
  /** stopping 仍占容量；releasing / reclaiming 不占容量（见 docs/spec/08-orca.md §2.3–2.4）。 */
  stage: 'prepare' | 'start' | 'running' | 'finishing' | 'stopping' | 'releasing' | 'reclaiming';
  binding: BindingRecord;
  claim?: ClaimRecord;
  selectNote?: string;
  selectRounds?: number;
  /** 未领取成功时的回复缓存，用于重试幂等重放。 */
  claimReply?: ToolReply;
  services?: { project: string; desc: string[] };
  toolchain?: ToolchainRecord;
  baseCommit?: string;
  verdict?: VerdictRecord;
  complete?: CompleteRecord;
  done?: DoneRecord;
  startedAt: number;
  stopSince?: number;
  startFailed?: boolean;
  release?: ReleaseRecord;
  reclaim?: ReclaimRecord;
}

const probeFile = '.probe';
const recordExt = '.json';
export const journalFormat = 1;

/** 启动请求可能已发出但尚无 dispatch 且未确认失败。 */
export function startUnknown(r: JournalRecord): boolean {
  return !!r.binding.startRequestId && !r.binding.dispatchId && !r.startFailed;
}

export function emptyBinding(): BindingRecord {
  return { runtimeId: '', startRequestId: '', runId: '', taskId: '', dispatchId: '', worktreePath: '', worktreeName: '' };
}

export class Journal {
  private readonly order = new KeyedMutex();
  private readonly activeTemps = new Set<string>();

  constructor(readonly dir: string) {}

  fileOf(attemptId: string): string {
    return path.join(this.dir, `${attemptId}${recordExt}`);
  }

  /** 同步取快照并按 attemptId 串行落盘。 */
  save(r: JournalRecord): Promise<void> {
    const data = JSON.stringify({ format: journalFormat, ...r });
    return this.order.run(r.attemptId, () => this.write(this.fileOf(r.attemptId), data));
  }

  remove(attemptId: string): Promise<void> {
    return this.order.run(attemptId, () => rm(this.fileOf(attemptId), { force: true }));
  }

  /** 用与 save 相同的原子写方式探测目录可写性。 */
  async probe(): Promise<void> {
    const f = path.join(this.dir, probeFile);
    await this.write(f, '{}');
    await rm(f, { force: true });
  }

  private async write(file: string, data: string): Promise<void> {
    await mkdir(this.dir, { recursive: true, mode: 0o700 });
    const tmpName = `${path.basename(file)}.${randomUUID()}.tmp`;
    const tmp = path.join(path.dirname(file), tmpName);
    this.activeTemps.add(tmpName);
    try {
      await writeFile(tmp, data, { mode: 0o600 });
      await rename(tmp, file);
    } catch (err) {
      await rm(tmp, { force: true }).catch(() => undefined);
      throw err;
    } finally {
      this.activeTemps.delete(tmpName);
    }
  }

  async sweepTemp(): Promise<void> {
    for (const f of await readdir(this.dir).catch(() => [])) {
      if (f.endsWith('.tmp') && !this.activeTemps.has(f)) await rm(path.join(this.dir, f), { force: true });
    }
  }

  /** 列出未结束与无法读取的记录；目录不存在返回空，目录不可读直接抛出。 */
  async list(): Promise<JournalScan> {
    const out: JournalScan = { records: [], unreadable: [] };
    let files: string[];
    try {
      files = await readdir(this.dir);
    } catch (err) {
      if (isErrno(err, 'ENOENT')) return out;
      throw err;
    }
    for (const f of files.sort()) {
      if (!f.endsWith(recordExt)) continue;
      const file = path.join(this.dir, f);
      const attemptId = f.slice(0, -recordExt.length);
      let text: string;
      try {
        text = await readFile(file, 'utf8');
      } catch (err) {
        // 列出之后被删除（记录已经结束）；文件还在（例如指向不存在的目标的链接）时算读不了
        if (isErrno(err, 'ENOENT') && !(await lstat(file).then(() => true, () => false))) continue;
        out.unreadable.push({ attemptId, file, error: errMessage(err) });
        continue;
      }
      try {
        out.records.push(parseRecord(text, attemptId));
      } catch (err) {
        out.unreadable.push({ attemptId, file, error: errMessage(err) });
      }
    }
    return out;
  }
}

/** unreadableFix 是读不了的记录的处理方法（日志、上报、doctor 中给人看）。 */
export const unreadableFix =
  '其中可能有还在运行的 Agent：查看文件内容中的 dispatchId、startRequestId，在 Orca 中确认并停止对应的 Agent，然后删除这个文件（连接器不会自动删除）';

/** UnreadableRecord 是读不了的记录：attemptId 取自文件名（记录本身读不出来）。 */
export interface UnreadableRecord {
  attemptId: string;
  file: string;
  error: string;
}

/** JournalScan 是 Journal.list 的结果：可读的记录和读不了的记录。 */
export interface JournalScan {
  records: JournalRecord[];
  unreadable: UnreadableRecord[];
}

function isErrno(err: unknown, code: string): boolean {
  return err instanceof Error && 'code' in err && err.code === code;
}

// ---- 校验 ----

/** Problem 是不合格的位置和原因。 */
interface Problem {
  at: string;
  msg: string;
}
/** Rule 校验一个值：合格时返回 undefined。 */
type Rule = (v: unknown) => Problem | undefined;

const bad = (msg: string): Problem => ({ at: '', msg });
const str: Rule = (v) => (typeof v === 'string' ? undefined : bad('应为字符串'));
const num: Rule = (v) => (typeof v === 'number' && Number.isFinite(v) ? undefined : bad('应为数字'));
const bool: Rule = (v) => (typeof v === 'boolean' ? undefined : bad('应为布尔值'));
const optional =
  (r: Rule): Rule =>
  (v) =>
    v === undefined ? undefined : r(v);
/** count 是非负整数（轮数、次数）。 */
const count: Rule = (v) => (typeof v === 'number' && Number.isInteger(v) && v >= 0 ? undefined : bad('应为非负整数'));
const oneOf =
  (values: readonly string[]): Rule =>
  (v) =>
    typeof v === 'string' && values.includes(v) ? undefined : bad(`应为 ${values.join(' | ')} 之一，实际是 ${JSON.stringify(v)}`);
const listOf =
  (r: Rule): Rule =>
  (v) => {
    if (!Array.isArray(v)) return bad('应为数组');
    for (const [i, x] of v.entries()) {
      const p = r(x);
      if (p) return { at: `[${i}]${p.at && !p.at.startsWith('[') ? '.' : ''}${p.at}`, msg: p.msg };
    }
    return undefined;
  };
/** shape 校验对象的每个字段（类型参数保证 T 的每个字段都有规则；不认识的字段忽略）。 */
const shape =
  <T>(fields: { [K in keyof Required<T>]: Rule }): Rule =>
  (v) => {
    if (typeof v !== 'object' || v === null || Array.isArray(v)) return bad('应为对象');
    for (const [k, r] of Object.entries<Rule>(fields)) {
      const p = r(Reflect.get(v, k));
      if (p) return { at: p.at ? `${k}${p.at.startsWith('[') ? '' : '.'}${p.at}` : k, msg: p.msg };
    }
    return undefined;
  };

/** taskKinds 是 TaskKind 的全部取值。 */
const taskKinds = ['review', 'develop'] as const satisfies readonly TaskKind[];

/** stages 是 JournalRecord.stage 的全部取值。 */
const stages = ['prepare', 'start', 'running', 'finishing', 'stopping', 'releasing', 'reclaiming'] as const satisfies readonly JournalRecord['stage'][];

const bindingRule = shape<BindingRecord>({
  runtimeId: str,
  startRequestId: str,
  runId: str,
  taskId: str,
  dispatchId: str,
  worktreePath: str,
  worktreeName: str,
});
const replyRule = shape<ToolReply>({ code: num, output: str });
const envRule: Rule = (v) => {
  try {
    parseEnv(v);
    return undefined;
  } catch (err) {
    return bad(errMessage(err));
  }
};
const toolchainRule = shape<ToolchainRecord>({
  tools: listOf(shape<EnsuredTool>({ name: str, version: str, digest: str, dir: str, reused: bool })),
  env: envRule,
});

const recordRule = shape<JournalRecord>({
  done: optional(shape<DoneRecord>({ retryRequest: str, outcome: oneOf(doneOutcomes), summary: str })),
  attemptId: str,
  epoch: str,
  spec: str,
  stage: oneOf(stages),
  binding: bindingRule,
  claim: optional(shape<ClaimRecord>({ workItemId: str, branch: str, phase: str, issues: listOf(num), reply: optional(str) })),
  selectNote: optional(str),
  selectRounds: optional(count),
  claimReply: optional(replyRule),
  services: optional(shape<NonNullable<JournalRecord['services']>>({ project: str, desc: listOf(str) })),
  toolchain: optional(toolchainRule),
  baseCommit: optional(str),
  verdict: optional(
    shape<VerdictRecord>({
      outcome: num,
      errorClass: str,
      message: str,
      reviewReport: optional(str),
      deliveryReport: optional(str),
      push: bool,
      checkpoint: bool,
      stopAgent: bool,
    }),
  ),
  complete: optional(
    shape<CompleteRecord>({
      outcome: num,
      errorClass: str,
      message: str,
      agentVersion: str,
      binding: bindingRule,
      reviewReport: optional(str),
      delivery: optional(shape<NonNullable<CompleteRecord['delivery']>>({ report: str, branch: str, sha: str, checkpoint: bool })),
    }),
  ),
  startedAt: num,
  stopSince: optional(num),
  startFailed: optional(bool),
  release: optional(shape<ReleaseRecord>({ dispatchId: str, since: num })),
  reclaim: optional(shape<ReclaimRecord>({ since: num, repo: str, clone: str, kind: optional(oneOf(taskKinds)), start: optional(str), pushed: optional(str) })),
});

/** attemptIdPattern：attempt id 是规范的十进制数（同一个 attempt 不会有两个文件名）。 */
const attemptIdPattern = /^(0|[1-9][0-9]*)$/;

/**
 * parseRecord 解析、校验文件名为 <attemptId>.json 的记录内容；不合格时抛出（说明哪里不对）。只校验与文件名、格式版本、
 * 字段的类型和取值，以及恢复依赖的不变量（有 complete 就有 verdict；releasing 有 release，且 dispatch 不为空；reclaiming 有
 * reclaim、没有 release）；spec 能否还原为任务由 Attempt.fromJournal 检查。
 */
export function parseRecord(text: string, attemptId: string): JournalRecord {
  let v: unknown;
  try {
    v = JSON.parse(text);
  } catch (err) {
    throw new Error(`不是合法的 JSON（${errMessage(err)}）`, { cause: err });
  }
  if (typeof v === 'object' && v !== null && 'format' in v && v.format !== journalFormat) {
    throw new Error(`格式版本 ${JSON.stringify(v.format)} 不是这个版本的连接器能识别的（${journalFormat}），可能由更新版本的连接器写入`);
  }
  const p = recordRule(v);
  if (p) throw new Error(`字段 ${p.at || '（整条记录）'}：${p.msg}`);
  // 上面已经逐个字段校验过
  const { format: _format, ...rec } = v as JournalRecord & { format?: number };
  if (!attemptIdPattern.test(attemptId)) throw new Error(`文件名中的 attempt id ${JSON.stringify(attemptId)} 不是规范的十进制数`);
  if (rec.attemptId !== attemptId) throw new Error(`记录中的 attemptId ${JSON.stringify(rec.attemptId)} 与文件名不一致`);
  if (rec.complete && !rec.verdict) throw new Error('有要提交的请求（complete）但没有结论（verdict）');
  if (rec.stage === 'releasing' && !rec.release) throw new Error('阶段是 releasing 但没有要释放的终端（release）');
  if (rec.release && !rec.release.dispatchId) throw new Error('字段 release.dispatchId：不能为空');
  if (rec.stage === 'reclaiming' && !rec.reclaim) throw new Error('阶段是 reclaiming 但没有要回收的工作区（reclaim）');
  if (rec.stage === 'reclaiming' && rec.release) throw new Error('阶段是 reclaiming 但还有没有确认释放的终端（release）');
  if (rec.reclaim && !rec.reclaim.clone) throw new Error('字段 reclaim.clone：不能为空');
  return rec;
}

/** removeOlderThan 删除 dir 中修改时间早于 cutoff 的条目（keep 中的名字除外）。 */
export async function removeOlderThan(dir: string, cutoff: number, keep: Set<string> = new Set()): Promise<string[]> {
  const removed: string[] = [];
  for (const name of await readdir(dir).catch(() => [])) {
    if (keep.has(name)) continue;
    const p = path.join(dir, name);
    const st = await stat(p).catch(() => undefined);
    if (st && st.mtimeMs < cutoff) {
      await rm(p, { recursive: true, force: true });
      removed.push(name);
    }
  }
  return removed;
}
