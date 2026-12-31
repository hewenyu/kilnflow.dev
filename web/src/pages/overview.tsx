import { CheckCircleFillIcon, CheckCircleIcon, CircleIcon, PersonIcon, PlayIcon } from '@primer/octicons-react'
import { CounterLabel, LinkButton, ProgressBar } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { PageHeader } from '../components/PageHeader'
import { RunRow } from '../components/RunRow'
import { runnerCountsSchema, runnerViewSchema, type RunnerCounts, type RunnerView } from '../components/RunnerSchema'
import { RunnerIcon } from '../components/RunnerStatus'
import { SubTabs, type SubTabItem } from '../components/SubTabs'
import { Ago } from '../components/Time'
import { Msg, Trans, useT } from '../i18n/locale'
import type { MsgKey, Params } from '../i18n/messages'
import { list, textSchema } from '../lib/envelope'
import { runViewSchema, type RunView } from '../lib/schemas'
import { useSessionState } from '../lib/sessionState'
import css from './overview.module.css'

const OVERVIEW_STORAGE_KEY = 'kiln.overview.ui.v1'
type OverviewTab = 'failures' | 'mine'

function parseOverviewTab(raw: unknown): OverviewTab | null {
  if (raw === 'failures' || raw === 'mine') return raw
  return null
}

const statsSchema = z.object({
  Total: z.number(),
  Succeeded: z.number(),
  Failed: z.number(),
  Cancelled: z.number(),
  Active: z.number(),
  Rate: z.string(),
})
type Stats = z.infer<typeof statsSchema>

const setupSchema = z.object({
  Key: z.string(),
  Title: textSchema,
  Text: textSchema,
  URL: z.string(),
  Action: textSchema,
  Done: z.boolean(),
})
type SetupItem = z.infer<typeof setupSchema>

const schema = z.object({
  Me: z.string(),
  Running: list(runViewSchema),
  Queued: list(runViewSchema),
  Failures: list(runViewSchema),
  Mine: list(runViewSchema),
  Stats: statsSchema,
  Runners: list(runnerViewSchema),
  RunnerCounts: runnerCountsSchema,
  MoreRunners: z.number(),
  Setup: list(setupSchema),
  SetupDone: z.number(),
  OutboxDead: z.number().optional().default(0),
  MineURL: z.string(),
})
type Data = z.infer<typeof schema>

const segments = [
  { key: 'Succeeded', label: 'overview.statSucceeded', state: 'succeeded', bg: 'success' },
  { key: 'Failed', label: 'overview.statFailed', state: 'failed', bg: 'danger' },
  { key: 'Cancelled', label: 'overview.statCancelled', state: 'cancelled', bg: 'neutral' },
  { key: 'Active', label: 'overview.statActive', state: 'active', bg: 'attention' },
] as const satisfies readonly { key: keyof Stats; label: MsgKey; state: string; bg: string }[]

function runnerPriority(r: RunnerView): number {
  if (r.Revoked) return 4
  if (!r.Online) return 0
  if (r.Drain) return 1
  if (r.Jobs.length > 0) return 2
  return 3
}

export function sortRunnersForOverview(runners: readonly RunnerView[]): RunnerView[] {
  return [...runners].sort(
    (a, b) => runnerPriority(a) - runnerPriority(b) || b.Jobs.length - a.Jobs.length || a.Name.localeCompare(b.Name),
  )
}

function DayProgressBar({ s, compact = false }: { s: Stats; compact?: boolean }) {
  const t = useT()
  if (s.Total <= 0) return null
  return (
    <ProgressBar
      barSize={compact ? 'small' : 'default'}
      className={compact ? css.kpiBar : css.bar}
      aria-label={t('overview.dayBar', {
        succeeded: s.Succeeded,
        failed: s.Failed,
        cancelled: s.Cancelled,
        active: s.Active,
      })}
    >
      {segments
        .filter((g) => s[g.key] > 0)
        .map((g) => (
          <ProgressBar.Item
            key={g.key}
            progress={(s[g.key] * 100) / s.Total}
            bg={`${g.bg}.emphasis`}
            aria-label={t('overview.statItem', { label: t(g.label), count: s[g.key] })}
          />
        ))}
    </ProgressBar>
  )
}

