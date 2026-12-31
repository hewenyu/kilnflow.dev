import { CpuIcon, GitCommitIcon, ServerIcon, StopwatchIcon, SyncIcon } from '@primer/octicons-react'
import { Button, Dialog, Label, Link, ProgressBar } from '@primer/react'
import { useState } from 'react'
import { useRefreshLock } from '../../app/live'
import { Callout } from '../../components/Callout'
import { CodeSnippet } from '../../components/CodeSnippet'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { CopyButton } from '../../components/CopyButton'
import { Form, SubmitButton } from '../../components/Form'
import { StatusIcon } from '../../components/StatusIcon'
import { Duration, secondMs, useNow } from '../../components/Time'
import { Msg, Trans, useLocale, useT } from '../../i18n/locale'
import { defaultLocale, isEmpty, msg, translate, type Locale, type MsgKey, type Params } from '../../i18n/messages'
import { dur, jobState, outcome, rerunLabel, short, stateTone } from '../../lib/format'
import { awaitingConfirm, phaseLabel, uploadDetail, uploading, uploadPercent } from '../../lib/progress'
import type { JobView } from '../../lib/schemas'
import { KeepWorkspace } from '../run/RerunDialog'
import type { JobPage, Queue, Rerun } from './schema'
import css from '../job.module.css'

export function runLink(p: JobPage): string {
  return `/runs/${p.Run.ID}?rerun=${p.Job.Rerun}`
}

