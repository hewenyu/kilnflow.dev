import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { RunHeader } from '../components/RunHeader'
import { RunSidebar } from '../components/RunSidebar'
import { Msg, useT } from '../i18n/locale'
import { isEmpty } from '../i18n/messages'
import { JobAttempts } from './job/JobAttempts'
import { JobOutputs } from './job/JobOutputs'
import { JobRelease } from './job/JobRelease'
import { JobActions, JobHeader, JobMetaSpec, JobNotices, JobRunNote, runLink } from './job/JobSummary'
import { LogViewer } from './job/LogViewer'
import { jobPageSchema, type JobPage } from './job/schema'
import css from './job.module.css'

function logNote(p: JobPage, t: ReturnType<typeof useT>): string | undefined {
  if (p.Publish) return t('job.logNotePublish')
  if (p.Viewing) return t('graph.attemptN', { n: p.Viewing.N })
  return undefined
}

function Job({ data: p }: PageProps<JobPage>) {
  useLive(!p.Terminal || p.RunActive)
  const t = useT()
  const j = p.Job
  return (
    <div className={css.page}>
      <RunHeader
        run={p.Run}
        repo={p.Repo}
        back="/runs"
        state={j.Rerun === p.Run.CurrentRerun ? p.Run.State : null}
        runURL={runLink(p)}
        note={<JobRunNote p={p} />}
        actions={<JobActions p={p} />}
      />
      <div className={css.layout}>
        <aside className={css.side}>
          <RunSidebar summaryURL={runLink(p)} jobs={p.Jobs} current={j.ID} />
        </aside>
        <div className={css.content}>
          <JobHeader p={p} />
          <JobNotices p={p} />
          {!isEmpty(p.AttemptErr) ? (
            <p className={css.logBlocked}>{t('job.logBlocked')}</p>
          ) : p.NoLog ? (
            <section className={css.noLog} aria-labelledby="log-h">
              <h2 id="log-h" className={css.noLogTitle}>
                {t('logView.title')}
              </h2>
              <p>
                <Msg text={p.LogEmpty} />
              </p>
            </section>
          ) : (
            <LogViewer
              base={`/jobs/${j.ID}`}
              attempt={p.Attempt}
              explicit={p.Explicit}
              attemptKey={p.AttemptKey}
              state={j.State}
              emptyText={p.LogEmpty}
              note={logNote(p, t)}
              attempts={p.Attempts}
            />
          )}
          {p.Publish ? <JobRelease release={p.Release} /> : <JobOutputs p={p} />}
          <JobAttempts p={p} />
          <JobMetaSpec p={p} />
        </div>
      </div>
    </div>
  )
}

export default definePage(jobPageSchema, Job)
