import { FilterIcon, HistoryIcon, SearchIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, CounterLabel, Label, LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Avatar } from '../components/Avatar'
import { Box, BoxRow } from '../components/Box'
import { CodeSnippet } from '../components/CodeSnippet'
import { DisclosurePanel, type DisclosureFact } from '../components/CollapsibleGroup'
import { CopyButton } from '../components/CopyButton'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar } from '../components/FilterToolbar'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Ago } from '../components/Time'
import { Msg, useLocale, useT, useText } from '../i18n/locale'
import { list, textSchema } from '../lib/envelope'
import { clock } from '../lib/format'
import { useSessionState } from '../lib/sessionState'
import {
  ACTIVITY_STORAGE_KEY,
  categoryLabelKey,
  categoryVariant,
  classifyActivityAction,
  defaultActivityUIState,
  detailEntries,
  groupEntriesByDay,
  parseActivityUIState,
  type ActivityCategoryBucket,
} from './settings/activity_model'
import css from './settings_activity.module.css'

// 活动：按日历日分组的分类审计时间线，支持服务端按操作者筛选、客户端分类/关键词筛选与 Detail 披露。

const entrySchema = z.object({
  ID: z.number(),
  Actor: z.string(),
  Action: z.string(),
  Detail: z.record(z.string(), z.unknown()).nullable(),
  At: z.string(),
  /** 说明（不含操作者）和相关页面的地址（没有时为空）。 */
  Text: textSchema,
  Link: z.string(),
})

const schema = z.object({
  Section: z.string(),
  /** 按操作者筛选的条件（为空表示全部）。 */
  Actor: z.string(),
  Actors: list(z.string()),
  Entries: list(entrySchema),
  /** 下一页（更早）的地址；回到最新一页的地址（在第一页时为空）。 */
  OlderURL: z.string(),
  LatestURL: z.string(),
})
type Data = z.infer<typeof schema>

const actorURL = (a: string) => (a ? `/settings/activity?actor=${encodeURIComponent(a)}` : '/settings/activity')

