import { createHash, randomUUID } from 'node:crypto';
import { constants as fsConstants, existsSync } from 'node:fs';
import { mkdir, open, readdir, rename, rm, symlink, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { repoOfPath, safeRepoPath } from './credentials.js';
import { type Exec, ExecError, exitedNormally } from './exec.js';

// Agent 按操作签发 git 凭据的传输包装与认证冲突检查（docs/spec/08-orca.md §5，PLAN #33.13）。

export const remoteHelpers: readonly string[] = ['git-remote-http', 'git-remote-https', 'git-remote-ftp', 'git-remote-ftps'];

/** 用 / 原始拼接而不做词法 normalize，保证与 git/libcurl 一致由文件系统按原序解析符号链接与 ..（同 CI Runner joinRaw）。 */
export function joinRaw(dir: string, rel: string): string {
  return dir ? `${dir}/${rel}` : rel;
}

/** 查询 git 真实 exec 目录（清掉外层 GIT_EXEC_PATH），保留末尾空格仅去终止换行。 */
export async function realExecPath(exec: Exec, env: Record<string, string | undefined>): Promise<string> {
  const args = ['--exec-path'];
  const r = await exec('git', args, { env: { ...env, GIT_EXEC_PATH: undefined }, timeoutMs: authQueryTimeoutMs });
  if (r.code !== 0 || !exitedNormally(r)) throw new ExecError('git', args, r);
  const out = r.stdout.endsWith('\n') ? r.stdout.slice(0, -1) : r.stdout;
  if (!path.isAbsolute(out)) throw new Error(`git --exec-path 给出的不是绝对路径：${out}`);
  return out;
}

/** 在 root 下原子准备 real 的镜像目录，仅将 remoteHelpers 替换为 wrapper(helper)。 */
export async function ensureExecMirror(root: string, real: string, wrapper: (helper: string) => string): Promise<string> {
  const key = createHash('sha256')
    .update(real)
    .update('\0')
    .update(wrapper(''))
    .digest('hex')
    .slice(0, 16);
  const dir = path.join(root, key);
  if (existsSync(dir)) return dir;
  await mkdir(root, { recursive: true, mode: 0o700 });
  const tmp = path.join(root, `.tmp-${randomUUID()}`);
  await mkdir(tmp, { mode: 0o700 });
  try {
    for (const name of await readdir(real)) {
      const target = joinRaw(real, name);
      if (remoteHelpers.includes(name)) await writeFile(path.join(tmp, name), wrapper(target), { mode: 0o755 });
      else await symlink(target, path.join(tmp, name));
    }
    await rename(tmp, dir);
  } catch (err) {
    await rm(tmp, { recursive: true, force: true });
    if (existsSync(dir)) return dir;
    throw err;
  }
  return dir;
}

export interface AuthConflict {
  key: string;
  source: string;
}

export interface AuthCheck {
  exec: Exec;
  env: Record<string, string | undefined>;
  cwd?: string;
  platform: NodeJS.Platform;
  /** HOME 未设置时 libcurl 回退使用账户主目录查 netrc。 */
  accountHome?: string;
  timeoutMs?: number;
}

/** 单次 git config / netrc 查询超时；超时按查询失败（冲突）保守拒绝传输。 */
export const authQueryTimeoutMs = 30_000;

const extraHeaderKey = 'http.extraheader';

/** 检查单次 git HTTP(S) 传输（insteadOf 改写后）的认证冲突；查询失败亦视为冲突，返回值不含密钥原文。 */
export async function authConflicts(url: string, c: AuthCheck): Promise<AuthConflict[]> {
  const out: AuthConflict[] = [];
  let u: URL | undefined;
  try {
    u = new URL(url);
  } catch {
    // 非 URL 形式（如 scp）不经过 HTTP 远程助手
  }
  if (u && (u.username || u.password)) out.push({ key: '地址中的用户名或密码', source: `地址 ${safeURL(url)}（可能来自 url.<地址>.insteadOf）` });
  // GIT_CONFIG 仅作用于 git config 命令本身，远程助手不读它
  const env = { ...c.env, GIT_CONFIG: undefined };
  const query = u?.password ? withoutPassword(u) : url;
  const r = await c.exec('git', ['config', '-z', '--get-urlmatch', extraHeaderKey, query], { env, cwd: c.cwd, timeoutMs: c.timeoutMs ?? authQueryTimeoutMs });
  const unmatched = r.code === 1 && exitedNormally(r);
  if (r.code === 0 && exitedNormally(r) && hasHeaderValue(r.stdout)) out.push({ key: extraHeaderKey, source: await extraHeaderOrigin(query, { ...c, env }) });
  else if (r.code !== 0 && !unmatched) {
    out.push({ key: extraHeaderKey, source: `查询失败（git config --get-urlmatch 退出码 ${r.code}，例如配置文件损坏）：在同一个目录中运行 git config --get-urlmatch ${extraHeaderKey} <地址> 查看原因` });
  }
  if (u) out.push(...(await netrcConflicts(u.hostname.replace(/^\[(.*)\]$/, '$1'), c)));
  return out;
}

export const machineCheckURL = 'https://github.com/';

/** 诊断服务用户对任务仓库主机生效的个人认证配置；dir 须为不在任何仓库中的空目录。 */
export async function machineAuthConflicts(c: Omit<AuthCheck, 'cwd'>, dir: string): Promise<AuthConflict[]> {
  const env = { ...c.env, GIT_DIR: undefined, GIT_WORK_TREE: undefined, GIT_CEILING_DIRECTORIES: path.dirname(dir) };
  const check = { ...c, env, cwd: dir };
  const out = await authConflicts(machineCheckURL, check);
  for (const [scope, name] of configScopes(env)) {
    if (scope[0] !== '--local') out.push(...(await scopedHeaders(scope, name, scope[0] === '--system' ? '系统配置' : '全局配置', check)));
  }
  return out;
}

async function scopedHeaders(scope: string[], name: string, kind: string, c: AuthCheck): Promise<AuthConflict[]> {
  const r = await c.exec('git', ['config', ...scope, '--includes', '--show-origin', '-z', '--get-regexp', String.raw`^http\..+\.extraheader$`], {
    env: c.env,
    cwd: c.cwd,
    timeoutMs: c.timeoutMs ?? authQueryTimeoutMs,
  });
  if (r.code === 1 && exitedNormally(r)) return [];
  if (r.code !== 0 || !exitedNormally(r)) {
    return [{ key: `http.<地址>.${extraHeaderKey.slice('http.'.length)}`, source: `${name}：查询失败（git config ${scope.join(' ')} --get-regexp 退出码 ${r.code}，例如配置文件损坏）` }];
  }
  const host = new URL(machineCheckURL).hostname;
  const out: AuthConflict[] = [];
  const seen = new Set<string>();
  // -z --show-origin 输出交替的 "来源\0键\n值\0"，隐式 true 只有键
  const parts = r.stdout.split('\0');
  for (let i = 0; i + 1 < parts.length; i += 2) {
    const origin = (parts[i] ?? '').replace(/^file:/, '');
    const rec = parts[i + 1] ?? '';
    if (!rec) continue;
    const nl = rec.indexOf('\n');
    const key = nl < 0 ? rec : rec.slice(0, nl);
    if (nl >= 0 && rec.length === nl + 1) continue;
    const url = key.slice('http.'.length, -'.extraheader'.length);
    if (!url || !urlHostMatches(url, host)) continue;
    const shown = `http.${safeURL(url)}.extraheader`;
    if (seen.has(shown)) continue;
    seen.add(shown);
    out.push({ key: shown, source: origin ? `${kind} ${origin}` : name });
  }
  return out;
}

// 与 git urlmatch 规则一致：主机名中的 * 仅匹配单个标签且标签数须相同
function urlHostMatches(url: string, host: string): boolean {
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    return false;
  }
  const pattern = u.hostname.split('.');
  const labels = host.toLowerCase().split('.');
  return pattern.length === labels.length && pattern.every((p, i) => p === labels[i] || (p.includes('*') && globLabel(p).test(labels[i] ?? '')));
}