export function JobHeader({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  const j = p.Job
  const r = p.Run
  return (
    <header className={css.header}>
      <h2 className={css.title}>
        <span className={css.titleIcon}>
          <StatusIcon state={j.State} size={20} label={jobState(j.State, locale)} />
        </span>
        <span className={css.titleText}>
          {j.DisplayName} <span className={css.titleID}>#{j.ID}</span>
        </span>
      </h2>
      <ul className={css.meta} aria-label={t('job.info')}>
        <li className={css.metaState}>{jobState(j.State, locale)}</li>
        {j.Started > 0 && (
          <li title={t('run.duration')}>
            <StopwatchIcon size={16} />
            <Duration start={j.Started} end={j.Finished} />
          </li>
        )}
        {r.SHA && (
          <li title={`commit ${r.SHA}`}>
            <GitCommitIcon size={16} />
            <code>{short(r.SHA)}</code>
          </li>
        )}
        {(j.Platform || j.Executor) && (
          <li title={t('job.platformExecutor')}>
            <CpuIcon size={16} />
            <code>{[j.Platform, j.Executor].filter(Boolean).join(' · ')}</code>
          </li>
        )}
        {j.Runner && (
          <li title="Runner">
            <ServerIcon size={16} />
            <Link href={`/runners/detail/${encodeURIComponent(j.Runner)}`}>{j.Runner}</Link>
          </li>
        )}
      </ul>
    </header>
  )
}

export function JobRunNote({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  const j = p.Job
  if (j.Rerun === 0 && j.Rerun === p.Run.CurrentRerun) return null
  return (
    <>
      {j.Rerun > 0 && <Label variant="secondary">{rerunLabel(j.Rerun, locale)}</Label>}
      {j.Rerun !== p.Run.CurrentRerun && <Label variant="attention">{t('job.notLatest')}</Label>}
    </>
  )
}

const stallSeconds = 60
const silentSeconds = 30

export function JobProgress({ job: j }: { job: JobView }) {
  const now = useNow(secondMs, j.State === 'running')
  const t = useT()
  const { locale } = useLocale()
  if (j.State !== 'running') return null
  const p = j.Progress
  if (!p) {
    return <Callout title={t('job.progressTitle')}>{t('job.progressUnavailable')}</Callout>
  }
  const sec = Math.floor(now / 1000)
  const pct = uploadPercent(p)
  const phase = phaseLabel(p.Phase, locale)
  const since = (at: number) => dur(at, 0, now, locale)
  return (
    <Callout title={t('job.progressTitle')}>
      <div className={css.progress}>
        <p>
          <b>{phase}</b>
          {p.Detail && p.Detail !== phase ? `${t('list.colon')}${p.Detail}` : ''}
        </p>
        <p className={`${css.progressMeta ?? ''} num`}>
          {t('job.progressTimes', { phase: since(p.PhaseStartedAt), moved: since(p.MovedAt) })}
        </p>
        {uploading(p) && (
          <>
            {pct !== null && (
              <ProgressBar progress={pct} barSize="small" aria-label={t('progress.uploadingPercent', { pct })} className={css.progressBar} />
            )}
            <p className="num">{uploadDetail(p, locale)}</p>
            {awaitingConfirm(p) && <p>{t('job.progressAwaiting')}</p>}
          </>
        )}
        {p.Retries > 0 && (
          <p className={css.progressWarn}>
            {t('job.progressRetry', { n: p.Retries, error: p.LastError || t('job.progressUnknownError') })}
          </p>
        )}
        {sec - p.MovedAt >= stallSeconds && !awaitingConfirm(p) && (
          <p className={css.progressWarn}>{t('job.progressStalled', { d: since(p.MovedAt) })}</p>
        )}
        {sec - p.ReportedAt >= silentSeconds && (
          <p className={css.progressWarn}>{t('job.progressSilent', { d: since(p.ReportedAt) })}</p>
        )}
      </div>
    </Callout>
  )
}

function QueueNotice({ job, queue }: { job: JobView; queue: Queue }) {
  const t = useT()
  return (
    <Callout title={t('job.queueTitle')}>
      {queue.Ahead > 0 ? (
        <Trans
          id="job.queueAhead"
          params={{ count: queue.Ahead, run: queue.FirstRunID }}
          tags={{ num: (c) => <span className="num">{c}</span>, link: (c) => <Link href={`/runs/${queue.FirstRunID}`}>{c}</Link> }}
        />
      ) : (
        t('job.queueNone')
      )}{' '}
      {t('job.queueRule', { platform: job.Platform, executor: job.Executor })}
    </Callout>
  )
}

export function JobNotices({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  const j = p.Job
  const jobLink = (id: number) => ({ link: (c: string) => <Link href={`/jobs/${id}`}>{c}</Link> })
  const hasWaiting = j.State === 'waiting' && j.WaitingOn.length > 0
  const hasWaitRunner = j.State === 'pending' && Boolean(j.WaitReason)
  const hasQueue = j.State === 'pending' && !j.WaitReason && Boolean(p.Queue)

  return (
    <div className={css.notices}>
      {!isEmpty(p.AttemptErr) && (
        <Callout tone="critical" title={t('job.attemptErrTitle')}>
          <Msg text={p.AttemptErr} />{' '}
          <Trans id={p.Attempts.length > 0 ? 'job.attemptErrPick' : 'job.attemptErrCurrent'} tags={jobLink(j.ID)} />
        </Callout>
      )}
      {hasWaiting && (
        <Callout title={t('job.waitingTitle')}>
          {t(p.Publish ? 'job.waitingPublish' : 'job.waitingStart', { names: j.WaitingOn.join(t('list.enum')) })}
        </Callout>
      )}
      {hasWaitRunner && <Callout tone="warning" title={t('job.waitRunnerTitle')}>{j.WaitReason}</Callout>}
      {hasQueue && p.Queue && <QueueNotice job={j} queue={p.Queue} />}
      {j.Reason !== null && (!hasWaitRunner || j.Reason !== j.WaitReason) && (
        <Callout tone={stateTone(j.State) === 'bad' ? 'critical' : 'info'} title={stateTone(j.State) === 'bad' ? t('job.reasonFailed') : t('job.reasonNote')} hideTitle>
          {j.Reason}
        </Callout>
      )}
      <JobProgress job={j} />
      {j.ReusedFrom !== null ? (
        <Callout title={t('job.reusedTitle')} hideTitle>
          <Trans id="job.reusedText" params={{ job: j.ReusedFrom }} tags={jobLink(j.ReusedFrom)} />
        </Callout>
      ) : j.CachedFrom !== null ? (
        <Callout title={t('job.cachedTitle')} hideTitle>
          <Trans id="job.cachedText" params={{ job: j.CachedFrom }} tags={jobLink(j.CachedFrom)} />
        </Callout>
      ) : null}
      {p.Viewing && (
        <Callout tone="warning" title={t('job.viewingTitle', { n: p.Viewing.N })}>
          <Trans
            id="job.viewingText"
            params={{ n: p.Viewing.N, id: p.Viewing.ID, outcome: outcome(p.Viewing.Outcome, locale), state: jobState(j.State, locale) }}
            tags={jobLink(j.ID)}
          />
        </Callout>
      )}
    </div>
  )
}

export function JobActions({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  if (p.RunActive) return <CancelRun runID={p.Run.ID} />
  if (!p.Rerun) return null
  if (!p.Rerun.Latest) {
    return (
      <p className={css.actionNote}>
        {t('job.rerunNotLatest', { rerun: rerunLabel(p.Job.Rerun, locale) })}
        {p.Rerun.LatestID ? <Link href={`/jobs/${p.Rerun.LatestID}`}>{t('job.openLatest')}</Link> : t('job.noLatest')}
      </p>
    )
  }
  return <RerunJob p={p} rerun={p.Rerun} />
}

function CancelRun({ runID }: { runID: number }) {
  const [open, setOpen] = useState(false)
  useRefreshLock(open)
  const t = useT()
  return (
    <>
      <Button variant="danger" onClick={() => setOpen(true)}>
        {t('job.cancelRun')}
      </Button>
      {open && (
        <Dialog title={t('job.cancelTitle', { id: runID })} onClose={() => setOpen(false)} width="medium">
          <Form action={`/runs/${runID}/cancel`} aria-label={t('job.cancelRun')}>
            <p className={css.dialogText}>{t('job.cancelText', { id: runID })}</p>
            <div className={css.dialogActions}>
              <Button onClick={() => setOpen(false)}>{t('job.cancelKeep')}</Button>
              <SubmitButton variant="danger">{t('job.cancelRun')}</SubmitButton>
            </div>
          </Form>
        </Dialog>
      )}
    </>
  )
}

export function rerunEffects(r: Rerun, currentRerun: number, locale: Locale = defaultLocale): string[] {
  const t = (id: MsgKey, params?: Params) => translate(locale, msg(id, params))
  const out = [
    r.Force ? t('job.effectForce') : t('job.effectReplan'),
    r.Downstream.length > 0
      ? t('job.effectDownstream', { count: r.Downstream.length, names: r.Downstream.join(t('list.enum')) })
      : t('job.effectNoDownstream'),
    t('job.effectKept', { count: r.Kept }),
  ]
  if (r.Replan > 0) out.push(t('job.effectPurged', { count: r.Replan }))
  out.push(t('job.effectNew', { rerun: rerunLabel(currentRerun, locale) }))
  return out
}

function RerunJob({ p, rerun }: { p: JobPage; rerun: Rerun }) {
  const [open, setOpen] = useState(false)
  useRefreshLock(open)
  const t = useT()
  const { locale } = useLocale()
  return (
    <>
      <Button leadingVisual={SyncIcon} onClick={() => setOpen(true)}>
        {t('job.rerun')}
      </Button>
      {open && (
        <Dialog title={t('job.rerunTitle')} subtitle={p.Job.DisplayName} onClose={() => setOpen(false)} width="large">
          <Form action={`/jobs/${p.Job.ID}/rerun`} aria-label={t('job.rerun')}>
            <ul className={css.effects}>
              {rerunEffects(rerun, p.Run.CurrentRerun, locale).map((x) => (
                <li key={x}>{x}</li>
              ))}
              {rerun.Publish && (
                <li>
                  <Trans id="job.effectPublish" tags={{ strong: (c) => <strong>{c}</strong> }} />
                </li>
              )}
            </ul>
            <KeepWorkspace />
            <div className={css.dialogActions}>
              <Button onClick={() => setOpen(false)}>{t('form.cancel')}</Button>
              <SubmitButton variant="primary" leadingVisual={SyncIcon}>
                {t('job.rerunTitle')}
              </SubmitButton>
            </div>
          </Form>
        </Dialog>
      )}
    </>
  )
}

export function JobMetaSpec({ p }: { p: JobPage }) {
  const t = useT()
  const [open, setOpen] = useState(false)
  const j = p.Job
  const summary = [j.ActionKey ? short(j.ActionKey) : '', `epoch ${j.Epoch}`].filter(Boolean).join(' · ')

  return (
    <CollapsibleGroup title={t('job.metaSpecTitle')} summary={summary} open={open} onToggle={() => setOpen((v) => !v)}>
      <div className={css.metaSpecBody}>
        <dl className={css.metaFacts}>
          <div><dt>{t('job.metaJobID')}</dt><dd className="mono">#{j.ID}</dd></div>
          <div><dt>epoch</dt><dd className="mono">{j.Epoch}</dd></div>
          {j.ActionKey !== null && (
            <div className={css.metaFactWide}>
              <dt>{t('job.metaActionKey')}</dt>
              <dd className={css.metaCopyValue}>
                <code title={t('job.actionKeyTitle', { key: j.ActionKey })}>{j.ActionKey}</code>
                <CopyButton value={j.ActionKey} label={t('job.copyActionKey')} />
              </dd>
            </div>
          )}
          {j.InputDigest !== null && (
            <div className={css.metaFactWide}>
              <dt>{t('job.metaInputDigest')}</dt>
              <dd className="mono">{j.InputDigest}</dd>
            </div>
          )}
          {j.Environment !== null && (
            <div><dt>{t('job.metaEnvironment')}</dt><dd className="mono">{j.Environment}</dd></div>
          )}
        </dl>
        <div className={css.specBlock}>
          <div className={css.specLabel}>{t('job.spec')}</div>
          <CodeSnippet code={p.Spec} copyLabel={t('job.copySpec')} />
        </div>
      </div>
    </CollapsibleGroup>
  )
}
