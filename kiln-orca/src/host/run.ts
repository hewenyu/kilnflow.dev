import { existsSync } from 'node:fs';
import { mkdtemp, rm } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import type { Interceptor, Transport } from '@connectrpc/connect';
import { AgentProbe, agentDef, type AgentDef } from '../core/agents.js';
import { defaultTiming, inspectJournal } from '../core/attempt.js';
import { errMessage, RevokedError } from '../core/errors.js';
import type { Exec } from '../core/exec.js';
import { Git } from '../core/git.js';
import { type AuthConflict, machineAuthConflicts } from '../core/gitexec.js';
import { Journal, unreadableFix } from '../core/journal.js';
import { ConnectKiln } from '../core/kiln.js';
import type { Logger } from '../core/log.js';
import { defaultMailboxTiming, Mailbox } from '../core/mailbox.js';
import { KeyedMutex } from '../core/mutex.js';
import { Node, type NodeOptions, protocolVersion } from '../core/node.js';
import { OrcaCli } from '../core/orca.js';
import { Redactor, redactingLogger } from '../core/redact.js';
import { DockerServices, homeOwner, prepareDockerConfig } from '../core/services.js';
import { bundledSkillDir, SkillManager, type SkillProvisioner } from '../core/skill.js';
import { Toolchain } from '../core/toolchain.js';
import { hostId } from './enroll.js';
import { type Home, orcaFallback, serviceSettings } from './home.js';
import { lockFile } from './lock.js';
import { fileLogger, pruneLogs } from './logger.js';
import { serveTools } from './socket.js';
import { kilnRunnerLocator } from './toolchain.js';

const pruneIntervalMs = 24 * 60 * 60_000;

export interface RunOptions {
  home: Home;
  transport: (interceptors: Interceptor[]) => Transport;
  exec: Exec;
  version: string;
  toolCommand(home: Home, attemptId: bigint): string;
  signal: AbortSignal;
  /** 服务模式下正常日志仅写文件不写 stderr。 */
  service?: boolean;
  log?: Logger;
  intervals?: Pick<NodeOptions, 'idleMs' | 'statusIntervalMs'>;
  /** 个人认证检查输入（默认进程环境与账户主目录，测试可注入临时 HOME）。 */
  machineAuth?: Omit<MachineAuthCheck, 'exec'>;
  /** 默认按本进程环境构造 SkillManager，测试可注入替身。 */
  skill?: SkillProvisioner;
}

export function accountHome(): string | undefined {
  try {
    return os.userInfo().homedir;
  } catch {
    return undefined;
  }
}

export interface MachineAuthCheck {
  exec: Exec;
  env?: Record<string, string | undefined>;
  accountHome?: string;
}