function globLabel(p: string): RegExp {
  return new RegExp(`^${p.split('*').map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, String.raw`\$&`)).join('[^.]*')}$`);
}

/** 与 git http.c 一致：只有零长度值清空 extraHeader 列表，纯空白仍追加；只剥离末尾 NUL，不 trim。 */
export function hasHeaderValue(out: string): boolean {
  return (out.endsWith('\0') ? out.slice(0, -1) : out).length > 0;
}

function withoutPassword(u: URL): string {
  const v = new URL(u.href);
  v.password = '';
  return v.href;
}

/** 诊断用净化地址：只保留协议、主机与合法 owner/name，剥离凭据、query 与 fragment。 */
export function safeURL(raw: string): string {
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return '（不能解析的地址，不显示）';
  }
  const repo = safeRepoPath(raw) ? repoOfPath(u.pathname) : '';
  return `${u.protocol}//${u.host}/${repo || '…'}`;
}

// git 2.46+ 支持 config get --show-origin --url=；旧版（Debian bookworm 2.39 / Apple git）回退按范围查 --get-urlmatch
async function extraHeaderOrigin(url: string, c: AuthCheck): Promise<string> {
  const r = await c.exec('git', ['config', 'get', '--show-origin', `--url=${url}`, extraHeaderKey], { env: c.env, cwd: c.cwd, timeoutMs: c.timeoutMs ?? authQueryTimeoutMs });
  const origin = r.code === 0 ? (r.stdout.split('\t')[0] ?? '').trim() : '';
  if (origin) return `git 配置 ${origin}`;
  const found: string[] = [];
  for (const [scope, name] of configScopes(c.env)) {
    const q = await c.exec('git', ['config', ...scope, '--includes', '-z', '--get-urlmatch', extraHeaderKey, url], { env: c.env, cwd: c.cwd, timeoutMs: c.timeoutMs ?? authQueryTimeoutMs });
    if (q.code === 0 && exitedNormally(q) && hasHeaderValue(q.stdout)) found.push(name);
  }
  return found.length > 0
    ? `git 配置：${found.join('；')}（含其中 include 的文件）`
    : 'git 配置（不在本地、全局、系统配置文件中：来自环境变量配置 GIT_CONFIG_COUNT / GIT_CONFIG_PARAMETERS 或 git -c）';
}

