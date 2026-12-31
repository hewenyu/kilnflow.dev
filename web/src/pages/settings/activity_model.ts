import type { Locale } from '../../i18n/locale-id'
import type { MsgKey, Params, Text } from '../../i18n/messages'
import { toDate } from '../../lib/format'

export type ActivityCategory = 'all' | 'config' | 'runner' | 'run' | 'auth' | 'other'
export type ActivityCategoryBucket = Exclude<ActivityCategory, 'all'>

export interface ActivityUIState {
  category: ActivityCategory
  query: string
}

export interface ActivityEntry {
  ID: number
  Actor: string
  Action: string
  Detail: Record<string, unknown> | null
  At: string
  Text: Text
  Link: string
}

export const ACTIVITY_STORAGE_KEY = 'kiln.settings.activity.ui.v1'

export function defaultActivityUIState(): ActivityUIState {
  return { category: 'all', query: '' }
}

function isActivityCategory(v: unknown): v is ActivityCategory {
  return v === 'all' || v === 'config' || v === 'runner' || v === 'run' || v === 'auth' || v === 'other'
}

export function parseActivityUIState(raw: unknown): ActivityUIState | null {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return null
  const rec: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(raw)) rec[k] = v
  const category = isActivityCategory(rec.category) ? rec.category : 'all'
  const query = typeof rec.query === 'string' ? rec.query : ''
  return { category, query }
}

export function classifyActivityAction(action: string): ActivityCategoryBucket {
  if (action.startsWith('config.')) return 'config'
  if (action.startsWith('runner.')) return 'runner'
  if (action.startsWith('run.')) return 'run'
  if (action === 'login' || action.startsWith('admin.')) return 'auth'
  return 'other'
}

export function categoryLabelKey(cat: ActivityCategoryBucket): MsgKey {
  switch (cat) {
    case 'config':
      return 'activityPage.catConfig'
    case 'runner':
      return 'activityPage.catRunner'
    case 'run':
      return 'activityPage.catRun'
    case 'auth':
      return 'activityPage.catAuth'
    case 'other':
      return 'activityPage.catOther'
    default: {
      const _exhaustive: never = cat
      return _exhaustive
    }
  }
}

export function categoryVariant(cat: ActivityCategoryBucket): 'accent' | 'done' | 'success' | 'attention' | 'secondary' {
  switch (cat) {
    case 'config':
      return 'accent'
    case 'runner':
      return 'done'
    case 'run':
      return 'success'
    case 'auth':
      return 'attention'
    case 'other':
      return 'secondary'
    default: {
      const _exhaustive: never = cat
      return _exhaustive
    }
  }
}

export function formatDetailValue(v: unknown): string {
  if (v === null || v === undefined) return '—'
  if (typeof v === 'string') return v
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  try {
    return JSON.stringify(v)
  } catch {
    return ''
  }
}

export function detailEntries(detail: Record<string, unknown> | null): [string, string][] {
  if (!detail) return []
  return Object.entries(detail).map(([k, v]) => [k, formatDetailValue(v)])
}

const dateFormats = new Map<Locale, Intl.DateTimeFormat>()

function formatLocalDate(locale: Locale, d: Date): string {
  let f = dateFormats.get(locale)
  if (!f) {
    f =
      locale === 'en'
        ? new Intl.DateTimeFormat('en', { year: 'numeric', month: 'short', day: 'numeric' })
        : new Intl.DateTimeFormat(locale, { year: 'numeric', month: '2-digit', day: '2-digit' })
    dateFormats.set(locale, f)
  }
  if (locale === 'en') return f.format(d)
  const parts = f.formatToParts(d)
  const part = (type: Intl.DateTimeFormatPartTypes) => parts.find((p) => p.type === type)?.value ?? ''
  return `${part('year')}-${part('month')}-${part('day')}`
}

function localDayKey(d: Date): string {
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

export interface ActivityDayGroup {
  key: string
  label: string
  entries: ActivityEntry[]
}

export function groupEntriesByDay(
  entries: readonly ActivityEntry[],
  locale: Locale,
  t: (id: MsgKey, params?: Params) => string,
  now: Date = new Date(),
): ActivityDayGroup[] {
  const todayKey = localDayKey(now)
  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1)
  const yesterdayKey = localDayKey(yesterday)

  const groups: ActivityDayGroup[] = []
  const byKey = new Map<string, ActivityDayGroup>()

  for (const entry of entries) {
    const d = toDate(entry.At)
    const key = d ? localDayKey(d) : 'unknown'
    let group = byKey.get(key)
    if (!group) {
      const label = !d
        ? t('activityPage.dayUnknown')
        : key === todayKey
          ? t('activityPage.dayToday')
          : key === yesterdayKey
            ? t('activityPage.dayYesterday')
            : formatLocalDate(locale, d)
      group = { key, label, entries: [] }
      byKey.set(key, group)
      groups.push(group)
    }
    group.entries.push(entry)
  }

  return groups
}