function Setup({ items, done }: { items: SetupItem[]; done: number }) {
  const t = useT()
  const progress = t('overview.setupProgress', { done, total: items.length })
  return (
    <Box as="section" aria-labelledby="ov-setup-h">
      <BoxHeader title={t('overview.setupTitle')} id="ov-setup-h">
        <span className={css.muted}>{progress}</span>
      </BoxHeader>
      <ProgressBar progress={(done * 100) / items.length} barSize="small" aria-label={progress} className={css.setupBar} />
      <ol className={css.steps}>
        {items.map((it) => (
          <li key={it.Key} className={it.Done ? css.stepDone : undefined}>
            {it.Done ? (
              <CheckCircleFillIcon className={css.okIcon} aria-label={t('overview.stepDone')} />
            ) : (
              <CircleIcon className={css.todoIcon} aria-label={t('overview.stepTodo')} />
            )}
            <div className={css.stepText}>
              <b>
                <Msg text={it.Title} />
              </b>
              {!it.Done && (
                <p>
                  <Msg text={it.Text} />
                </p>
              )}
            </div>
            {!it.Done && (
              <LinkButton size="small" href={it.URL}>
                <Msg text={it.Action} />
              </LinkButton>
            )}
          </li>
        ))}
      </ol>
    </Box>
  )
}

function RunnerAttentionBanner({
  counts: c,
  queued,
  hasSetup,
  admin,
}: {
  counts: RunnerCounts
  queued: number
  hasSetup: boolean
  admin: boolean
}) {
  const t = useT()
  const activeRunners = Math.max(c.Total - c.Revoked, 0)

  if (c.Accepting === 0 && (activeRunners > 0 || queued > 0 || !hasSetup)) {
    const tone = queued > 0 ? 'critical' : 'warning'
    const action =
      activeRunners === 0 && admin ? (
        <LinkButton size="small" href="/runners/new">
          {t('overview.registerRunner')}
        </LinkButton>
      ) : (
        <LinkButton size="small" href="/runners">
          {t('overview.viewRunners')}
        </LinkButton>
      )
    return (
      <Callout tone={tone} title={t('overview.runnerAlertNoAcceptTitle')} action={action}>
        {activeRunners === 0
          ? t('overview.runnerAlertNoneText')
          : t('overview.runnerAlertNoAcceptText', { offline: c.Offline, paused: c.Paused })}
      </Callout>
    )
  }

  if (c.Offline > 0) {
    return (
      <Callout
        tone="warning"
        title={t('overview.runnerAlertOfflineTitle', { count: c.Offline })}
        action={
          <LinkButton size="small" href="/runners?state=offline">
            {t('overview.viewRunners')}
          </LinkButton>
        }
      >
        {t('overview.runnerAlertOfflineText', { count: c.Accepting })}
      </Callout>
    )
  }

  return null
}

function ActiveSection({ runs }: { runs: readonly RunView[] }) {
  const t = useT()
  return (
    <Box as="section" aria-labelledby="ov-active-h">
      <BoxHeader
        id="ov-active-h"
        title={
          <span className={css.headerWithCount}>
            <span>{t('overview.active')}</span>
            {runs.length > 0 && <CounterLabel>{runs.length}</CounterLabel>}
          </span>
        }
      >
        <a href="/runs?state=active" className={css.more}>
          {t('overview.viewAll')}
        </a>
      </BoxHeader>
      {runs.length > 0 ? (
        <div role="list" aria-label={t('overview.active')}>
          {runs.map((r) => (
            <RunRow key={r.ID} run={r} />
          ))}
        </div>
      ) : (
        <BoxRow className={css.quietRow}>
          <CheckCircleIcon size={16} className={css.quietIcon} aria-hidden />
          <span className={css.quietText}>
            <strong>{t('overview.activeEmpty')}</strong>
            <span className={css.quietSep} aria-hidden>
              ·
            </span>
            <span>{t('overview.activeEmptyText')}</span>
          </span>
        </BoxRow>
      )}
    </Box>
  )
}

