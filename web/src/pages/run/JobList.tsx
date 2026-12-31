import { Label, Link } from '@primer/react'
import { BoxRow } from '../../components/Box'
import { StatusIcon } from '../../components/StatusIcon'
import { secondMs, useNow } from '../../components/Time'
import { Trans, useLocale, useT } from '../../i18n/locale'
import { dur, jobState, labelVariant, stateTone } from '../../lib/format'
import { progressSummary } from '../../lib/progress'
import type { JobView } from '../../lib/schemas'
import type { Stage } from './JobGraph'
import css from '../run.module.css'

function JobListRow({ job: j, now }: { job: JobView; now: number }) {
  const t = useT()
  const { locale } = useLocale()
  const tone = stateTone(j.State)
  const from = j.ReusedFrom ?? j.CachedFrom
  const platformExec = [j.Platform, j.Executor].filter(Boolean).join(' · ')
  const durationText = j.Started ? dur(j.Started, j.Finished, now, locale) : ''
  const liveProgress = j.State === 'running' && j.Progress ? progressSummary(j.Progress, locale) : ''

  return (
    <BoxRow as="li" className={css.jobListRow}>
      <span className={css.jobListIcon}>
        <StatusIcon state={j.State} label={jobState(j.State, locale)} />
      </span>
      <div className={css.jobListMain}>
        <div className={css.jobListTop}>
          <Link href={`/jobs/${j.ID}`} className={css.jobListName}>
            {j.DisplayName}
          </Link>
          <Label variant={labelVariant(tone)}>{jobState(j.State, locale)}</Label>
          {from !== null && (
            <Label variant="secondary">
              <Trans
                id={j.ReusedFrom !== null ? 'graph.reusedLink' : 'graph.cachedLink'}
                params={{ id: from }}
                tags={{ link: (c) => <a href={`/jobs/${from}`}>{c}</a> }}
              />
            </Label>
          )}
          {j.AttemptCount > 1 && <Label variant="secondary">{t('graph.attemptN', { n: j.AttemptCount })}</Label>}
        </div>

        <div className={`${css.jobListMeta ?? ''} num`}>
          {platformExec && <code>{platformExec}</code>}
          {j.Runner && (
            <span>
              <Link href={`/runners/detail/${encodeURIComponent(j.Runner)}`}>{j.Runner}</Link>
            </span>
          )}
          {durationText && <span>{durationText}</span>}
          {liveProgress && <span>{liveProgress}</span>}
        </div>

        {j.Reason && (
          <p className={`${css.jobListNote ?? ''} ${tone === 'bad' ? (css.jobListDanger ?? '') : ''}`}>{j.Reason}</p>
        )}
        {!j.Reason && j.State === 'pending' && j.WaitReason && (
          <p className={`${css.jobListNote ?? ''} ${css.jobListWarn ?? ''}`}>
            {t('graph.waitReason', { reason: j.WaitReason })}
          </p>
        )}
        {!j.Reason && j.State === 'waiting' && j.WaitingOn.length > 0 && (
          <p className={css.jobListNote}>{t('graph.waiting', { names: j.WaitingOn.join(t('list.enum')) })}</p>
        )}
      </div>
      <div className={css.jobListAction}>
        <Link href={`/jobs/${j.ID}`}>{t('run.viewJobLog')}</Link>
      </div>
    </BoxRow>
  )
}

export function JobList({ stages }: { stages: readonly Stage[] }) {
  const t = useT()
  const running = stages.some((s) => s.Jobs.some((j) => j.Started !== 0 && j.Finished === 0))
  const now = useNow(secondMs, running)
  const multiStage = stages.length > 1

  return (
    <div className={css.jobListWrap} role="region" aria-label={t('run.jobListLabel')}>
      {stages.map((stage) => (
        <div key={stage.N} className={css.jobListStage}>
          {multiStage && <div className={css.jobListStageHead}>{t('graph.stage', { n: stage.N })}</div>}
          <ol className={css.jobListRows} aria-label={t('graph.stage', { n: stage.N })}>
            {stage.Jobs.map((job) => (
              <JobListRow key={job.ID} job={job} now={now} />
            ))}
          </ol>
        </div>
      ))}
    </div>
  )
}
