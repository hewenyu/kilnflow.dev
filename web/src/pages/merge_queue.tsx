import {
  AlertFillIcon,
  ArrowLeftIcon,
  CheckCircleFillIcon,
  GitMergeQueueIcon,
  HistoryIcon,
  RepoIcon,
  TagIcon,
} from '@primer/octicons-react'
import { ActionList, ActionMenu, Button, CounterLabel, LinkButton } from '@primer/react'
import { useState } from 'react'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { AttentionBox } from '../components/AttentionBox'
import { Box } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar } from '../components/FilterToolbar'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { PageHeader } from '../components/PageHeader'
import { SubTabs, type SubTabItem } from '../components/SubTabs'
import { Trans, useLocale, useT } from '../i18n/locale'
import { formatNumber } from '../i18n/messages'
import { ActiveQueuesTab } from './merge_queue/ActiveQueuesTab'
import { AddPRDialog } from './merge_queue/AddPRDialog'
import { AutoTagsTab } from './merge_queue/AutoTagsTab'
import { HistoryTab } from './merge_queue/HistoryTab'
import {
  collectAttentionRecords,
  computeAutoTagCounts,
  computeHistoryCounts,
  computeMetrics,
  matchesEntrySearch,
} from './merge_queue/metrics'
import { enqueuedBy, mergeQueueDataSchema, type MergeQueueData } from './merge_queue/schema'
import { buildAttentionItems } from './merge_queue/shared'
import { useMergeQueueUIState, type MergeQueueTab } from './merge_queue/state'
import css from './merge_queue/merge_queue.module.css'

export { enqueuedBy }

const codeTags = { code: (c: string) => <code>{c}</code> }