function RecentRunsBox({
  me,
  mineURL,
  failures,
  mine,
  rawMineCount,
  tab,
  onTabChange,
}: {
  me: string
  mineURL: string
  failures: readonly RunView[]
  mine: readonly RunView[]
  rawMineCount: number
  tab: OverviewTab
  onTabChange: (tab: OverviewTab) => void
}) {
  const t = useT()

  if (!me) {
    return (
      <Box as="section" aria-labelledby="ov-failed-h">
        <BoxHeader
          id="ov-failed-h"
          title={
            <span className={css.headerWithCount}>
              <span>{t('overview.failures')}</span>
              {failures.length > 0 && <CounterLabel>{failures.length}</CounterLabel>}
            </span>
          }
        >
          <a href="/runs?state=failed" className={css.more}>
            {t('overview.failuresAll')}
          </a>
        </BoxHeader>
        {failures.length > 0 ? (
          <div role="list" aria-label={t('overview.failures')}>
            {failures.map((r) => (
              <RunRow key={r.ID} run={r} />
            ))}
          </div>
        ) : (
          <BoxRow className={css.quietRow}>
            <CheckCircleIcon size={16} className={css.okIcon} aria-hidden />
            <span className={css.quietText}>{t('overview.failuresEmpty')}</span>
          </BoxRow>
        )}
      </Box>
    )
  }

  const tabs: SubTabItem<OverviewTab>[] = [
    {
      id: 'failures',
      label: t('overview.failures'),
      count: failures.length,
      alertTone: failures.length > 0 ? 'danger' : undefined,
    },
    {
      id: 'mine',
      label: t('overview.mineTab'),
      count: mine.length,
    },
  ]

  const trailing =
    tab === 'failures' ? (
      <a href="/runs?state=failed" className={css.more}>
        {t('overview.failuresAll')}
      </a>
    ) : (
      <a href={mineURL} className={css.more}>
        {t('overview.mineAll')}
      </a>
    )

  return (
    <Box as="section" aria-label={t('overview.runsTabsLabel')}>
      <div className={css.tabBoxHead}>
        <SubTabs
          tabs={tabs}
          active={tab}
          onChange={onTabChange}
          label={t('overview.runsTabsLabel')}
          trailing={trailing}
          idPrefix="ov-runs"
        />
      </div>
      {tab === 'failures' ? (
        <div id="ov-runs-panel-failures" role="tabpanel" aria-labelledby="ov-runs-tab-failures">
          {failures.length > 0 ? (
            <div role="list" aria-label={t('overview.failures')}>
              {failures.map((r) => (
                <RunRow key={r.ID} run={r} />
              ))}
            </div>
          ) : (
            <BoxRow className={css.quietRow}>
              <CheckCircleIcon size={16} className={css.okIcon} aria-hidden />
              <span className={css.quietText}>{t('overview.failuresEmpty')}</span>
            </BoxRow>
          )}
        </div>
      ) : (
        <div id="ov-runs-panel-mine" role="tabpanel" aria-labelledby="ov-runs-tab-mine">
          {mine.length > 0 ? (
            <div role="list" aria-label={t('overview.mineTab')}>
              {mine.map((r) => (
                <RunRow key={r.ID} run={r} />
              ))}
            </div>
          ) : rawMineCount > 0 ? (
            <BoxRow className={css.quietRow}>
              <PersonIcon size={16} className={css.quietIcon} aria-hidden />
              <span className={css.quietText}>{t('overview.mineAllActive')}</span>
            </BoxRow>
          ) : (
            <BoxRow className={css.quietRow}>
              <PersonIcon size={16} className={css.quietIcon} aria-hidden />
              <span className={css.quietText}>
                <strong>{t('overview.mineEmpty')}</strong>
                <span className={css.quietSep} aria-hidden>
                  ·
                </span>
                <span>{t('overview.mineEmptyText')}</span>
              </span>
            </BoxRow>
          )}
        </div>
      )}
    </Box>
  )
}

function Day({ s }: { s: Stats }) {
  const t = useT()
  return (
    <section className={css.side} aria-labelledby="ov-day-h">
      <h2 id="ov-day-h" className={css.sideTitle}>
        {t('overview.day')}
      </h2>
      {s.Total > 0 ? (
        <>
          <p className={css.rate}>
            <Trans
              id="overview.rate"
              params={{ rate: s.Rate || '—', count: s.Total }}
              tags={{ b: (c) => <b className="num">{c}</b>, num: (c) => <span className="num">{c}</span> }}
            />
          </p>
          <DayProgressBar s={s} />
          <ul className={css.legend}>
            {segments.map((g) => (
              <li key={g.key}>
                <a href={`/runs?state=${g.state}`}>
                  <span className={css.dot} style={{ backgroundColor: `var(--bgColor-${g.bg}-emphasis)` }} aria-hidden />
                  <span className={css.legendLabel}>{t(g.label)}</span> <span className="num">{s[g.key]}</span>
                </a>
              </li>
            ))}
          </ul>
        </>
      ) : (
        <p className={css.muted}>{t('overview.dayEmpty')}</p>
      )}
    </section>
  )
}

