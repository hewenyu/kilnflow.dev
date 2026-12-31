import { SearchIcon, TagIcon } from '@primer/octicons-react'
import { CounterLabel, Label } from '@primer/react'
import { useState } from 'react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { EmptyState } from '../../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../../components/FilterToolbar'
import { Ago } from '../../components/Time'
import { Msg, useT } from '../../i18n/locale'
import { lookup } from '../../lib/lookup'
import {
  autoTagGroupKey,
  computeAutoTagCounts,
  filterAutoTagEntries,
  isAutoTagActive,
  matchesAutoTagSearch,
} from './metrics'
import { mergeConfigPath, type AutoTag, type MergeQueueData, type Queue } from './schema'
import { AutoTagRetryForm, AutoTagTitle, autoTagStates, Commit, PRLink } from './shared'
import type { AutoTagFilter } from './state'
import css from './merge_queue.module.css'

function AutoTagRow({
  data,
  repo,
  tag,
  admin,
}: {
  data: MergeQueueData
  repo: string
  tag: AutoTag
  admin: boolean
}) {
  const t = useT()
  const st = lookup(autoTagStates, tag.State)

  return (
    <BoxRow as="li" className={css.row}>
      <div className={css.text}>
        <div className={css.title}>
          <AutoTagTitle data={data} repo={repo} tag={tag} />
          <Label variant={st?.variant ?? 'secondary'}>{st ? t(st.text) : tag.State}</Label>
          <Commit data={data} repo={repo} sha={tag.SHA} label={t('mergeQueue.mergedCommitLabel')} />
          <PRLink data={data} repo={repo} pr={tag.PR} />
          {tag.BaseRef && <Label variant="secondary">→ {tag.BaseRef}</Label>}
        </div>
        <p className={css.meta}>
          {tag.Reason && (
            <span className={tag.State === 'failed' ? css.dangerText : undefined}>
              <Msg text={tag.Reason} /> ·{' '}
            </span>
          )}
          {t(tag.Source === 'queue' ? 'mergeQueue.sourceQueue' : 'mergeQueue.sourceOutside')}
          {tag.MergedBy && t(tag.SenderIsBot ? 'mergeQueue.mergedByBot' : 'mergeQueue.mergedBy', { login: tag.MergedBy })}
          {tag.Labels.length > 0 && t('mergeQueue.labels', { labels: tag.Labels.join(t('mergeQueue.labelSep')) })} ·{' '}
          <Ago t={tag.Updated} />
          {tag.Tries > 1 && t('mergeQueue.tries', { count: tag.Tries })}
        </p>
      </div>
      {admin && tag.Retryable && (
        <div className={css.inlineActions}>
          <AutoTagRetryForm repo={repo} sha={tag.SHA} />
        </div>
      )}
    </BoxRow>
  )
}