function Activity({ data }: PageProps<Data>) {
  const t = useT()
  const text = useText()
  const { locale } = useLocale()
  const [ui, setUI] = useSessionState(ACTIVITY_STORAGE_KEY, defaultActivityUIState(), parseActivityUIState)

  const counts: Record<ActivityCategoryBucket, number> = {
    config: 0,
    runner: 0,
    run: 0,
    auth: 0,
    other: 0,
  }
  for (const e of data.Entries) {
    counts[classifyActivityAction(e.Action)]++
  }

  const normalizedQuery = ui.query.trim().toLowerCase()
  const filtered = data.Entries.filter((e) => {
    if (ui.category !== 'all' && classifyActivityAction(e.Action) !== ui.category) return false
    if (!normalizedQuery) return true
    const detailText = detailEntries(e.Detail)
      .map(([k, v]) => `${k} ${v}`)
      .join(' ')
    return [e.Actor, e.Action, text(e.Text), detailText, `#${e.ID}`].some((part) =>
      part.toLowerCase().includes(normalizedQuery),
    )
  })

  const hasClientFilters = ui.category !== 'all' || normalizedQuery !== ''
  const clearClientFilters = () => setUI(defaultActivityUIState())
  const dayGroups = groupEntriesByDay(filtered, locale, t)

  return (
    <SettingsLayout section={data.Section}>
      <Subhead
        description={t('activityPage.description')}
        actions={
          <span className={css.summaryMeta}>
            {data.Actor && <Label variant="accent">{t('activityPage.actor', { actor: data.Actor })}</Label>}
            <span className="num">
              {hasClientFilters
                ? t('activityPage.filteredCount', { shown: filtered.length, total: data.Entries.length })
                : t('activityPage.pageCount', { count: data.Entries.length })}
            </span>
          </span>
        }
      >
        {t('settingsNav.activity')}
      </Subhead>

      <div className={css.stack}>
        <FilterToolbar
          label={t('activityPage.filterLabel')}
          search={
            data.Entries.length > 0
              ? {
                  value: ui.query,
                  onChange: (value) => setUI((prev) => ({ ...prev, query: value })),
                  placeholder: t('activityPage.searchPlaceholder'),
                }
              : undefined
          }
          pills={
            data.Entries.length > 0
              ? [
                  { value: 'all', label: t('activityPage.all'), count: data.Entries.length },
                  { value: 'config', label: t('activityPage.catConfig'), count: counts.config, tone: 'accent' },
                  { value: 'runner', label: t('activityPage.catRunner'), count: counts.runner },
                  { value: 'run', label: t('activityPage.catRun'), count: counts.run, tone: 'ok' },
                  { value: 'auth', label: t('activityPage.catAuth'), count: counts.auth, tone: 'warn' },
                  { value: 'other', label: t('activityPage.catOther'), count: counts.other },
                ]
              : undefined
          }
          pillsLabel={t('activityPage.filterCategoryLabel')}
          activePill={ui.category}
          onPillChange={(category) => setUI((prev) => ({ ...prev, category }))}
          hasActiveFilters={data.Entries.length > 0 && hasClientFilters && !data.Actor}
          onClear={clearClientFilters}
        >
          <ActionMenu>
            <ActionMenu.Button size="small" leadingVisual={FilterIcon}>
              {t('activityPage.actor', { actor: data.Actor || t('activityPage.all') })}
            </ActionMenu.Button>
            <ActionMenu.Overlay width="small">
              <ActionList selectionVariant="single" aria-label={t('activityPage.actorList')}>
                <ActionList.LinkItem href={actorURL('')} active={data.Actor === ''} aria-checked={data.Actor === ''}>
                  {t('activityPage.all')}
                </ActionList.LinkItem>
                {data.Actors.map((a) => (
                  <ActionList.LinkItem key={a} href={actorURL(a)} active={a === data.Actor} aria-checked={a === data.Actor}>
                    {a}
                  </ActionList.LinkItem>
                ))}
              </ActionList>
            </ActionMenu.Overlay>
          </ActionMenu>
          {data.Actor && (
            <LinkButton size="small" variant="invisible" href="/settings/activity" onClick={clearClientFilters}>
              {t('activityPage.clear')}
            </LinkButton>
          )}
        </FilterToolbar>

        <Box as="section" aria-label={t('activityPage.listLabel')}>
          {data.Entries.length === 0 ? (
            <EmptyState icon={HistoryIcon} title={t('activityPage.emptyTitle')}>
              {data.Actor ? t('activityPage.emptyActor', { actor: data.Actor }) : t('activityPage.emptyAll')}
            </EmptyState>
          ) : filtered.length === 0 ? (
            <EmptyState
              icon={SearchIcon}
              title={t('activityPage.noMatchTitle')}
              secondary={{ label: t('ui.clearFilters'), onClick: clearClientFilters }}
            >
              {t('activityPage.noMatchText')}
            </EmptyState>
          ) : (
            dayGroups.map((group) => (
              <div key={group.key} className={css.dayGroup}>
                <div className={css.dayHeader}>
                  <span>{group.label}</span>
                  <CounterLabel>{group.entries.length}</CounterLabel>
                </div>
                <ul className={css.list} aria-label={group.label}>
                  {group.entries.map((e) => {
                    const cat = classifyActivityAction(e.Action)
                    const details = detailEntries(e.Detail)
                    const facts: DisclosureFact[] = [
                      {
                        label: t('activityPage.detailAction'),
                        value: (
                          <span className={css.copyInline}>
                            <code className="mono">{e.Action}</code>
                            <CopyButton value={e.Action} label={t('activityPage.copyAction')} />
                          </span>
                        ),
                      },
                      { label: 'ID', value: `#${e.ID}`, mono: true },
                      { label: t('activityPage.detailAt'), value: clock(e.At, locale) || '—' },
                      ...details.map(([k, v]) => ({ label: k, value: v, mono: true })),
                    ]
                    return (
                      <BoxRow as="li" key={e.ID} className={css.entry}>
                        <div className={css.entryTop}>
                          <div className={css.entryMain}>
                            <Avatar login={e.Actor} size={20} />
                            <Label variant={categoryVariant(cat)}>{t(categoryLabelKey(cat))}</Label>
                            <div className={css.entryText}>
                              <b>{e.Actor}</b>{' '}
                              {e.Link ? (
                                <a href={e.Link}>
                                  <Msg text={e.Text} />
                                </a>
                              ) : (
                                <Msg text={e.Text} />
                              )}
                            </div>
                          </div>
                          <span className={css.entryAt}>
                            <Ago t={e.At} />
                          </span>
                        </div>
                        {details.length > 0 && (
                          <DisclosurePanel
                            className={css.disclosure}
                            label={t('activityPage.detailToggle')}
                            openLabel={t('activityPage.detailHide')}
                            items={facts}
                          >
                            <CodeSnippet
                              code={JSON.stringify(e.Detail, null, 2)}
                              copyLabel={t('activityPage.copyDetail')}
                              className={css.detailJson}
                            />
                          </DisclosurePanel>
                        )}
                      </BoxRow>
                    )
                  })}
                </ul>
              </div>
            ))
          )}
        </Box>

        {(data.OlderURL || data.LatestURL) && (
          <nav className={css.pager} aria-label={t('pager.label')}>
            {data.LatestURL && <LinkButton href={data.LatestURL}>{t('activityPage.latest')}</LinkButton>}
            {data.OlderURL && (
              <LinkButton href={data.OlderURL} rel="next">
                {t('activityPage.older')}
              </LinkButton>
            )}
          </nav>
        )}
      </div>
    </SettingsLayout>
  )
}

export default definePage(schema, Activity)