/** 只读检查服务用户对任务仓库主机生效的个人认证配置（PLAN #33.13）。 */
export async function checkMachineAuth(c: MachineAuthCheck): Promise<AuthConflict[]> {
  const dir = await mkdtemp(path.join(os.tmpdir(), 'kiln-orca-auth-'));
  try {
    const env = c.env ?? process.env;
    return await machineAuthConflicts({ exec: c.exec, env, platform: process.platform, accountHome: c.accountHome ?? accountHome() }, dir);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

export function offeredAgents(names: string[]): AgentDef[] {
  return names.map((n) => agentDef(n)).filter((a): a is AgentDef => a !== undefined);
}

export interface JournalCheck {
  ok: boolean;
  summary: string;
  problems: string[];
}

/** 只读检查 journal，与节点恢复使用同一 inspectJournal 判定。 */
export async function checkJournal(j: Journal): Promise<JournalCheck> {
  let scan;
  try {
    scan = await inspectJournal(j);
  } catch (err) {
    return { ok: false, summary: `${j.dir} 读不了（${errMessage(err)}）：节点不能启动`, problems: [] };
  }
  if (scan.unreadable.length === 0) {
    const cleanup = scan.recoveries.filter((r) => r.kind === 'cleanup');
    const releasing = cleanup.filter((r) => r.rec.release).length;
    const reclaiming = cleanup.filter((r) => r.rec.reclaim).length;
    const parts = [releasing > 0 && `${releasing} 条待释放 Orca 中 Agent 的终端`, reclaiming > 0 && `${reclaiming} 条待回收的工作区`].filter((x): x is string => !!x);
    const note = parts.length > 0 ? `，其中 ${parts.join('、')}（不占容量，节点每分钟重试）` : '';
    return { ok: true, summary: `${j.dir}（${scan.recoveries.length} 条未结束的记录${note}）`, problems: [] };
  }
  return {
    ok: false,
    summary: `${scan.unreadable.length} 条记录读不了，节点不领取新任务、不回收测试服务。${unreadableFix}`,
    problems: scan.unreadable.map((u) => `${u.file}：${u.error}`),
  };
}

/** 运行连接器直至 signal 中止；节点被吊销时完成清理并抛出 RevokedError（CLI 退出码 0 防止服务重启）。 */
export async function runConnector(o: RunOptions): Promise<void> {
  const { home, exec } = o;
  const config = await home.loadConfig();
  const state = await home.loadState();
  const seed = await home.key(false);
  await home.prepareRunDirs(config);
  const release = lockFile(home.lockPath);
  try {
    const redactor = new Redactor();
    const log = redactingLogger(o.log ?? fileLogger(home.path('logs'), { console: !o.service }), redactor);
    const server = config.server || state.server;
    const git = new Git(exec);
    const orca = new OrcaCli(exec, config.orca);
    const services = new DockerServices(exec, serviceSettings(config), () => prepareDockerConfig(home.path('docker')), homeOwner(home.dir));
    const agents = new AgentProbe(exec, offeredAgents(config.agents));
    const skill =
      o.skill ??
      new SkillManager({
        homeDir: os.homedir(),
        env: process.env,
        sourceDir: bundledSkillDir(),
        version: o.version,
        protocol: protocolVersion,
        log,
      });
    const mailbox = new Mailbox(orca, git, home.identityStore(), home.dir, log, defaultMailboxTiming, redactor);
    const node: Node = new Node(
      {
        kiln: new ConnectKiln(o.transport, BigInt(state.runnerId), seed),
        orca,
        git,
        services,
        servicesReady: () => node.servicesReady,
        toolchain: new Toolchain(exec, kilnRunnerLocator(config.kiln_runner), home.toolchainsDir),
        agents,
        mailbox,
        journal: new Journal(home.journalDir),
        log,
        redactor,
        reposDir: home.reposDir(config),
        tasksDir: home.path('tasks'),
        toolCommand: (id) => o.toolCommand(home, id),
        skill,
        orcaFallback: orcaFallback(config.orca),
        repoLock: new KeyedMutex(),
        orcaRepoIds: new Map(),
        runtimeId: () => node.runtimeId,
        timing: defaultTiming,
        now: Date.now,
      },
      {
        version: o.version,
        capacity: config.max_tasks,
        hostId: await hostId(exec),
        orcaStatus: () => orca.status(),
        dockerStatus: () => services.available(),
        drained: () => existsSync(home.drainFile),
        revoked: await home.isRevoked(state.runnerId),
        onRevoked: () => home.setRevoked(state.runnerId),
        ...o.intervals,
      },
    );
    const notHere = (id: string) => `attempt ${id} 不在这个节点上执行（已经结束或不存在），不要再继续。`;
    const pendingOpRevocations = new Set<Promise<unknown>>();
    const tools = await serveTools(
      home.socketPath,
      async (req) => {
        const at = node.attempt(req.attempt);
        if (!at) return { code: 1, output: notHere(req.attempt) };
        return at.tool(req.cmd, req.args);
      },
      (req) => {
        const at = node.attempt(req.attempt);
        if (!at) return Promise.resolve({ code: 1, output: notHere(req.attempt), op: '' });
        const r = at.openTransport(req.url, req.pid);
        const close = r.onClose;
        if (!close) return Promise.resolve(r);
        return Promise.resolve({
          ...r,
          onClose: () => {
            const p = close().finally(() => pendingOpRevocations.delete(p));
            pendingOpRevocations.add(p);
          },
        });
      },
    );
    await pruneLogs(home.path('logs')).catch(() => undefined);
    const prune = setInterval(() => void pruneLogs(home.path('logs')).catch(() => undefined), pruneIntervalMs);
    log.info('kiln-orca 已启动', { version: o.version, server, runner: state.runnerId, name: state.name, maxTasks: config.max_tasks, agents: config.agents });
    let running = true;
    void checkMachineAuth({ exec, ...o.machineAuth })
      .catch((err: unknown) => [{ key: '检查失败', source: errMessage(err) }])
      .then((conflicts) => {
        if (!running) return;
        for (const c of conflicts) {
          log.warn('执行机器上有会对任务仓库主机生效的个人认证配置（或无法检查）：不经 kiln-orca task exec 的 git 可能以这个身份访问仓库；去掉它（kiln-orca doctor 查看）', {
            key: c.key,
            source: c.source,
          });
        }
      })
      .catch(() => undefined);
    const onAbort = () => log.info('收到退出信号，停止领取；Orca 中的 Agent 继续运行，重启后恢复');
    o.signal.addEventListener('abort', onAbort, { once: true });
    try {
      await node.run(o.signal);
    } catch (err) {
      if (err instanceof RevokedError) log.error('这个节点已在 Kiln 中被吊销：退出，服务不再自动重启。重新注册（kiln-orca enroll）后用 kiln-orca service restart 启动');
      throw err;
    } finally {
      running = false;
      o.signal.removeEventListener('abort', onAbort);
      clearInterval(prune);
      const stopped = new Promise<void>((r) => tools.close(() => r()));
      // /op 长连接不会自行关闭，须主动断开以便触发凭据吊销并退出
      tools.closeAllConnections();
      await stopped;
      await Promise.allSettled([...pendingOpRevocations]);
      await rm(home.socketPath, { force: true });
    }
  } finally {
    release();
  }
}
