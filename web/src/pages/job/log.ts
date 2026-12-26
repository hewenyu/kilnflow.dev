export const maxChars = 2_000_000
export const pollMs = 1500
export const maxBackoffMs = 30_000
export const nextStepMs = 3000
export const searchLimit = 5000

// 匹配不完整/完整的 ANSI CSI 控制序列（ESC 为控制字符）
const partialEscape = /\x1b(\[[0-9;?]*[ -/]*|\][^\x07\x1b]*\x1b?)?$/
const ansi = /\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))/g

/** 去除 ANSI 转义；pending 拼接跨分片截断的序列。 */
export function stripAnsi(pending: string, chunk: string): { text: string; pending: string } {
  const all = pending + chunk
  const rest = partialEscape.exec(all)?.[0] ?? ''
  return { text: all.slice(0, all.length - rest.length).replace(ansi, ''), pending: rest }
}

export function backoff(base: number, failures: number, max: number): number {
  return Math.min(base * 2 ** failures, max)
}

export interface LogMeta {
  start: number
  next: number
  finished: boolean
  state: string
  terminal: boolean
  attempt: number
  current: number
}

export function parseLogMeta(h: Headers): LogMeta | null {
  const type = h.get('Content-Type') ?? ''
  const next = h.get('X-Next-Offset')
  if (!type.startsWith('text/plain') || next === null) return null
  const n = Number(next)
  if (!Number.isFinite(n) || n < 0) return null
  const int = (name: string) => {
    const v = Number(h.get(name))
    return Number.isFinite(v) ? v : 0
  }
  return {
    start: Math.max(0, int('X-Log-Start')),
    next: n,
    finished: h.get('X-Finished') === 'true',
    state: h.get('X-Job-State') ?? '',
    terminal: h.get('X-Job-Terminal') === 'true',
    attempt: int('X-Attempt'),
    current: int('X-Current-Attempt'),
  }
}

export interface Match {
  line: number
  start: number
  length: number
}

/** 少数 Unicode 字符转小写后长度变化会破坏偏移，遇此回退为区分大小写查找。 */
export function findMatches(lines: readonly string[], term: string, limit = searchLimit): Match[] {
  if (term === '') return []
  const out: Match[] = []
  for (let line = 0; line < lines.length && out.length < limit; line++) {
    const text = lines[line] ?? ''
    let hay = text.toLowerCase()
    let needle = term.toLowerCase()
    if (hay.length !== text.length || needle.length !== term.length) {
      hay = text
      needle = term
    }
    for (let i = hay.indexOf(needle); i >= 0 && out.length < limit; i = hay.indexOf(needle, i + needle.length)) {
      out.push({ line, start: i, length: needle.length })
    }
  }
  return out
}

export function stepIndex(idx: number, dir: 1 | -1, count: number): number {
  if (count === 0) return -1
  if (idx < 0) return dir > 0 ? 0 : count - 1
  return (idx + dir + count) % count
}

export function logDownloadURL(base: string, attempt: number): string {
  return `${base}/log/download${attempt ? `?attempt=${attempt}` : ''}`
}

export interface SavedPosition {
  follow: boolean
  top: number
}

export function storageKey(base: string, attemptKey: string): string {
  return `kiln-log:${base}:${attemptKey}`
}

export function parsePosition(raw: string | null): SavedPosition | null {
  if (!raw) return null
  let v: unknown
  try {
    v = JSON.parse(raw)
  } catch {
    return null
  }
  if (typeof v !== 'object' || v === null || !('follow' in v) || !('top' in v)) return null
  const { follow, top } = v
  if (typeof follow !== 'boolean' || typeof top !== 'number' || !Number.isFinite(top)) return null
  return { follow, top }
}
