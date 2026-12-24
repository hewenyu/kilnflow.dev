import { formatClock } from '../i18n/datetime'
import { defaultLocale, type Locale } from '../i18n/locale-id'
import { isMsgKey, msg, translate, type MsgKey, type Params } from '../i18n/messages'

const tr = (locale: Locale, id: MsgKey, params?: Params) => translate(locale, msg(id, params))

/** Unix 秒或 Go RFC 3339 时间字符串；0、空串、null 与 Go 零值时间均视为无。 */
export type TimeLike = number | string | null | undefined

export function toDate(t: TimeLike): Date | null {
  if (t === null || t === undefined || t === 0 || t === '') return null
  if (typeof t === 'number') return new Date(t * 1000)
  if (t.startsWith('0001-01-01')) return null
  const d = new Date(t)
  return Number.isNaN(d.getTime()) ? null : d
}

const pad = (n: number) => String(n).padStart(2, '0')

export function clock(t: TimeLike, locale: Locale = defaultLocale): string {
  const d = toDate(t)
  if (!d) return ''
  return formatClock(locale, d)
}

export function timeOfDay(t: TimeLike): string {
  const d = toDate(t)
  if (!d) return ''
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

export function ago(t: TimeLike, now: number = Date.now(), locale: Locale = defaultLocale): string {
  const d = toDate(t)
  if (!d) return ''
  const s = Math.max(0, Math.floor((now - d.getTime()) / 1000))
  if (s < 60) return tr(locale, 'time.secondsAgo', { count: s })
  if (s < 3600) return tr(locale, 'time.minutesAgo', { count: Math.floor(s / 60) })
  if (s < 48 * 3600) return tr(locale, 'time.hoursAgo', { count: Math.floor(s / 3600) })
  return formatClock(locale, d)
}

export function dur(a: number, b: number, now: number = Date.now(), locale: Locale = defaultLocale): string {
  if (a === 0) return ''
  const end = b === 0 ? Math.floor(now / 1000) : b
  const s = Math.max(end - a, 0)
  if (s < 60) return tr(locale, 'duration.seconds', { s })
  if (s < 3600) return tr(locale, 'duration.minutes', { m: Math.floor(s / 60), s: s % 60 })
  return tr(locale, 'duration.hours', { h: Math.floor(s / 3600), m: Math.floor((s % 3600) / 60) })
}

export function short(s: string): string {
  return s.length > 12 ? s.slice(0, 12) : s
}

export function shortDigest(d: string): string {
  const i = d.indexOf(':')
  return short(i >= 0 ? d.slice(i + 1) : d)
}

export function shortVersion(v: string): string {
  if (v.length > 12 && /^[0-9a-f]+$/.test(v)) return v.slice(0, 12)
  if (v.length > 24) return truncate(v, 24)
  return v
}

export function truncate(s: string, n: number): string {
  const chars = Array.from(s)
  return chars.length > n ? chars.slice(0, n - 1).join('') + '…' : s
}

export function size(n: number): string {
  if (n < 1024) return `${n} B`
  const units = 'KMGTP'
  let div = 1024
  let exp = 0
  for (let m = Math.floor(n / 1024); m >= 1024 && exp < units.length - 1; m = Math.floor(m / 1024)) {
    div *= 1024
    exp++
  }
  return `${(n / div).toFixed(1)} ${units.charAt(exp)}iB`
}

export type Tone = 'ok' | 'bad' | 'run' | 'wait' | 'muted'

export function labelVariant(t: Tone): 'success' | 'danger' | 'attention' | 'secondary' {
  switch (t) {
    case 'ok':
      return 'success'
    case 'bad':
      return 'danger'
    case 'run':
    case 'wait':
      return 'attention'
    case 'muted':
      return 'secondary'
    default: {
      const _exhaustive: never = t
      return _exhaustive
    }
  }
}

export function enumLabel(locale: Locale, group: string, value: string, emptyKey?: string): string {
  const key = `${group}.${value === '' && emptyKey ? emptyKey : value}`
  return isMsgKey(key) ? tr(locale, key) : value
}

export function stateTone(state: string): Tone {
  switch (state) {
    case 'succeeded':
    case 'success':
    case 'done':
      return 'ok'
    case 'failed':
    case 'timed_out':
    case 'failure':
    case 'dead':
    case 'revoked':
      return 'bad'
    case 'running':
    case 'active':
      return 'run'
    case 'pending':
    case 'queued':
    case 'waiting':
      return 'wait'
    default:
      return 'muted'
  }
}

export function runState(state: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'runState', state)
}

export function jobState(state: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'jobState', state)
}

export function jobStatesSummary(states: readonly string[], locale: Locale = defaultLocale): string {
  const counts = new Map<string, number>()
  for (const s of states) {
    const l = jobState(s, locale)
    counts.set(l, (counts.get(l) ?? 0) + 1)
  }
  const parts = Array.from(counts, ([l, n]) => tr(locale, 'jobSummary.part', { label: l, count: n }))
  return tr(locale, 'jobSummary.text', { count: states.length, parts: parts.join(tr(locale, 'list.separator')) })
}

export function outcome(o: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'outcome', o, 'running')
}

export function outcomeTone(o: string): Tone {
  switch (o) {
    case '':
      return 'run'
    case 'succeeded':
      return 'ok'
    case 'failed':
    case 'infra_error':
    case 'timed_out':
      return 'bad'
    default:
      return 'muted'
  }
}

export function eventLabel(event: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'event', event)
}

export function refName(ref: string): string {
  for (const p of ['refs/heads/', 'refs/tags/']) {
    if (ref.startsWith(p)) return ref.slice(p.length)
  }
  return ref
}

export function refKind(ref: string): 'branch' | 'tag' | null {
  if (ref.startsWith('refs/heads/')) return 'branch'
  if (ref.startsWith('refs/tags/')) return 'tag'
  return null
}

export function rerunLabel(n: number, locale: Locale = defaultLocale): string {
  return n === 0 ? tr(locale, 'rerun.first') : tr(locale, 'rerun.nth', { n })
}

export function releaseState(state: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'releaseState', state)
}

export function targetState(state: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'targetState', state)
}

export function targetTone(state: string): Tone {
  switch (state) {
    case 'committed':
      return 'ok'
    case 'failed':
      return 'bad'
    case 'staged':
      return 'wait'
    default:
      return 'muted'
  }
}

export function targetKind(kind: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'targetKind', kind)
}

export function outboxState(state: string, locale: Locale = defaultLocale): string {
  return enumLabel(locale, 'outboxState', state)
}

export const tokenActor = 'admin'

const githubLogin = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$/

export function avatarURL(login: string, px = 96): string | null {
  if (login === '' || login === tokenActor || login.endsWith('[bot]') || !githubLogin.test(login)) return null
  return `https://avatars.githubusercontent.com/${login}?s=${px}`
}

/** FNV-1a 哈希，与服务端保持一致。 */
export function avatarHue(login: string): number {
  let h = 0x811c9dc5
  for (const b of new TextEncoder().encode(login.toLowerCase())) {
    h ^= b
    h = Math.imul(h, 0x01000193) >>> 0
  }
  return h % 360
}
