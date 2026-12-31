import { GitBranchIcon, GitMergeQueueIcon, SearchIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label } from '@primer/react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { EmptyState } from '../../components/EmptyState'
import { ConfirmForm } from '../../components/Form'
import { Ago } from '../../components/Time'
import { Msg, Trans, useLocale, useT } from '../../i18n/locale'
import type { MergeQueueEntry } from '../../lib/schemas'
import { IDLE_REPOS_GROUP_KEY, matchesEntrySearch, splitBranchLanes } from './metrics'
import { enqueuedBy, type MergeQueueData, type Queue } from './schema'
import { Commit, PRLink } from './shared'
import type { JumpTarget, MergeQueueTab } from './state'
import css from './merge_queue.module.css'

interface PositionedEntry {
  entry: MergeQueueEntry
  position: number
  isHead: boolean
}

interface FilteredLane {
  baseRef: string
  totalInLane: number
  entries: PositionedEntry[]
}

function QueuedRow({
  data,
  repo,
  item,
  admin,
}: {
  data: MergeQueueData
  repo: string
  item: PositionedEntry
  admin: boolean
}) {
  const t = useT()
  const { locale } = useLocale()
  const { entry: e, position, isHead } = item

  return (
    <BoxRow as="li" className={`${css.row ?? ''} ${isHead ? (css.rowHead ?? '') : ''}`}>
      <span
        className={`${css.pos ?? ''} ${isHead ? (css.posHead ?? '') : ''}`}
        aria-label={t('mergeQueue.position', { n: position })}
      >
        {position}
      </span>
      <div className={css.text}>
        <div className={css.title}>
          <PRLink data={data} repo={repo} pr={e.PR} />
          {isHead && <Label variant="accent">{t('mergeQueue.processing')}</Label>}
          <span className={css.status}>{e.Status ? <Msg text={e.Status} /> : t('mergeQueue.waiting')}</span>
        </div>
        <p className={css.meta}>
          {e.HeadSHA && (
            <>
              {t('mergeQueue.head')} <Commit data={data} repo={repo} sha={e.HeadSHA} label={t('mergeQueue.head')} /> ·{' '}
            </>
          )}
          <Trans
            id="mergeQueue.enqueued"
            params={{ by: enqueuedBy(e.EnqueuedBy, locale) }}
            tags={{ ago: () => <Ago t={e.EnqueuedAt} /> }}
          />
        </p>
      </div>
      {admin && (
        <div className={css.inlineActions}>
          <ConfirmForm
            action="/merge-queue/remove"
            fields={{ repo, pr: String(e.PR) }}
            button={t('mergeQueue.remove')}
            buttonProps={{ size: 'small' }}
            title={t('mergeQueue.removeTitle', { pr: e.PR })}
            confirmLabel={t('mergeQueue.removeConfirm')}
            cancelLabel={t('mergeQueue.removeCancel')}
          >
            {t('mergeQueue.removeText', { label: data.Label })}
          </ConfirmForm>
        </div>
      )}
    </BoxRow>
  )
}

function RepoActiveBox({
  data,
  queue,
  lanes,
  admin,
}: {
  data: MergeQueueData
  queue: Queue
  lanes: readonly FilteredLane[]
  admin: boolean
}) {
  const t = useT()
  const headingId = `mq-active-${queue.Repo.replace(/[^A-Za-z0-9_-]/g, '-')}`
  const matchedCount = lanes.reduce((sum, lane) => sum + lane.entries.length, 0)

  return (
    <Box as="section" aria-labelledby={headingId}>
      <BoxHeader
        id={headingId}
        title={
          <>
            {data.Repo ? queue.Repo : <a href={queue.URL}>{queue.Repo}</a>} <CounterLabel>{matchedCount}</CounterLabel>
          </>
        }
      >
        <span className={css.repoHeaderMeta}>{t('mergeQueue.countBranches', { count: lanes.length })}</span>
      </BoxHeader>
      {lanes.map((lane) => {
        const laneName = lane.baseRef || t('mergeQueue.defaultBranchLane')
        const listLabel = lane.baseRef
          ? t('mergeQueue.laneQueuedList', { repo: queue.Repo, branch: lane.baseRef })
          : t('mergeQueue.queuedList', { repo: queue.Repo })
        return (
          <div key={lane.baseRef || '__default__'} className={css.lane}>
            <div className={css.laneHeader}>
              <span className={css.laneTitle}>
                <GitBranchIcon size={14} aria-hidden />
                <span className={css.laneBranch}>→ {laneName}</span>
                <CounterLabel>{lane.totalInLane}</CounterLabel>
              </span>
            </div>
            <ol className={css.rows} aria-label={listLabel}>
              {lane.entries.map((item) => (
                <QueuedRow key={item.entry.PR} data={data} repo={queue.Repo} item={item} admin={admin} />
              ))}
            </ol>
          </div>
        )
      })}
    </Box>
  )
}

