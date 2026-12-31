import { HistoryIcon, SearchIcon } from '@primer/octicons-react'
import { CounterLabel, Label } from '@primer/react'
import { useState } from 'react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { EmptyState } from '../../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../../components/FilterToolbar'
import { Ago } from '../../components/Time'
import { Msg, Trans, useT } from '../../i18n/locale'
import { lookup } from '../../lib/lookup'
import type { MergeQueueEntry } from '../../lib/schemas'
import {
  computeHistoryCounts,
  filterHistoryEntries,
  historyGroupKey,
  isConflictRemoval,
  isIssueProblem,
  matchesEntrySearch,
} from './metrics'
import type { MergeQueueData, Queue } from './schema'
import { Commit, IssueResolveActions, PRLink, removals, toneClass } from './shared'
import type { HistoryFilter } from './state'
import css from './merge_queue.module.css'

function RecentRow({
  data,
  repo,
  entry: e,
  admin,
}: {
  data: MergeQueueData
  repo: string
  entry: MergeQueueEntry
  admin: boolean
}) {
  const t = useT()
  const merged = e.State === 'merged'
  const removed = lookup(removals, e.Removal)
  const ago = { ago: () => <Ago t={e.FinishedAt} fallback="—" /> }

  return (
    <BoxRow as="li" className={css.row}>
      <div className={css.text}>
        <div className={css.title}>
          <PRLink data={data} repo={repo} pr={e.PR} />
          {e.BaseRef && <Label variant="secondary">→ {e.BaseRef}</Label>}
          {merged ? <Label variant="done">{t('mergeQueue.merged')}</Label> : <Label variant="secondary">{t('mergeQueue.removed')}</Label>}
          {removed && <Label variant={removed.variant}>{t(removed.text)}</Label>}
          {merged && e.MergeSHA && <Commit data={data} repo={repo} sha={e.MergeSHA} label={t('mergeQueue.mergeCommit')} />}
        </div>
        <p className={css.meta}>
          {e.Reason && (
            <span className={merged ? undefined : css.reason}>
              <Msg text={e.Reason} /> ·{' '}
            </span>
          )}
          <Trans id={merged ? 'mergeQueue.mergedAt' : 'mergeQueue.removedAt'} tags={ago} />
          {merged && e.Status && (
            <span className={toneClass(e.StatusTone)}>
              {' · '}
              <Msg text={e.Status} />
            </span>
          )}
        </p>
      </div>
      {admin && e.IssuesFailed && <IssueResolveActions repo={repo} pr={e.PR} />}
    </BoxRow>
  )
}

