import { HomeIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, NavList } from '@primer/react'
import { useLocale, useT } from '../i18n/locale'
import { jobState, stateTone } from '../lib/format'
import type { JobView } from '../lib/schemas'
import { StatusIcon } from './StatusIcon'
import css from './RunSidebar.module.css'

const summaryThreshold = 8

function JobsSummary({ jobs }: { jobs: readonly JobView[] }) {
  const t = useT()
  if (jobs.length <= summaryThreshold) return null
  const failed = jobs.filter((j) => stateTone(j.State) === 'bad').length
  const running = jobs.filter((j) => j.State === 'running').length

  return (
    <div className={`${css.summaryBar ?? ''} num`} role="status" aria-label={t('run.sidebarSummaryLabel')}>
      <span>{t('run.sidebarTotal', { count: jobs.length })}</span>
      {failed > 0 && <span className={css.summaryBad}>{t('run.sidebarFailed', { count: failed })}</span>}
      {running > 0 && <span className={css.summaryRun}>{t('run.sidebarRunning', { count: running })}</span>}
    </div>
  )
}

export function RunSidebar({
  summaryURL,
  jobs,
  current,
  title: titleProp,
}: {
  summaryURL: string
  jobs: readonly JobView[]
  current: 'summary' | number
  title?: string
}) {
  const t = useT()
  const { locale } = useLocale()
  const title = titleProp ?? t('run.jobs')
  const cur = current === 'summary' ? null : jobs.find((j) => j.ID === current)
  const currentLabel = cur ? t('run.sidebarCurrent', { title, name: cur.DisplayName }) : t('run.summary')
  return (
    <>
      <div className={css.menu}>
        <ActionMenu>
          <ActionMenu.Button
            block
            className={css.menuButton}
            title={cur ? currentLabel : undefined}
            leadingVisual={cur ? <StatusIcon state={cur.State} /> : HomeIcon}
          >
            {currentLabel}
          </ActionMenu.Button>
          <ActionMenu.Overlay width="medium">
            {jobs.length > summaryThreshold && (
              <div className={css.menuSummary}>
                <JobsSummary jobs={jobs} />
              </div>
            )}
            <ActionList aria-label={t('run.sidebar')} className={css.menuList}>
              <ActionList.LinkItem
                href={summaryURL}
                active={current === 'summary'}
                aria-current={current === 'summary' ? 'page' : undefined}
              >
                <ActionList.LeadingVisual>
                  <HomeIcon />
                </ActionList.LeadingVisual>
                {t('run.summary')}
              </ActionList.LinkItem>
              {jobs.length > 0 && (
                <ActionList.Group>
                  <ActionList.GroupHeading>{title}</ActionList.GroupHeading>
                  {jobs.map((j) => (
                    <ActionList.LinkItem
                      key={j.ID}
                      href={`/jobs/${j.ID}`}
                      active={current === j.ID}
                      aria-current={current === j.ID ? 'page' : undefined}
                    >
                      <ActionList.LeadingVisual>
                        <StatusIcon state={j.State} label={jobState(j.State, locale)} />
                      </ActionList.LeadingVisual>
                      <span className={css.menuName}>{j.DisplayName}</span>
                    </ActionList.LinkItem>
                  ))}
                </ActionList.Group>
              )}
            </ActionList>
          </ActionMenu.Overlay>
        </ActionMenu>
      </div>
      <div className={css.side}>
        <JobsSummary jobs={jobs} />
        <NavList aria-label={t('run.sidebar')}>
          <NavList.Item href={summaryURL} aria-current={current === 'summary' ? 'page' : undefined}>
            <NavList.LeadingVisual>
              <HomeIcon />
            </NavList.LeadingVisual>
            {t('run.summary')}
          </NavList.Item>
          {jobs.length > 0 && (
            <NavList.Group title={title}>
              {jobs.map((j) => (
                <NavList.Item key={j.ID} href={`/jobs/${j.ID}`} aria-current={current === j.ID ? 'page' : undefined}>
                  <NavList.LeadingVisual>
                    <StatusIcon state={j.State} label={jobState(j.State, locale)} />
                  </NavList.LeadingVisual>
                  <span className={css.name} title={j.DisplayName}>
                    {j.DisplayName}
                  </span>
                </NavList.Item>
              ))}
            </NavList.Group>
          )}
        </NavList>
      </div>
    </>
  )
}
