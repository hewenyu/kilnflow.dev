import { DatabaseIcon, SearchIcon } from '@primer/octicons-react'
import { CounterLabel, Select } from '@primer/react'
import { useState } from 'react'
import { liveSeconds } from '../../app/live'
import { Box, BoxHeader } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { EmptyState } from '../../components/EmptyState'
import { FilterToolbar } from '../../components/FilterToolbar'
import { useT } from '../../i18n/locale'
import { size } from '../../lib/format'
import { EntriesTable } from './EntriesTable'
import { cacheKindText, type Entry, type RunnerCacheData } from './schema'
import {
  entryKinds,
  entryRepos,
  filterEntries,
  groupEntries,
  SHARED_REPO_FILTER,
  sortEntries,
  type CacheGroupBy,
  type CacheSortBy,
  type CacheUIState,
} from './state'
import css from './runner_cache.module.css'

function isSortBy(v: string): v is CacheSortBy {
  return v === 'size' || v === 'lastUsed' || v === 'name'
}

function isGroupBy(v: string): v is CacheGroupBy {
  return v === 'flat' || v === 'kind' || v === 'repo'
}

export function InventoryTab({
  data,
  state,
  hasPendingPurge,
  onSearchChange,
  onKindChange,
  onRepoChange,
  onSortChange,
  onGroupChange,
  onClearFilters,
  onQuickPurge,
}: {
  data: RunnerCacheData
  state: CacheUIState
  hasPendingPurge: boolean
  onSearchChange: (value: string) => void
  onKindChange: (value: string) => void
  onRepoChange: (value: string) => void
  onSortChange: (value: CacheSortBy) => void
  onGroupChange: (value: CacheGroupBy) => void
  onClearFilters: () => void
  onQuickPurge?: (entry: Entry) => void
}) {
  const t = useT()
  const filterSig = `${state.search.trim().toLowerCase()}|${state.kind}|${state.repo}`
  const [prevFilterSig, setPrevFilterSig] = useState(filterSig)
  const [collapsedGroups, setCollapsedGroups] = useState<Record<string, boolean>>({})
  if (filterSig !== prevFilterSig) {
    setPrevFilterSig(filterSig)
    setCollapsedGroups({})
  }

  const kinds = entryKinds(data.Entries)
  const { repos, hasShared } = entryRepos(data.Entries)
  const hasFilters = state.search.trim() !== '' || state.kind !== '' || state.repo !== ''
  const filtered = sortEntries(filterEntries(data.Entries, state), state.sortBy)
  const filteredBytes = filtered.reduce((acc, e) => acc + e.Size, 0)

  const toggleGroup = (key: string) => {
    setCollapsedGroups((prev) => ({ ...prev, [key]: !prev[key] }))
  }

  return (
    <div
      id="runner-cache-panel-inventory"
      role="tabpanel"
      aria-labelledby="runner-cache-tab-inventory"
      className={css.tabPanel}
    >
      {data.Entries.length > 0 && (
        <FilterToolbar
          search={{
            value: state.search,
            onChange: onSearchChange,
            placeholder: t('runnerCache.searchPlaceholder'),
          }}
          hasActiveFilters={hasFilters}
          onClear={onClearFilters}
          liveSeconds={hasPendingPurge ? liveSeconds : undefined}
        >
          <Select
            size="small"
            aria-label={t('runnerCache.filterKind')}
            value={state.kind}
            onChange={(e) => onKindChange(e.target.value)}
          >
            <Select.Option value="">{t('runnerCache.optAllKinds')}</Select.Option>
            {kinds.map((k) => (
              <Select.Option key={k} value={k}>
                {cacheKindText(k, t)}
              </Select.Option>
            ))}
          </Select>

          <Select
            size="small"
            aria-label={t('runnerCache.filterRepo')}
            value={state.repo}
            onChange={(e) => onRepoChange(e.target.value)}
          >
            <Select.Option value="">{t('runnerCache.optAllRepos')}</Select.Option>
            {repos.map((r) => (
              <Select.Option key={r} value={r}>
                {r}
              </Select.Option>
            ))}
            {hasShared && <Select.Option value={SHARED_REPO_FILTER}>{t('runnerCache.shared')}</Select.Option>}
          </Select>

          <Select
            size="small"
            aria-label={t('runnerCache.sortBy')}
            value={state.sortBy}
            onChange={(e) => {
              if (isSortBy(e.target.value)) onSortChange(e.target.value)
            }}
          >
            <Select.Option value="size">{t('runnerCache.sortSize')}</Select.Option>
            <Select.Option value="lastUsed">{t('runnerCache.sortLastUsed')}</Select.Option>
            <Select.Option value="name">{t('runnerCache.sortName')}</Select.Option>
          </Select>

          <Select
            size="small"
            aria-label={t('runnerCache.groupBy')}
            value={state.groupBy}
            onChange={(e) => {
              if (isGroupBy(e.target.value)) onGroupChange(e.target.value)
            }}
          >
            <Select.Option value="flat">{t('runnerCache.groupFlat')}</Select.Option>
            <Select.Option value="kind">{t('runnerCache.groupKind')}</Select.Option>
            <Select.Option value="repo">{t('runnerCache.groupRepo')}</Select.Option>
          </Select>
        </FilterToolbar>
      )}

      {data.Entries.length === 0 ? (
        <Box as="section" aria-labelledby="entries-title">
          <BoxHeader title={t('runnerCache.entriesTitle')} id="entries-title" />
          <EmptyState
            icon={DatabaseIcon}
            title={t(data.Generated ? 'runnerCache.emptyTitle' : 'runnerCache.noReportTitle')}
          >
            {t(data.Generated ? 'runnerCache.emptyText' : 'runnerCache.noReportText')}
          </EmptyState>
        </Box>
      ) : filtered.length === 0 ? (
        <Box as="section" aria-labelledby="entries-title">
          <BoxHeader title={t('runnerCache.entriesTitle')} id="entries-title" />
          <EmptyState
            size="small"
            icon={SearchIcon}
            title={t('runnerCache.filteredEmptyTitle')}
            secondary={{ label: t('ui.clearFilters'), onClick: onClearFilters }}
          >
            {t('runnerCache.filteredEmptyText')}
          </EmptyState>
        </Box>
      ) : state.groupBy === 'flat' ? (
        <Box as="section" aria-labelledby="entries-title">
          <BoxHeader
            id="entries-title"
            title={
              <span className={css.headerWithCount}>
                <span>{t('runnerCache.entriesTitle')}</span>
                <CounterLabel>{filtered.length}</CounterLabel>
              </span>
            }
          >
            <span className={`${css.headerMeta ?? ''} num`}>
              {t('runnerCache.showingCount', {
                shown: filtered.length,
                count: data.Entries.length,
                size: size(filteredBytes),
              })}
            </span>
          </BoxHeader>
          <EntriesTable
            entries={filtered}
            label={t('runnerCache.entriesTitle')}
            totalBytes={data.TotalBytes}
            onQuickPurge={onQuickPurge}
          />
        </Box>
      ) : (
        <div className={css.groups}>
          {groupEntries(filtered, state.groupBy, data.TotalBytes).map((group) => {
            const groupKey = `${state.groupBy}:${group.key}`
            const title =
              state.groupBy === 'kind'
                ? cacheKindText(group.key, t)
                : group.key || t('runnerCache.shared')
            const open = !collapsedGroups[groupKey]
            return (
              <CollapsibleGroup
                key={groupKey}
                title={title}
                count={group.entries.length}
                summary={t('runnerCache.groupSummary', { size: size(group.bytes), pct: group.pctRounded })}
                open={open}
                onToggle={() => toggleGroup(groupKey)}
                label={title}
              >
                <EntriesTable
                  entries={group.entries}
                  label={title}
                  totalBytes={data.TotalBytes}
                  onQuickPurge={onQuickPurge}
                />
              </CollapsibleGroup>
            )
          })}
        </div>
      )}
    </div>
  )
}