function RunnerLine({ runner: r }: { runner: RunnerView }) {
  const t = useT()
  if (!r.Online) {
    if (!r.LastSeen) return <>{t('overview.runnerOffline')}</>
    return <Trans id="overview.runnerOfflineSeen" tags={{ ago: () => <Ago t={r.LastSeen} /> }} />
  }
  if (r.Jobs.length > 0) {
    return r.Jobs.map((j, i) => (
      <span key={j.JobID}>
        {i > 0 && t('list.enum')}
        <a href={`/jobs/${j.JobID}`}>{t('overview.runnerJob', { repo: j.Repo, name: j.Name })}</a>
      </span>
    ))
  }
  return <>{r.Drain ? t('overview.runnerPaused') : t('overview.runnerIdle')}</>
}

function countsText(
  t: (id: MsgKey, params?: Params) => string,
  online: number,
  offline: number,
  tasks: number,
  tasksKey: MsgKey,
): string {
  return [
    t('overview.countOnline', { count: online }),
    offline > 0 && t('overview.countOffline', { count: offline }),
    tasks > 0 && t(tasksKey, { count: tasks }),
  ]
    .filter(Boolean)
    .join(t('list.separator'))
}

function Runners({
  runners,
  counts: c,
  more,
  admin,
}: {
  runners: readonly RunnerView[]
  counts: RunnerCounts
  more: number
  admin: boolean
}) {
  const t = useT()
  const sorted = sortRunnersForOverview(runners)
  return (
    <section className={css.side} aria-labelledby="ov-runners-h">
      <h2 id="ov-runners-h" className={css.sideTitle}>
        <a href="/runners">{t('nav.runners')}</a>
        <span className={css.sideCount}>{countsText(t, c.Online, c.Offline, c.Jobs, 'overview.countJobs')}</span>
      </h2>
      {sorted.length > 0 ? (
        <ul className={css.runners}>
          {sorted.map((r) => (
            <li key={r.ID}>
              <span className={css.runnerIcon}>
                <RunnerIcon runner={r} running={r.Jobs.length} />
              </span>
              <div className={css.runnerText}>
                <a href={r.URL || `/runners/detail/${encodeURIComponent(r.Name)}`} className={css.runnerName}>
                  {r.Name}
                </a>{' '}
                <span className={css.muted}>{r.Pool}</span>
                <p>
                  <RunnerLine runner={r} />
                </p>
              </div>
            </li>
          ))}
          {more > 0 && (
            <li>
              <a href="/runners">{t('overview.moreRunners', { count: more })}</a>
            </li>
          )}
        </ul>
      ) : (
        <p className={css.muted}>
          {admin ? (
            <Trans id="overview.noRunnersAdmin" tags={{ link: (x) => <a href="/runners/new">{x}</a> }} />
          ) : (
            t('overview.noRunners')
          )}
        </p>
      )}
    </section>
  )
}

function lead(t: (id: MsgKey, params?: Params) => string, data: Data): string {
  const running = data.Running.length
  const queued = data.Queued.length
  const s =
    running + queued === 0
      ? t('overview.leadIdle')
      : queued > 0
        ? t('overview.leadQueued', { count: running, queued })
        : t('overview.leadRunning', { count: running })
  return data.Me ? t('overview.greeting', { login: data.Me, lead: s }) : s
}