export function AutoTagsTab({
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
  filter: AutoTagFilter
  hasGlobalFilter: boolean
  expandedRepos: Readonly<Record<string, boolean>>
  admin: boolean
  onFilterChange: (next: AutoTagFilter) => void
  onToggleGroup: (key: string, currentOpen: boolean) => void
  onClearAll: () => void
}) {
  const t = useT()
  const counts = computeAutoTagCounts(queues, search)

  const pills: FilterPill<AutoTagFilter>[] = [
    { value: 'all', label: t('mergeQueue.filterAll'), count: counts.all },
    { value: 'active', label: t('mergeQueue.filterAutoTagActive'), count: counts.active, tone: counts.active > 0 ? 'accent' : 'default' },
    { value: 'failed', label: t('mergeQueue.filterAutoTagFailed'), count: counts.failed, tone: counts.failed > 0 ? 'danger' : 'default' },
    { value: 'planned', label: t('mergeQueue.filterAutoTagPlanned'), count: counts.planned, tone: counts.planned > 0 ? 'ok' : 'default' },
    { value: 'skipped', label: t('mergeQueue.filterAutoTagSkipped'), count: counts.skipped, tone: counts.skipped > 0 ? 'warn' : 'default' },
  ]

  const matchedRepos = queues
    .map((queue) => {
      const searched = queue.AutoTags.filter((tag) => matchesAutoTagSearch(queue.Repo, tag, search))
      const tags = filterAutoTagEntries(searched, filter)
      return { queue, tags }
    })
    .filter((item) => item.tags.length > 0)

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
        pillsLabel={t('mergeQueue.autoTagFilterLabel')}
        activePill={filter}
        onPillChange={onFilterChange}
        hasActiveFilters={filter !== 'all'}
        onClear={() => onFilterChange('all')}
        label={t('mergeQueue.autoTagFilterLabel')}
      />

      {matchedRepos.length > 0 && <p className={css.configNote}>{t('mergeQueue.autoTags', { path: mergeConfigPath })}</p>}

      {matchedRepos.length === 0 ? (
        <Box>
          <EmptyState
            icon={hasAnyFilter ? SearchIcon : TagIcon}
            title={hasAnyFilter ? t('mergeQueue.noMatchTitle') : t('mergeQueue.kpiAutoTagsEmpty')}
            action={hasAnyFilter ? { label: t('ui.clearFilters'), onClick: onClearAll, variant: 'default' } : undefined}
          >
            {hasAnyFilter ? t('mergeQueue.noMatchAutoTags') : t('mergeQueue.noAutoTags', { path: mergeConfigPath })}
          </EmptyState>
        </Box>
      ) : matchedRepos.length === 1 ? (
        (() => {
          const single = matchedRepos[0]
          if (!single) return null
          const headingId = `mq-autotags-${single.queue.Repo.replace(/[^A-Za-z0-9_-]/g, '-')}`
          return (
            <Box as="section" aria-labelledby={headingId}>
              <BoxHeader
                id={headingId}
                title={
                  <>
                    {data.Repo ? single.queue.Repo : <a href={single.queue.URL}>{single.queue.Repo}</a>}{' '}
                    <CounterLabel>{single.tags.length}</CounterLabel>
                  </>
                }
              />
              <ul className={css.rows} aria-label={t('mergeQueue.autoTagList', { repo: single.queue.Repo })}>
                {single.tags.map((tag) => (
                  <AutoTagRow key={tag.SHA} data={data} repo={single.queue.Repo} tag={tag} admin={admin} />
                ))}
              </ul>
            </Box>
          )
        })()
      ) : (
        matchedRepos.map(({ queue, tags }, idx) => {
          const key = autoTagGroupKey(queue.Repo)
          const failedCount = tags.filter((tag) => tag.State === 'failed').length
          const activeCount = tags.filter(isAutoTagActive).length
          const plannedCount = tags.filter((tag) => tag.State === 'planned').length
          const defaultOpen = isFiltered || failedCount > 0 || activeCount > 0 || idx < 2
          const open = isFiltered ? (activeOverrides[key] ?? true) : (expandedRepos[key] ?? defaultOpen)

          return (
            <CollapsibleGroup
              key={queue.Repo}
              title={queue.Repo}
              count={tags.length}
              summary={`${t('mergeQueue.countInProgress', { count: activeCount })} · ${t('mergeQueue.countPlanned', { count: plannedCount })}`}
              chips={
                failedCount > 0 && (
                  <Label variant="danger">{t('mergeQueue.countAutoTagFailed', { count: failedCount })}</Label>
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
              <ul className={css.rows} aria-label={t('mergeQueue.autoTagList', { repo: queue.Repo })}>
                {tags.map((tag) => (
                  <AutoTagRow key={tag.SHA} data={data} repo={queue.Repo} tag={tag} admin={admin} />
                ))}
              </ul>
            </CollapsibleGroup>
          )
        })
      )}
    </>
  )
}