// 全局配置逐文件用 --file 查：git --global 在 ~/.gitconfig 存在时会跳过 XDG 配置
function configScopes(env: Record<string, string | undefined>): Array<[string[], string]> {
  const out: Array<[string[], string]> = [[['--local'], '本地配置（这个仓库的 .git/config）']];
  for (const f of globalConfigFiles(env)) out.push([['--file', f], `全局配置 ${f}`]);
  if (!gitEnvTrue(env.GIT_CONFIG_NOSYSTEM)) {
    out.push([['--system'], env.GIT_CONFIG_SYSTEM ? `系统配置 ${env.GIT_CONFIG_SYSTEM}` : '系统配置（git config --system --list --show-origin 可以看到文件）']);
  }
  return out;
}

/** 按 git_env_bool 规则（在 git 2.39.5 / 2.47.3 核实）判断真值；不确定值一律保守返回 false。 */
export function gitEnvTrue(v: string | undefined): boolean {
  if (v === undefined) return false;
  if (/^(true|yes|on)$/i.test(v)) return true;
  const m = /^[ \t\n\v\f\r]*[+-]?([0-9]+)$/.exec(v);
  return m !== null && /[1-9]/.test(m[1]!);
}

/** 返回 git 读取的全局配置文件路径列表（GIT_CONFIG_GLOBAL 优先，否则 XDG 与 ~/.gitconfig）。 */
export function globalConfigFiles(env: Record<string, string | undefined>): string[] {
  if (env.GIT_CONFIG_GLOBAL !== undefined) return env.GIT_CONFIG_GLOBAL ? [env.GIT_CONFIG_GLOBAL] : [];
  const files: string[] = [];
  if (env.XDG_CONFIG_HOME) files.push(joinRaw(env.XDG_CONFIG_HOME, 'git/config'));
  else if (env.HOME) files.push(joinRaw(env.HOME, '.config/git/config'));
  if (env.HOME) files.push(joinRaw(env.HOME, '.gitconfig'));
  return files;
}