function MergeQueuePage({ data, env }: PageProps<MergeQueueData>) {
  const t = useT()
  const { locale } = useLocale()
  const admin = env.Session?.Admin ?? false
  useLive(true)

  const {
    state,
    setTab,
    setRepo,
    setSearch,
    setHistoryFilter,
    setAutoTagFilter,
    toggleGroupExpanded,
    clearGlobalFilters,
    jumpTo,
  } = useMergeQueueUIState(data)

  const [addOpen, setAddOpen] = useState(false)
  const [dismissedForm, setDismissedForm] = useState(false)
  const canAdd = admin && data.Repos.length > 0
  const dialogOpen = canAdd && (addOpen || (Boolean(data.Form?.Failed) && !dismissedForm))

  const openAddDialog = () => {
    setAddOpen(true)
    setDismissedForm(false)
  }

  const closeAddDialog = () => {
    setAddOpen(false)
    setDismissedForm(true)
  }

  const globalMetrics = computeMetrics(data.Queues)
  const attentionRecords = collectAttentionRecords(data.Queues)
  const attentionItems = buildAttentionItems(attentionRecords, data, admin, t)

  const scopedQueues =
    !data.Repo && state.repo !== '' ? data.Queues.filter((q) => q.Repo === state.repo) : data.Queues

  const scopedQueuedCount = scopedQueues.reduce(
    (sum, q) => sum + q.Queued.filter((e) => matchesEntrySearch(q.Repo, e, state.search)).length,
    0,
  )
  const scopedHistoryCounts = computeHistoryCounts(scopedQueues, state.search)
  const scopedAutoTagCounts = computeAutoTagCounts(scopedQueues, state.search)
  const scopedMetrics = computeMetrics(scopedQueues)

  const attentionParts: string[] = []
  if (globalMetrics.autoTagFailedCount > 0) {
    attentionParts.push(t('mergeQueue.countAutoTagFailed', { count: globalMetrics.autoTagFailedCount }))
  }
  if (globalMetrics.issuesFailedCount > 0) {
    attentionParts.push(t('mergeQueue.countIssuesFailed', { count: globalMetrics.issuesFailedCount }))
  }
  if (globalMetrics.conflictCount > 0) {
    attentionParts.push(t('mergeQueue.countConflicts', { count: globalMetrics.conflictCount }))
  }

  const handleAttentionKpiClick = () => {
    if (globalMetrics.autoTagFailedCount > 0) {
      jumpTo({ tab: 'autotags', autoTagFilter: 'failed', repo: '', search: '' })
    } else if (globalMetrics.issuesFailedCount > 0) {
      jumpTo({ tab: 'history', historyFilter: 'issues', repo: '', search: '' })
    } else if (globalMetrics.conflictCount > 0) {
      jumpTo({ tab: 'history', historyFilter: 'removed', repo: '', search: '' })
    }
  }

  const onAttentionFilter =
    globalMetrics.attentionCount > 0 &&
    ((state.tab === 'autotags' && state.autoTagFilter === 'failed') ||
      (state.tab === 'history' &&
        (state.historyFilter === 'issues' ||
          (globalMetrics.urgentAttentionCount === 0 && state.historyFilter === 'removed'))))

  const kpiItems: KpiItem[] = [
    {
      key: 'queued',
      label: t('mergeQueue.kpiQueued'),
      value: formatNumber(locale, globalMetrics.queuedCount),
      icon: <GitMergeQueueIcon size={16} aria-hidden />,
      tone: globalMetrics.queuedCount > 0 ? 'accent' : 'default',
      active: state.tab === 'queued',
      sub:
        globalMetrics.queuedCount > 0
          ? `${t('mergeQueue.countRepos', { count: globalMetrics.activeRepoCount })} · ${t('mergeQueue.countBranches', { count: globalMetrics.activeBranchCount })}`
          : t('mergeQueue.kpiQueuedIdle'),
      onClick: () => setTab('queued'),
    },
    {
      key: 'attention',
      label: t('mergeQueue.kpiAttention'),
      value:
        globalMetrics.attentionCount === 0
          ? t('mergeQueue.kpiAllClear')
          : formatNumber(locale, globalMetrics.attentionCount),
      icon:
        globalMetrics.attentionCount === 0 ? (
          <CheckCircleFillIcon size={16} aria-hidden />
        ) : (
          <AlertFillIcon size={16} aria-hidden />
        ),
      tone:
        globalMetrics.attentionCount === 0
          ? 'ok'
          : globalMetrics.urgentAttentionCount > 0
            ? 'danger'
            : 'warn',
      active: onAttentionFilter,
      sub: globalMetrics.attentionCount === 0 ? t('mergeQueue.kpiNoAttentionSub') : attentionParts.join(' · '),
      onClick: globalMetrics.attentionCount > 0 ? handleAttentionKpiClick : undefined,
    },
    {
      key: 'autotags',
      label: t('mergeQueue.kpiAutoTags'),
      value: formatNumber(locale, globalMetrics.autoTagTotal),
      icon: <TagIcon size={16} aria-hidden />,
      tone:
        globalMetrics.autoTagFailedCount > 0
          ? 'danger'
          : globalMetrics.autoTagInProgress > 0
            ? 'accent'
            : 'default',
      active: state.tab === 'autotags' && !onAttentionFilter,
      sub:
        globalMetrics.autoTagTotal > 0
          ? `${t('mergeQueue.countInProgress', { count: globalMetrics.autoTagInProgress })} · ${t('mergeQueue.countPlanned', { count: globalMetrics.autoTagPlanned })}`
          : t('mergeQueue.kpiAutoTagsEmpty'),
      onClick: () => jumpTo({ tab: 'autotags', autoTagFilter: 'all' }),
    },
    {
      key: 'recent',
      label: t('mergeQueue.kpiRecent'),
      value: formatNumber(locale, globalMetrics.recentTotal),
      icon: <HistoryIcon size={16} aria-hidden />,
      tone: 'default',
      active: state.tab === 'history' && !onAttentionFilter,
      sub:
        globalMetrics.recentTotal > 0
          ? `${t('mergeQueue.countMerged', { count: globalMetrics.mergedCount })} · ${t('mergeQueue.countRemoved', { count: globalMetrics.removedCount })}`
          : t('mergeQueue.kpiRecentEmpty'),
      onClick: () => jumpTo({ tab: 'history', historyFilter: 'all' }),
    },
  ]

  const tabs: SubTabItem<MergeQueueTab>[] = [
    {
      id: 'queued',
      label: t('mergeQueue.tabQueued'),
      icon: GitMergeQueueIcon,
      count: scopedQueuedCount,
    },
    {
      id: 'history',
      label: t('mergeQueue.tabHistory'),
      icon: HistoryIcon,
      count: scopedHistoryCounts.all,
      alertTone:
        scopedMetrics.issuesFailedCount > 0
          ? 'danger'
          : scopedMetrics.conflictCount > 0
            ? 'attention'
            : undefined,
    },
    {
      id: 'autotags',
      label: t('mergeQueue.tabAutoTags'),
      icon: TagIcon,
      count: scopedAutoTagCounts.all,
      alertTone: scopedMetrics.autoTagFailedCount > 0 ? 'danger' : undefined,
    },
  ]

  const hasGlobalFilter = state.search.trim() !== '' || (!data.Repo && state.repo !== '')
  const defaultAddRepo = data.Repo || state.repo || data.Repos[0] || ''

  return (
    <div className={css.page}>
      <PageHeader
        title={data.Repo ? t('mergeQueue.headingRepo', { repo: data.Repo }) : t('mergeQueue.heading')}
        description={<Trans id="mergeQueue.description" params={{ label: data.Label, seconds: liveSeconds }} tags={codeTags} />}
        actions={
          <>
            {data.Repo && (
              <LinkButton href="/merge-queue" leadingVisual={ArrowLeftIcon}>
                {t('mergeQueue.allRepos')}
              </LinkButton>
            )}
            {canAdd && (
              <Button type="button" variant="primary" leadingVisual={GitMergeQueueIcon} onClick={openAddDialog}>
                {t('mergeQueue.addAction')}
              </Button>
            )}
          </>
        }
      />

      {data.Queues.length === 0 ? (
        <Box>
          <EmptyState icon={GitMergeQueueIcon} title={t('mergeQueue.emptyTitle')}>
            <Trans id={canAdd ? 'mergeQueue.emptyTextAdmin' : 'mergeQueue.emptyText'} params={{ label: data.Label }} tags={codeTags} />
          </EmptyState>
        </Box>
      ) : (
        <>
          <KpiDeck items={kpiItems} label={t('mergeQueue.kpiLabel')} columns={4} />

          <AttentionBox
            id="mq-attention"
            title={t('mergeQueue.attentionTitle')}
            items={attentionItems}
          />

          <div className={css.chrome}>
            <FilterToolbar
              search={{
                value: state.search,
                onChange: setSearch,
                placeholder: t('mergeQueue.searchPlaceholder'),
                label: t('mergeQueue.searchLabel'),
              }}
              hasActiveFilters={hasGlobalFilter}
              onClear={clearGlobalFilters}
              liveSeconds={liveSeconds}
            >
              {!data.Repo && data.Queues.length > 1 && (
                <ActionMenu>
                  <ActionMenu.Button size="small" leadingVisual={RepoIcon} aria-label={t('mergeQueue.scopeRepoMenuLabel')}>
                    {state.repo || t('mergeQueue.scopeAllRepos', { count: data.Queues.length })}
                  </ActionMenu.Button>
                  <ActionMenu.Overlay width="medium" className={css.repoMenuOverlay}>
                    <ActionList selectionVariant="single">
                      <ActionList.Item selected={state.repo === ''} onSelect={() => setRepo('')}>
                        {t('mergeQueue.scopeAllRepos', { count: data.Queues.length })}
                        <ActionList.TrailingVisual>
                          <CounterLabel>{globalMetrics.queuedCount}</CounterLabel>
                        </ActionList.TrailingVisual>
                      </ActionList.Item>
                      <ActionList.Divider />
                      {data.Queues.map((q) => (
                        <ActionList.Item key={q.Repo} selected={state.repo === q.Repo} onSelect={() => setRepo(q.Repo)}>
                          {q.Repo}
                          <ActionList.TrailingVisual>
                            <CounterLabel>{q.Queued.length}</CounterLabel>
                          </ActionList.TrailingVisual>
                        </ActionList.Item>
                      ))}
                    </ActionList>
                  </ActionMenu.Overlay>
                </ActionMenu>
              )}
            </FilterToolbar>

            <SubTabs
              tabs={tabs}
              active={state.tab}
              onChange={setTab}
              label={t('mergeQueue.tabsLabel')}
              idPrefix="mq"
            />
          </div>

          <div
            role="tabpanel"
            id={`mq-panel-${state.tab}`}
            aria-labelledby={`mq-tab-${state.tab}`}
            className={css.tabPanel}
          >
            {state.tab === 'queued' && (
              <ActiveQueuesTab
                data={data}
                queues={scopedQueues}
                search={state.search}
                recentCount={scopedHistoryCounts.all}
                autoTagCount={scopedAutoTagCounts.all}
                expandedRepos={state.expandedRepos}
                admin={admin}
                onToggleGroup={toggleGroupExpanded}
                onClearFilters={clearGlobalFilters}
                onJumpTo={jumpTo}
                onJumpTab={setTab}
              />
            )}

            {state.tab === 'history' && (
              <HistoryTab
                data={data}
                queues={scopedQueues}
                search={state.search}
                filter={state.historyFilter}
                hasGlobalFilter={hasGlobalFilter}
                expandedRepos={state.expandedRepos}
                admin={admin}
                onFilterChange={setHistoryFilter}
                onToggleGroup={toggleGroupExpanded}
                onClearAll={() => {
                  clearGlobalFilters()
                  setHistoryFilter('all')
                }}
              />
            )}

            {state.tab === 'autotags' && (
              <AutoTagsTab
                data={data}
                queues={scopedQueues}
                search={state.search}
                filter={state.autoTagFilter}
                hasGlobalFilter={hasGlobalFilter}
                expandedRepos={state.expandedRepos}
                admin={admin}
                onFilterChange={setAutoTagFilter}
                onToggleGroup={toggleGroupExpanded}
                onClearAll={() => {
                  clearGlobalFilters()
                  setAutoTagFilter('all')
                }}
              />
            )}
          </div>
        </>
      )}

      {dialogOpen && <AddPRDialog data={data} defaultRepo={defaultAddRepo} onClose={closeAddDialog} />}
    </div>
  )
}

export default definePage(mergeQueueDataSchema, MergeQueuePage)