function Overview({ data, env }: PageProps<Data>) {
  useLive(true)
  const t = useT()
  const admin = env.Session?.Admin ?? false
  const [savedTab, setSavedTab] = useSessionState<OverviewTab | null>(OVERVIEW_STORAGE_KEY, null, parseOverviewTab)

  const active = [...data.Running, ...data.Queued]
  const activeIds = new Set(active.map((r) => r.ID))
  const dedupedMine = data.Mine.filter((r) => !activeIds.has(r.ID))

  const defaultTab: OverviewTab = data.Failures.length > 0 || !data.Me ? 'failures' : 'mine'
  const effectiveTab: OverviewTab = data.Me ? (savedTab ?? defaultTab) : 'failures'

  const s = data.Stats
  const c = data.RunnerCounts
  const activeRunnerTotal = Math.max(c.Total - c.Revoked, c.Online)

  const kpiItems: KpiItem[] = [
    {
      key: 'active',
      label: t('overview.kpiActive'),
      value: active.length,
      tone: active.length > 0 ? 'accent' : 'default',
      sub:
        active.length > 0
          ? t('overview.kpiActiveSub', { running: data.Running.length, queued: data.Queued.length })
          : t('overview.kpiActiveIdle'),
      href: '/runs?state=active',
    },
    {
      key: 'rate',
      label: t('overview.kpiSuccessRate'),
      value: s.Rate || '—',
      tone:
        s.Total === 0
          ? 'default'
          : s.Failed === 0 && s.Succeeded > 0
            ? 'ok'
            : s.Succeeded === 0 && s.Failed > 0
              ? 'danger'
              : 'default',
      progress: s.Total > 0 ? <DayProgressBar s={s} compact /> : undefined,
      sub: s.Total > 0 ? t('overview.kpiRateSub', { count: s.Total }) : t('overview.dayEmpty'),
      href: '/runs',
    },
    {
      key: 'failures',
      label: t('overview.kpiFailures'),
      value: s.Failed,
      tone: s.Failed > 0 ? 'danger' : data.Failures.length > 0 ? 'default' : 'ok',
      icon: s.Failed === 0 && data.Failures.length === 0 ? <CheckCircleFillIcon size={16} aria-hidden /> : undefined,
      sub:
        data.Failures.length > 0
          ? t('overview.kpiFailuresRecent', { count: data.Failures.length })
          : s.Failed > 0
            ? t('overview.failuresAll')
            : t('overview.failuresEmpty'),
      href: '/runs?state=failed',
    },
    {
      key: 'runners',
      label: t('overview.kpiRunners'),
      value: activeRunnerTotal > 0 ? t('overview.kpiRunnersValue', { online: c.Online, total: activeRunnerTotal }) : '0',
      tone:
        activeRunnerTotal === 0
          ? 'default'
          : c.Accepting === 0
            ? 'danger'
            : c.Offline > 0
              ? 'warn'
              : 'ok',
      sub:
        activeRunnerTotal > 0
          ? t('overview.kpiRunnersSub', { accepting: c.Accepting, count: c.Jobs })
          : t('overview.kpiRunnersNone'),
      href: '/runners',
    },
  ]

  return (
    <div className={css.page}>
      <PageHeader
        title={t('nav.overview')}
        description={lead(t, data)}
        actions={
          <>
            <LinkButton href="/runs">{t('overview.allRuns')}</LinkButton>
            <LinkButton href="/runs/new" variant="primary" leadingVisual={PlayIcon}>
              {t('runNew.pageTitle')}
            </LinkButton>
          </>
        }
      />

      {admin && data.OutboxDead > 0 && (
        <Callout
          tone="critical"
          title={t('overview.outboxDeadTitle', { count: data.OutboxDead })}
          action={
            <LinkButton size="small" href="/settings/ops">
              {t('overview.outboxDeadAction')}
            </LinkButton>
          }
        >
          {t('overview.outboxDeadText')}
        </Callout>
      )}

      {data.Setup.length > 0 && <Setup items={data.Setup} done={data.SetupDone} />}

      <RunnerAttentionBanner
        counts={data.RunnerCounts}
        queued={data.Queued.length}
        hasSetup={data.Setup.length > 0}
        admin={admin}
      />

      <KpiDeck items={kpiItems} label={t('overview.kpiLabel')} columns={4} />

      <div className={css.grid}>
        <div className={css.main}>
          <ActiveSection runs={active} />
          <RecentRunsBox
            me={data.Me}
            mineURL={data.MineURL}
            failures={data.Failures}
            mine={dedupedMine}
            rawMineCount={data.Mine.length}
            tab={effectiveTab}
            onTabChange={setSavedTab}
          />
        </div>
        <aside className={css.aside} aria-label={t('overview.aside')}>
          <Day s={data.Stats} />
          <Runners runners={data.Runners} counts={data.RunnerCounts} more={data.MoreRunners} admin={admin} />
        </aside>
      </div>
    </div>
  )
}

export default definePage(schema, Overview)
