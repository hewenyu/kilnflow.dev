import { CalendarIcon, StopwatchIcon } from '@primer/octicons-react'
import { Label } from '@primer/react'
import { useLocale, useT } from '../i18n/locale'
import type { Locale } from '../i18n/messages'
import { eventLabel, jobStatesSummary, refKind, refName, rerunLabel, runState, short, stateTone } from '../lib/format'
import { runTitle, runURL, type RunView } from '../lib/schemas'
import { Avatar } from './Avatar'
import { RefLabel } from './RefLabel'
import { StatusIcon } from './StatusIcon'
import { Ago, Duration } from './Time'
import css from './RunRow.module.css'

export interface JobProgressCounts {
  total: number
  succeeded: number
  failed: number
  running: number
  waiting: number
  neutral: number
}

export function summarizeJobProgress(states: readonly string[]): JobProgressCounts {
  let succeeded = 0
  let failed = 0
  let running = 0
  let waiting = 0
  let neutral = 0
  for (const state of states) {
    const tone = stateTone(state)
    switch (tone) {
      case 'ok':
        succeeded++
        break
      case 'bad':
        failed++
        break
      case 'run':
        running++
        break
      case 'wait':
        waiting++
        break
      case 'muted':
        neutral++
        break
      default: {
        const _exhaustive: never = tone
        return _exhaustive
      }
    }
  }
  return { total: states.length, succeeded, failed, running, waiting, neutral }
}

/** runSummary 返回 run 状态的完整说明（图标的读屏文字和悬停提示），例如"运行中 · 3 个 job：成功 1，执行中 2"。 */
export function runSummary(r: Pick<RunView, 'State' | 'States'>, locale?: Locale): string {
  const s = runState(r.State, locale)
  return r.States.length > 0 ? `${s} · ${jobStatesSummary(r.States, locale)}` : s
}

function JobProgress({ states }: { states: readonly string[] }) {
  const { locale } = useLocale()
  const t = useT()
  if (states.length === 0) return null
  const c = summarizeJobProgress(states)
  const summary = jobStatesSummary(states, locale)
  const label = t('runRow.progress', { summary })
  const pct = (n: number) => `${((n / c.total) * 100).toFixed(2)}%`
  const segments = [
    { key: 'ok', count: c.succeeded, cls: css.segOk },
    { key: 'bad', count: c.failed, cls: css.segBad },
    { key: 'run', count: c.running, cls: css.segRun },
    { key: 'neutral', count: c.neutral, cls: css.segNeutral },
  ] as const

  return (
    <div className={css.progress} title={summary}>
      <span className={css.progressTrack} role="img" aria-label={label}>
        {segments.map((seg) =>
          seg.count > 0 ? (
            <span
              key={seg.key}
              className={`${css.progressSeg ?? ''} ${seg.cls ?? ''}`}
              style={{ width: pct(seg.count) }}
            />
          ) : null,
        )}
      </span>
      <span className={`${css.progressCount ?? ''} num`}>{`${c.succeeded}/${c.total}`}</span>
      {c.failed > 0 && (
        <span className={`${css.progressFailed ?? ''} num`}>{t('runRow.failedCount', { count: c.failed })}</span>
      )}
    </div>
  )
}

/**
 * RunRow 是运行列表中的一行：showRepo 为 false 时不显示仓库（例如已按仓库筛选）。
 * 用在运行列表和总览中，外层放在 Box 中（role="list"）。
 */
export function RunRow({ run, showRepo = true }: { run: RunView; showRepo?: boolean }) {
  const { locale } = useLocale()
  const t = useT()
  const summary = runSummary(run, locale)
  const gh = run.GitHub ? `${run.GitHub}/${run.Repo}` : ''
  return (
    <div className={css.row} role="listitem">
      <span className={css.icon} title={summary}>
        <StatusIcon state={run.State} label={summary} />
      </span>
      <div className={css.main}>
        <a className={css.title} href={runURL(run)}>
          {runTitle(run)} <span className="num">#{run.ID}</span>
        </a>
        <span className={css.labels}>
          {run.CurrentRerun > 0 && <Label variant="secondary">{rerunLabel(run.CurrentRerun, locale)}</Label>}
          {run.ConfigError !== null && <Label variant="danger">{t('run.configError')}</Label>}
        </span>
        <div className={css.meta}>
          {showRepo && (
            <span>
              {gh ? (
                <a href={gh} rel="noreferrer">
                  {run.Repo}
                </a>
              ) : (
                run.Repo
              )}{' '}
              ·
            </span>
          )}
          <span>{eventLabel(run.Event, locale)}</span>
          {run.PRNumber !== null && <span className="num">#{run.PRNumber}</span>}
          {run.SHA && (
            <>
              <span>·</span>
              <code title={`commit ${run.SHA}`}>
                {gh ? (
                  <a href={`${gh}/commit/${run.SHA}`} rel="noreferrer">
                    {short(run.SHA)}
                  </a>
                ) : (
                  short(run.SHA)
                )}
              </code>
            </>
          )}
          {run.SenderLogin && (
            <>
              <span>·</span>
              <span className={css.who}>
                <Avatar login={run.SenderLogin} size={16} />
                {run.SenderLogin}
              </span>
            </>
          )}
        </div>
      </div>
      <div className={css.ref}>
        <div className={css.refWrap}>
          <RefLabel
            gitRef={run.Ref}
            name={refKind(run.Ref) === null ? run.GitHubCtx.head_ref || undefined : undefined}
            href={gh && refKind(run.Ref) ? `${gh}/tree/${refName(run.Ref)}` : undefined}
          />
        </div>
        <JobProgress states={run.States} />
      </div>
      <div className={css.times}>
        <span>
          <CalendarIcon size={14} aria-hidden />
          <Ago t={run.CreatedAt} />
        </span>
        <span title={t('run.duration')}>
          <StopwatchIcon size={14} aria-hidden />
          <Duration start={run.Start} end={run.End} />
        </span>
      </div>
    </div>
  )
}
