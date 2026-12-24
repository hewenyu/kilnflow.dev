import { spawn } from 'node:child_process';
import { constants } from 'node:os';

export interface ExecResult {
  code: number;
  stdout: string;
  stderr: string;
  /** 外部信号终止时设置（此时 code 为 128 + 信号编号）；超时/超限/中止不设此字段。 */
  signal?: NodeJS.Signals;
  /** 仅 end 为 exit 时 code 才是命令自身退出码；未设置时（测试替身）按 exit 处理。 */
  end?: ExecEnd;
}

export type ExecEnd = 'exit' | 'signal' | 'timeout' | 'overflow' | 'abort' | 'notrun';

export function exitedNormally(r: ExecResult): boolean {
  return (r.end ?? 'exit') === 'exit' && r.signal === undefined;
}

/** 优先判断 end === 'notrun'，未设 end 时回退判断退出码 127。 */
export function notRun(r: ExecResult): boolean {
  return r.end === undefined ? r.code === notRunCode : r.end === 'notrun';
}

export interface ExecOptions {
  cwd?: string;
  /** 覆盖环境变量；值为 undefined 时删除。 */
  env?: Record<string, string | undefined>;
  timeoutMs?: number;
  /** SIGTERM 后等待多久再 SIGKILL（默认 defaultKillGraceMs）。 */
  killGraceMs?: number;
  /** 子进程退出后等待管道读完的上限（默认 defaultPipeDrainMs）。 */
  pipeDrainMs?: number;
  /** stdout/stderr 各自收集字节上限（默认 defaultMaxOutputBytes）。 */
  maxOutputBytes?: number;
  signal?: AbortSignal;
  /** 写入子进程 stdin 后立即关闭。 */
  input?: string;
}

export type Exec = (cmd: string, args: readonly string[], opts?: ExecOptions) => Promise<ExecResult>;

export class ExecError extends Error {
  constructor(
    readonly cmd: string,
    readonly args: readonly string[],
    readonly result: ExecResult,
  ) {
    super(`${cmd} ${args.slice(0, 3).join(' ')}：退出码 ${result.code}：${tail((result.stderr + '\n' + result.stdout).trim(), 2000)}`);
    this.name = 'ExecError';
  }
}

export function tail(s: string, n: number): string {
  return s.length <= n ? s : '…' + s.slice(s.length - n);
}

/** SIGTERM 宽限期（git 收到 SIGTERM 会清理锁文件）。 */
export const defaultKillGraceMs = 10_000;

/** 子进程退出后等待管道关闭的上限，防止孙进程继承管道永久挂起。 */
export const defaultPipeDrainMs = 1_000;

/** stdout/stderr 各自上限；超限时终止进程并置空 stdout，避免截断 JSON 被误解析。 */
export const defaultMaxOutputBytes = 16 << 20;

/** 超时退出码（同 coreutils timeout）。 */
export const timeoutCode = 124;
/** 输出超限终止退出码。 */
export const outputLimitCode = 125;
const notRunCode = 127;
const abortMessage = 'AbortError: 已中止';

