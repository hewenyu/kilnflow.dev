import { msg, parseText, type Text } from '../../i18n/messages'
import { backoff, maxBackoffMs, nextStepMs, parseLogMeta, pollMs } from './log'

export type LogStatus =
  | { kind: 'loading' }
  | { kind: 'live' }
  | { kind: 'next-step' }
  | { kind: 'complete' }
  | { kind: 'empty' }
  | { kind: 'retry'; why: Text; wait: number; failures: number }
  | { kind: 'expired'; why: 'unauthorized' | 'not-log' }
  | { kind: 'not-found'; message: Text }
  | { kind: 'failed'; status: number }

export interface LogSink {
  append: (text: string) => void
  reset: () => void
  shown: () => number
  status: (s: LogStatus) => void
  attempt: (next: number, prev: number) => void
  jobState: (state: string) => void
  truncated?: () => void
  /** 首次读完已有日志（恢复阅读位置的时机）。 */
  caughtUp: () => void
}

export interface PollerOptions {
  base: string
  /** 0 表示当前 attempt。 */
  attempt: number
  /** 为真时固定读取该 attempt，不随新尝试切换。 */
  explicit: boolean
  state: string
  sink: LogSink
  fetchFn?: typeof fetch
}

export class LogPoller {
  private attempt: number
  private offset = 0
  private decoder = new TextDecoder()
  private failures = 0
  private timer: ReturnType<typeof setTimeout> | undefined
  private stopped = false
  private inflight = false
  private caughtUp = false
  private tailChecked = false
  private lastState: string
  private readonly fetchFn: typeof fetch
  private ctl: AbortController | undefined
  private readonly onVisibility = (): void => {
    if (this.stopped) return
    if (this.isHidden()) {
      clearTimeout(this.timer)
      this.timer = undefined
      return
    }
    if (!this.inflight && this.timer === undefined) void this.poll()
  }

  constructor(private readonly opts: PollerOptions) {
    this.attempt = opts.attempt
    this.lastState = opts.state
    this.fetchFn = opts.fetchFn ?? ((...args) => fetch(...args))
  }

  start(): void {
    this.stopped = false
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', this.onVisibility)
    if (!this.isHidden()) void this.poll()
  }

  stop(): void {
    this.stopped = true
    clearTimeout(this.timer)
    this.timer = undefined
    this.ctl?.abort()
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', this.onVisibility)
  }

  retryNow(): void {
    if (this.inflight) return
    clearTimeout(this.timer)
    this.timer = undefined
    this.stopped = false
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', this.onVisibility)
    void this.poll()
  }

  private isHidden(): boolean {
    return typeof document !== 'undefined' && document.hidden
  }

  private isStopped(): boolean {
    return this.stopped
  }

  private later(ms: number): void {
    clearTimeout(this.timer)
    this.timer = undefined
    if (this.stopped || this.isHidden()) return
    this.timer = setTimeout(() => void this.poll(), ms)
  }

  private halt(s: LogStatus): void {
    this.stopped = true
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', this.onVisibility)
    this.opts.sink.status(s)
  }

  private retryLater(why: Text): void {
    this.failures++
    const wait = backoff(pollMs, this.failures - 1, maxBackoffMs)
    this.opts.sink.status({ kind: 'retry', why, wait, failures: this.failures })
    this.later(wait)
  }

  private switchTo(next: number): void {
    const prev = this.attempt
    this.attempt = next
    this.offset = 0
    this.tailChecked = false
    this.decoder = new TextDecoder()
    this.opts.sink.reset()
    this.opts.sink.attempt(next, prev)
    void this.poll()
  }

  private async poll(): Promise<void> {
    this.timer = undefined
    if (this.stopped || this.inflight || this.isHidden()) return
    const { base, explicit, sink } = this.opts
    const tail = !this.tailChecked && this.offset === 0 ? '&tail=1' : ''
    let res: Response
    let buf: ArrayBuffer | null = null
    let notFound: Text = ''
    const ctl = new AbortController()
    this.ctl = ctl
    this.inflight = true
    try {
      res = await this.fetchFn(`${base}/log?attempt=${this.attempt}&offset=${this.offset}${tail}`, {
        cache: 'no-store',
        credentials: 'same-origin',
        signal: ctl.signal,
      })
      if (res.ok) buf = await res.arrayBuffer()
      else if (res.status === 404) notFound = await errorText(res)
    } catch {
      this.inflight = false
      // stop 中止的请求不是断线，不进入退避重试
      if (ctl.signal.aborted) return
      if (!this.isStopped()) this.retryLater(msg('logView.disconnected'))
      return
    }
    this.inflight = false
    if (this.isStopped()) return
    if (res.status === 401) {
      this.halt({ kind: 'expired', why: 'unauthorized' })
      return
    }
    if (res.status === 404) {
      this.halt({ kind: 'not-found', message: notFound })
      return
    }
    if (res.status >= 400 && res.status < 500) {
      this.halt({ kind: 'failed', status: res.status })
      return
    }
    if (!res.ok || buf === null) {
      this.retryLater(msg('logView.serverError', { status: res.status }))
      return
    }
    const meta = res.redirected ? null : parseLogMeta(res.headers)
    if (!meta) {
      // 会话过期重定向到登录页等非日志响应，避免将 HTML 当作日志渲染
      this.halt({ kind: 'expired', why: 'not-log' })
      return
    }
    this.failures = 0
    if (tail) {
      this.tailChecked = true
      if (meta.start > 0) sink.truncated?.()
    }
    if (!this.attempt && meta.attempt) {
      this.attempt = meta.attempt
      sink.attempt(meta.attempt, 0)
    }
    if (meta.next >= this.offset) this.offset = meta.next
    const text = this.decoder.decode(buf, { stream: !meta.finished })
    if (text) sink.append(text)
    if (meta.state && meta.state !== this.lastState) {
      this.lastState = meta.state
      sink.jobState(meta.state)
    }
    if (buf.byteLength > 0) {
      sink.status({ kind: 'loading' })
      void this.poll()
      return
    }
    if (!this.caughtUp) {
      this.caughtUp = true
      sink.caughtUp()
    }
    if (!meta.finished) {
      sink.status({ kind: 'live' })
      this.later(pollMs)
      return
    }
    const tailText = this.decoder.decode()
    if (tailText) sink.append(tailText)
    if (!explicit && meta.current && meta.current !== this.attempt) {
      this.switchTo(meta.current)
      return
    }
    if (!explicit && !meta.terminal) {
      sink.status({ kind: 'next-step' })
      this.later(nextStepMs)
      return
    }
    this.halt(sink.shown() === 0 ? { kind: 'empty' } : { kind: 'complete' })
  }
}

async function errorText(res: Response): Promise<Text> {
  const body = (await res.text().catch(() => '')).trim()
  if (!(res.headers.get('Content-Type') ?? '').startsWith('application/json')) return body
  try {
    return parseText(JSON.parse(body))
  } catch {
    return body
  }
}