export function ActiveQueuesTab({
  data,
  queues,
  search,
  recentCount,
  autoTagCount,
  expandedRepos,
  admin,
  onToggleGroup,
  onClearFilters,
  onJumpTo,
  onJumpTab,
}: {
  data: MergeQueueData
  queues: readonly Queue[]
  search: string
  recentCount: number
  autoTagCount: number
  expandedRepos: Readonly<Record<string, boolean>>
  admin: boolean
  onToggleGroup: (key: string, currentOpen: boolean) => void
  onClearFilters: () => void
  onJumpTo: (target: JumpTarget) => void
  onJumpTab: (tab: MergeQueueTab) => void
}) {
  const t = useT()
  const hasSearch = search.trim() !== ''

  const activeRepos: { queue: Queue; lanes: FilteredLane[] }[] = []
  const idleRepos: Queue[] = []

  for (const queue of queues) {
    if (queue.Queued.length === 0) {
      idleRepos.push(queue)
      continue
    }
    const rawLanes = splitBranchLanes(queue.Queued)
    const lanes: FilteredLane[] = []
    for (const rawLane of rawLanes) {
      const positioned: PositionedEntry[] = rawLane.entries
        .map((entry, idx) => ({ entry, position: idx + 1, isHead: idx === 0 }))
        .filter((item) => matchesEntrySearch(queue.Repo, item.entry, search))
      if (positioned.length > 0) {
        lanes.push({
          baseRef: rawLane.baseRef,
          totalInLane: rawLane.entries.length,
          entries: positioned,
        })
      }
    }
    if (lanes.length > 0) {
      activeRepos.push({ queue, lanes })
    }
  }

  const idleOpen = expandedRepos[IDLE_REPOS_GROUP_KEY] ?? false
  const showIdleGroup = !hasSearch && idleRepos.length > 0 && (activeRepos.length > 0 || idleRepos.length > 1)

  return (
    <>
      {activeRepos.length > 0 ? (
        activeRepos.map(({ queue, lanes }) => (
          <RepoActiveBox key={queue.Repo} data={data} queue={queue} lanes={lanes} admin={admin} />
        ))
      ) : hasSearch ? (
        <Box>
          <EmptyState
            icon={SearchIcon}
            title={t('mergeQueue.noMatchTitle')}
            action={{ label: t('ui.clearFilters'), onClick: onClearFilters, variant: 'default' }}
          >
            {t('mergeQueue.noMatchQueued')}
          </EmptyState>
        </Box>
      ) : (
        <Box>
          <EmptyState
            icon={GitMergeQueueIcon}
            title={t('mergeQueue.allIdleTitle')}
            action={
              recentCount > 0
                ? { label: t('mergeQueue.goToHistory'), onClick: () => onJumpTab('history'), variant: 'default' }
                : undefined
            }
            secondary={
              autoTagCount > 0
                ? { label: t('mergeQueue.goToAutoTags'), onClick: () => onJumpTab('autotags'), variant: 'invisible' }
                : undefined
            }
          >
            {t('mergeQueue.allIdleDesc')}
          </EmptyState>
        </Box>
      )}

      {showIdleGroup && (
        <CollapsibleGroup
          title={t('mergeQueue.idleRepos')}
          count={idleRepos.length}
          summary={t('mergeQueue.idleReposSummary')}
          open={idleOpen}
          onToggle={() => onToggleGroup(IDLE_REPOS_GROUP_KEY, idleOpen)}
        >
          <ul className={css.rows} aria-label={t('mergeQueue.idleRepos')}>
            {idleRepos.map((q) => (
              <BoxRow as="li" key={q.Repo} className={css.idleRow}>
                <div className={css.idleMain}>
                  <span className={css.idleRepoName}>
                    {data.Repo ? q.Repo : <a href={q.URL}>{q.Repo}</a>}
                  </span>
                  <span className={css.idleCounts}>
                    {t('mergeQueue.countRecent', { count: q.Recent.length })} ·{' '}
                    {t('mergeQueue.countAutoTags', { count: q.AutoTags.length })}
                  </span>
                </div>
                <div className={css.inlineActions}>
                  {q.Recent.length > 0 && (
                    <Button
                      type="button"
                      size="small"
                      variant="invisible"
                      onClick={() => onJumpTo({ tab: 'history', repo: data.Repo ? '' : q.Repo })}
                    >
                      {t('mergeQueue.tabHistory')}
                    </Button>
                  )}
                  {q.AutoTags.length > 0 && (
                    <Button
                      type="button"
                      size="small"
                      variant="invisible"
                      onClick={() => onJumpTo({ tab: 'autotags', repo: data.Repo ? '' : q.Repo })}
                    >
                      {t('mergeQueue.tabAutoTags')}
                    </Button>
                  )}
                </div>
              </BoxRow>
            ))}
          </ul>
        </CollapsibleGroup>
      )}
    </>
  )
}