/** 不经 shell 执行子进程；超时/中止/超限先 SIGTERM 再 SIGKILL，结果只结算一次并清理全部定时器。 */
export const nodeExec: Exec = (cmd, args, opts = {}) =>
  new Promise((resolve) => {
    const { signal } = opts;
    if (signal?.aborted) {
      resolve({ code: notRunCode, stdout: '', stderr: abortMessage, end: 'abort' });
      return;
    }
    const env: NodeJS.ProcessEnv = { ...process.env };
    for (const [k, v] of Object.entries(opts.env ?? {})) {
      if (v === undefined) delete env[k];
      else env[k] = v;
    }
    const child = opts.input === undefined ? spawn(cmd, [...args], { cwd: opts.cwd, env, stdio: ['ignore', 'pipe', 'pipe'] }) : spawn(cmd, [...args], { cwd: opts.cwd, env, stdio: ['pipe', 'pipe', 'pipe'] });
    if (opts.input !== undefined) {
      // 子进程提前退出写 stdin 会触发 EPIPE，结果以退出码为准
      child.stdin?.on('error', () => undefined);
      child.stdin?.end(opts.input);
    }
    let stdout = '';
    let stderr = '';
    const maxOutput = opts.maxOutputBytes ?? defaultMaxOutputBytes;
    const sizes = { stdout: 0, stderr: 0 };
    let overflowedStream: 'stdout' | 'stderr' | undefined;
    let settled = false;
    let exited = false;
    let exitCode: number | null = null;
    let exitSignal: NodeJS.Signals | null = null;
    let ending: 'timeout' | 'abort' | 'overflow' | undefined;
    const drainMs = opts.pipeDrainMs ?? defaultPipeDrainMs;
    const timers = new Set<NodeJS.Timeout>();
    const after = (ms: number, fn: () => void) => timers.add(setTimeout(fn, ms));

    const result = (): ExecResult => {
      if (overflowedStream) return { code: outputLimitCode, stdout: '', stderr: stderr + `\n${overflowedStream} 超过 ${maxOutput} 字节，已终止命令`, end: 'overflow' };
      if (ending === 'timeout') return { code: timeoutCode, stdout, stderr: stderr + `\n超时（${opts.timeoutMs} ms）`, end: 'timeout' };
      if (ending === 'abort') return { code: notRunCode, stdout, stderr: stderr + '\n' + abortMessage, end: 'abort' };
      // 按 shell 约定返回 128 + 信号编号，避免与命令退出码 1 混淆
      if (exitCode === null) {
        const sig = exitSignal ?? undefined;
        return { code: 128 + (sig ? (constants.signals[sig] ?? 0) : 0), stdout, stderr: stderr + `\n被信号 ${sig ?? '（未知）'} 终止`, signal: sig, end: 'signal' };
      }
      return { code: exitCode, stdout, stderr, end: 'exit' };
    };
    const settle = (r: ExecResult = result()) => {
      if (settled) return;
      settled = true;
      for (const t of timers) clearTimeout(t);
      signal?.removeEventListener('abort', onAbort);
      // 销毁管道避免孙进程句柄拖住事件循环
      child.stdout.destroy();
      child.stderr.destroy();
      resolve(r);
    };
    const terminate = (reason: 'timeout' | 'abort' | 'overflow') => {
      if (settled || ending) return;
      ending = reason;
      if (exited) {
        settle();
        return;
      }
      child.kill('SIGTERM');
      after(opts.killGraceMs ?? defaultKillGraceMs, () => {
        if (!exited) child.kill('SIGKILL');
        // SIGKILL 后不保证收到 exit，到期兜底结算
        after(drainMs, () => settle());
      });
    };
    const onAbort = () => terminate('abort');

    if (opts.timeoutMs) after(opts.timeoutMs, () => terminate('timeout'));
    signal?.addEventListener('abort', onAbort, { once: true });
    const collect = (stream: 'stdout' | 'stderr') => (d: string) => {
      if (overflowedStream) return;
      sizes[stream] += Buffer.byteLength(d);
      if (sizes[stream] > maxOutput) {
        overflowedStream = stream;
        terminate('overflow');
        return;
      }
      if (stream === 'stdout') stdout += d;
      else stderr += d;
    };
    child.stdout.setEncoding('utf8').on('data', collect('stdout'));
    child.stderr.setEncoding('utf8').on('data', collect('stderr'));
    child.on('error', (err) => {
      // 仅 pid === undefined 表示未启动；其他错误（如发信号失败）仍等待 exit/定时器
      if (child.pid === undefined) settle({ code: notRunCode, stdout, stderr: stderr + String(err), end: 'notrun' });
    });
    child.on('exit', (code, sig) => {
      exited = true;
      exitCode = code;
      exitSignal = sig;
      after(drainMs, () => settle());
    });
    child.on('close', () => settle());
  });

export async function must(exec: Exec, cmd: string, args: readonly string[], opts?: ExecOptions): Promise<string> {
  const r = await exec(cmd, args, opts);
  if (r.code !== 0) throw new ExecError(cmd, args, r);
  return r.stdout.trim();
}