/** 列出 libcurl 可能读取的所有 netrc 候选路径（同 internal/runner/gitauth.go）。 */
export function netrcFiles(c: AuthCheck): string[] {
  const files: string[] = [];
  if (c.env.NETRC) files.push(path.isAbsolute(c.env.NETRC) ? c.env.NETRC : joinRaw(c.cwd ?? '', c.env.NETRC));
  const homes = [c.env.HOME, c.accountHome, c.platform === 'win32' ? c.env.USERPROFILE : undefined].filter((h): h is string => !!h);
  const names = c.platform === 'win32' ? ['_netrc', '.netrc'] : ['.netrc'];
  for (const h of new Set(homes)) for (const n of names) files.push(joinRaw(h, n));
  return [...new Set(files)];
}

export const maxNetrcBytes = 1 << 20;

type NetrcRead = { text: string } | { missing: true } | { problem: string };

/** 带超时与大小上限读取 netrc，使用 O_NONBLOCK 防止无写端 FIFO 阻塞。 */
export async function readNetrc(file: string, timeoutMs: number): Promise<NetrcRead> {
  let timer: NodeJS.Timeout | undefined;
  const expired = new Promise<NetrcRead>((resolve) => {
    timer = setTimeout(() => resolve({ problem: `读取超时（${timeoutMs} ms）` }), timeoutMs);
  });
  try {
    return await Promise.race([readNetrcBounded(file), expired]);
  } finally {
    clearTimeout(timer);
  }
}

async function readNetrcBounded(file: string): Promise<NetrcRead> {
  let fh;
  try {
    fh = await open(file, fsConstants.O_RDONLY | fsConstants.O_NONBLOCK);
  } catch (err) {
    const code = (err as NodeJS.ErrnoException).code;
    // HOME=/dev/null 时 /dev/null/.netrc 返回 ENOTDIR，与 ENOENT 同视作不存在
    return code === 'ENOENT' || code === 'ENOTDIR' ? { missing: true } : { problem: `读不了（${code ?? '未知错误'}）` };
  }
  try {
    const st = await fh.stat();
    if (!st.isFile()) return { problem: '不是普通文件' };
    if (st.size > maxNetrcBytes) return { problem: `超过 ${maxNetrcBytes} 字节` };
    const buf = Buffer.alloc(maxNetrcBytes + 1);
    let n = 0;
    for (;;) {
      const { bytesRead } = await fh.read(buf, n, buf.length - n, n);
      if (bytesRead === 0) break;
      n += bytesRead;
      if (n > maxNetrcBytes) return { problem: `超过 ${maxNetrcBytes} 字节` };
    }
    return { text: buf.subarray(0, n).toString('utf8') };
  } catch (err) {
    return { problem: `读不了（${(err as NodeJS.ErrnoException).code ?? '未知错误'}）` };
  } finally {
    await fh.close();
  }
}

const netrcKey = {
  machine: (host: string) => `netrc 中的主机 ${host}`,
  default: () => 'netrc 中的 default',
  escape: () => 'netrc 中带转义的引号（无法确定对哪个主机生效）',
} as const;

// 保守检查（同 internal/runner/gitauth.go netrcConflicts）：出现 host / default / 转义引号或读不了均视为冲突
async function netrcConflicts(host: string, c: AuthCheck): Promise<AuthConflict[]> {
  const out: AuthConflict[] = [];
  for (const file of netrcFiles(c)) {
    const r = await readNetrc(file, c.timeoutMs ?? authQueryTimeoutMs);
    if ('missing' in r) continue;
    if ('problem' in r) {
      out.push({ key: 'netrc', source: `查询失败：${file} ${r.problem}` });
      continue;
    }
    const m = netrcMention(r.text, host);
    if (m) out.push({ key: netrcKey[m](host), source: file });
  }
  return out;
}

// libcurl ISSPACE 仅含 ASCII 空白（不能用 JS \s）；与 internal/runner/gitauth.go 保持同步
const netrcSep = `[ \t\n\v\f\r"']`;
const netrcEscape = /"[^"\n]*\\/;

/** 按 netrcSep 边界保守匹配 host、default 或引号内反斜杠转义。 */
export function netrcMention(text: string, host: string): '' | 'machine' | 'default' | 'escape' {
  const word = (w: string) => new RegExp(`(^|${netrcSep})${w.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}(${netrcSep}|$)`, 'i');
  if (word(host).test(text)) return 'machine';
  if (word('default').test(text)) return 'default';
  if (netrcEscape.test(text)) return 'escape';
  return '';
}
