import { formatClock } from './datetime'
import en from './locales/en.json'
import zh from './locales/zh-CN.json'
import type { Locale } from './locale-id'

// 界面文案词典与翻译规则见 docs/I18N.md。

export { defaultLocale, isLocale, localeNames, locales, type Locale } from './locale-id'

type PluralForms = Readonly<Partial<Record<Intl.LDMLPluralRule, string>> & { other: string }>
type Entry = string | PluralForms

export type MsgKey = keyof typeof zh

// 编译期保证中英文键集合完全一致；参数一致性由 messages.test.ts 检查。
const zhDict: Readonly<Record<keyof typeof en, Entry>> = zh
const enDict: Readonly<Record<MsgKey, Entry>> = en
const dictionaries: Readonly<Record<Locale, Readonly<Record<string, Entry | undefined>>>> = { 'zh-CN': zhDict, en: enDict }

export function isMsgKey(k: string): k is MsgKey {
  return Object.hasOwn(zh, k)
}

export function dictionary(locale: Locale): Readonly<Record<string, Entry | undefined>> {
  return dictionaries[locale]
}

export type ParamValue = string | number
export type Params = Readonly<Record<string, ParamValue>>

/** string 原样显示；MessageRef 按当前语言查词典。 */
export type Text = string | MessageRef

export interface MessageRef {
  readonly id: string
  readonly params?: Params
}

export function msg(id: MsgKey, params?: Params): MessageRef {
  return params ? { id, params } : { id }
}

const maxIDLength = 100
const maxParams = 16
const maxParamLength = 2000
const idPattern = /^[a-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)+$/

const invalidMessage: MessageRef = { id: 'message.invalid' }

/** 将服务端返回的文字转为 Text，不抛错：格式非法时回退兜底消息，非法参数丢弃。 */
export function parseText(v: unknown): Text {
  if (typeof v === 'string') return v
  if (typeof v !== 'object' || v === null || Array.isArray(v)) return invalidMessage
  const id: unknown = Reflect.get(v, 'id')
  if (typeof id !== 'string' || id.length > maxIDLength || !idPattern.test(id)) return invalidMessage
  const raw: unknown = Reflect.get(v, 'params')
  if (raw === undefined || raw === null) return { id }
  if (typeof raw !== 'object' || Array.isArray(raw)) return { id }
  const params: Record<string, ParamValue> = {}
  let n = 0
  for (const [k, p] of Object.entries(raw)) {
    if (++n > maxParams) break
    if ((typeof p === 'string' && p.length <= maxParamLength) || (typeof p === 'number' && Number.isFinite(p))) params[k] = p
  }
  return { id, params }
}

export function isEmpty(t: Text | null | undefined): t is '' | null | undefined {
  return t === null || t === undefined || t === ''
}

export const missingParam = '…'

const pluralRules = new Map<Locale, Intl.PluralRules>()
const numberFormats = new Map<Locale, Intl.NumberFormat>()

function plural(locale: Locale): Intl.PluralRules {
  let r = pluralRules.get(locale)
  if (!r) {
    r = new Intl.PluralRules(locale)
    pluralRules.set(locale, r)
  }
  return r
}

export function formatNumber(locale: Locale, n: number): string {
  let f = numberFormats.get(locale)
  if (!f) {
    f = new Intl.NumberFormat(locale)
    numberFormats.set(locale, f)
  }
  return f.format(n)
}

function template(locale: Locale, id: string, params: Params | undefined): string | undefined {
  const e = dictionaries[locale][id]
  if (e === undefined) return undefined
  if (typeof e === 'string') return e
  const count = params?.count
  if (typeof count !== 'number') return e.other
  return e[plural(locale).select(count)] ?? e.other
}

const placeholder = /\{(\w+)(?:,\s*(number|time|duration))?\}/g

export function formatSpan(locale: Locale, seconds: number): string {
  const s = Math.round(seconds)
  const [id, count] = s >= 60 && s % 60 === 0 ? ['span.minutes', s / 60] : ['span.seconds', s]
  const params = { count }
  return fill(locale, template(locale, id, params) ?? String(count), params)
}

function fill(locale: Locale, s: string, params: Params | undefined): string {
  return s.replace(placeholder, (_, name: string, kind: string | undefined) => {
    const v = params?.[name]
    if (v === undefined) return missingParam
    switch (kind) {
      case 'number':
        return typeof v === 'number' ? formatNumber(locale, v) : missingParam
      case 'time':
        return typeof v === 'number' ? formatClock(locale, new Date(v * 1000)) : missingParam
      case 'duration':
        return typeof v === 'number' && Number.isFinite(v) ? formatSpan(locale, v) : missingParam
      default:
        return String(v)
    }
  })
}

export type Segment = { tag: null; text: string } | { tag: string; text: string }

const tagPattern = /<([a-z]+)>(.*?)<\/\1>/gs

/** 先按模板切分标签再代入参数，防止参数中的 < > 被解析为标签。 */
export function segments(locale: Locale, text: Text): Segment[] {
  if (typeof text === 'string') return [{ tag: null, text }]
  let params = text.params
  let s = template(locale, text.id, params)
  if (s === undefined) {
    params = { id: text.id }
    s = template(locale, 'message.unknown', params) ?? text.id
  }
  const out: Segment[] = []
  let last = 0
  for (const m of s.matchAll(tagPattern)) {
    if (m.index > last) out.push({ tag: null, text: fill(locale, s.slice(last, m.index), params) })
    out.push({ tag: m[1] ?? '', text: fill(locale, m[2] ?? '', params) })
    last = m.index + m[0].length
  }
  if (last < s.length) out.push({ tag: null, text: fill(locale, s.slice(last), params) })
  return out
}

export function translate(locale: Locale, text: Text): string {
  return segments(locale, text)
    .map((s) => s.text)
    .join('')
}

export function placeholders(entry: Entry): Map<string, string> {
  const out = new Map<string, string>()
  const forms: string[] = typeof entry === 'string' ? [entry] : Object.values(entry)
  for (const f of forms) {
    for (const m of f.matchAll(placeholder)) out.set(m[1] ?? '', m[2] ?? '')
  }
  return out
}