export function HistoryTab({
  data,
  queues,
  search,
  filter,
  hasGlobalFilter,
  expandedRepos,
  admin,
  onFilterChange,
  onToggleGroup,
  onClearAll,
}: {
  data: MergeQueueData
  queues: readonly Queue[]
  search: string
  filter: HistoryFilter
  hasGlobalFilter: boolean
  expandedRepos: Readonly<Record<string, boolean>>
  admin: boolean
  onFilterChange: (next: HistoryFilter) => void
  onToggleGroup: (key: string, currentOpen: boolean) => void
  onClearAll: () => void
}) {
  const t = useT()
  const counts = computeHistoryCounts(queues, search)

  const pills: FilterPill<HistoryFilter>[] = [
    { value: 'all', label: t('mergeQueue.filterAll'), count: counts.all },
    { value: 'merged', label: t('mergeQueue.filterMerged'), count: counts.merged, tone: counts.merged > 0 ? 'ok' : 'default' },
    { value: 'removed', label: t('mergeQueue.filterRemoved'), count: counts.removed, tone: counts.conflicts > 0 ? 'warn' : 'default' },
    { value: 'issues', label: t('mergeQueue.filterIssues'), count: counts.issues, tone: counts.issues > 0 ? 'danger' : 'default' },
  ]

  const matchedRepos = queues
    .map((queue) => {
      const searched = queue.Recent.filter((entry) => matchesEntrySearch(queue.Repo, entry, search))
      const entries = filterHistoryEntries(searched, filter)
      return { queue, entries }
    })
    .filter((item) => item.entries.length > 0)

  const isFiltered = search.trim() !== '' || filter !== 'all'
  const filterSignature = `${search.trim()}\0${filter}`
  const [filteredOverrides, setFilteredOverrides] = useState<{ sig: string; map: Record<string, boolean> }>({
    sig: filterSignature,
    map: {},
  })
  const activeOverrides = filteredOverrides.sig === filterSignature ? filteredOverrides.map : {}
  const toggleFilteredGroup = (key: string, currentOpen: boolean) => {
    setFilteredOverrides((prev) => {
      const base = prev.sig === filterSignature ? prev.map : {}
      return { sig: filterSignature, map: { ...base, [key]: !currentOpen } }
    })
  }
  const hasAnyFilter = hasGlobalFilter || filter !== 'all'

  return (
    <>
      <FilterToolbar
        pills={pills}
        pillsLabel={t('mergeQueue.historyFilterLabel')}
        activePill={filter}
        onPillChange={onFilterChange}
        hasActiveFilters={filter !== 'all'}
        onClear={() => onFilterChange('all')}
        label={t('mergeQueue.historyFilterLabel')}
      />

      {matchedRepos.length === 0 ? (
        <Box>
          <EmptyState
            icon={hasAnyFilter ? SearchIcon : HistoryIcon}
            title={hasAnyFilter ? t('mergeQueue.noMatchTitle') : t('mergeQueue.kpiRecentEmpty')}
            action={hasAnyFilter ? { label: t('ui.clearFilters'), onClick: onClearAll, variant: 'default' } : undefined}
          >
            {hasAnyFilter ? t('mergeQueue.noMatchHistory') : t('mergeQueue.noRecent')}
          </EmptyState>
        </Box>
      ) : matchedRepos.length === 1 ? (
        (() => {
          const single = matchedRepos[0]
          if (!single) return null
          const headingId = `mq-history-${single.queue.Repo.replace(/[^A-Za-z0-9_-]/g, '-')}`
          return (
            <Box as="section" aria-labelledby={headingId}>
              <BoxHeader
                id={headingId}
                title={
                  <>
                    {data.Repo ? single.queue.Repo : <a href={single.queue.URL}>{single.queue.Repo}</a>}{' '}
                    <CounterLabel>{single.entries.length}</CounterLabel>
                  </>
                }
              />
              <ul className={css.rows} aria-label={t('mergeQueue.recentList', { repo: single.queue.Repo })}>
                {single.entries.map((entry) => (
                  <RecentRow
                    key={`${entry.PR}-${entry.EnqueuedAt}`}
                    data={data}
                    repo={single.queue.Repo}
                    entry={entry}
                    admin={admin}
                  />
                ))}
              </ul>
            </Box>
          )
        })()
      ) : (
        matchedRepos.map(({ queue, entries }, idx) => {
          const key = historyGroupKey(queue.Repo)
          const mergedCount = entries.filter((e) => e.State === 'merged').length
          const removedCount = entries.length - mergedCount
          const issueCount = entries.filter(isIssueProblem).length
          const conflictCount = entries.filter(isConflictRemoval).length
          const defaultOpen = isFiltered || issueCount > 0 || idx < 2
          const open = isFiltered ? (activeOverrides[key] ?? true) : (expandedRepos[key] ?? defaultOpen)

          return (
            <CollapsibleGroup
              key={queue.Repo}
              title={queue.Repo}
              count={entries.length}
              summary={`${t('mergeQueue.countMerged', { count: mergedCount })} · ${t('mergeQueue.countRemoved', { count: removedCount })}`}
              chips={
                (issueCount > 0 || conflictCount > 0) && (
                  <>
                    {issueCount > 0 && <Label variant="danger">{t('mergeQueue.countIssuesFailed', { count: issueCount })}</Label>}
                    {conflictCount > 0 && (
                      <Label variant="attention">{t('mergeQueue.countConflicts', { count: conflictCount })}</Label>
                    )}
                  </>
                )
              }
              headerActions={
                !data.Repo ? (
                  <a href={queue.URL} className={css.repoLink}>
                    {t('mergeQueue.viewRepoOnly')}
                  </a>
                ) : undefined
              }
              open={open}
              onToggle={() => (isFiltered ? toggleFilteredGroup(key, open) : onToggleGroup(key, open))}
            >
              <ul className={css.rows} aria-label={t('mergeQueue.recentList', { repo: queue.Repo })}>
                {entries.map((entry) => (
                  <RecentRow key={`${entry.PR}-${entry.EnqueuedAt}`} data={data} repo={queue.Repo} entry={entry} admin={admin} />
                ))}
              </ul>
            </CollapsibleGroup>
          )
        })
      )}
    </>
  )
}
