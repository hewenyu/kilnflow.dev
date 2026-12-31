import { FoldIcon, PlusIcon, QuestionIcon, SearchIcon, ServerIcon, UnfoldIcon } from '@primer/octicons-react'
import { Button, IconButton, LinkButton, Select } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { useRouter } from '../app/router'
import { Box } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../components/FilterToolbar'
import { PageHeader } from '../components/PageHeader'
import {
  bootingElasticSchema,
  runnerCountsSchema,
  runnerViewSchema,
  type RunnerView,
  type TFn,
} from '../components/RunnerSchema'
import { useT, useText } from '../i18n/locale'
import { list, textSchema } from '../lib/envelope'
import {
  collectAvailablePlatforms,
  collectAvailablePools,
  computeFleetMetrics,
  filterRunners,
  groupRunners,
  isGroupExpanded,
  runnerURL,
  runnersURL,
  type RunnerGroupBy,
  type RunnerKindFilter,
  type RunnerScope,
} from './runners/metrics'
import { RunnerListView } from './runners/RunnerGroups'
import { RunnerHelpDialog } from './runners/RunnerHelpDialog'
import { RunnerInspectorDialog } from './runners/RunnerInspectorDialog'
import { RunnerConfirmDialog, useRunnerUndrain, type RunnerConfirmOp } from './runners/RunnerOpDialogs'
import { RunnersSummary } from './runners/RunnersSummary'
import { serverStateToScope, useRunnersUIState } from './runners/state'
import css from './runners/runners.module.css'

export { runnerURL, runnersURL }

const schema = z.object({
  Runners: list(runnerViewSchema),
  Counts: runnerCountsSchema,
  State: z.string(),
  Pool: z.string(),
  States: list(z.object({ Value: z.string(), Label: textSchema })),
  Pools: list(z.string()),
  Self: z.string(),
  Now: z.string(),
  OfflineAfter: z.number(),
  LeaseTTL: z.number(),
  LongPoll: z.number(),
  Filtered: z.boolean(),
  StateLabel: textSchema,
  BootingElastic: list(bootingElasticSchema).optional().default([]),
})
type Data = z.infer<typeof schema>

function isKindFilter(v: string): v is RunnerKindFilter {
  return v === 'all' || v === 'persistent' || v === 'ephemeral'
}

function isGroupBy(v: string): v is RunnerGroupBy {
  return v === 'pool' || v === 'flat' || v === 'platform'
}

function Runners({ data, env }: PageProps<Data>) {
  useLive(true)
  const t = useT()
  const text = useText()
  const { navigate } = useRouter()
  const admin = env.Session?.Admin ?? false
  const c = data.Counts

  const {
    state: ui,
    setScope,
    setSearch,
    setPool,
    setPlatform,
    setKind,
    setGroupBy,
    setGroupExpanded,
    setManyGroupsExpanded,
    resetFilters,
  } = useRunnersUIState(data)

  const [helpOpen, setHelpOpen] = useState(false)
  const [inspectedID, setInspectedID] = useState<number | null>(null)
  const [confirmOp, setConfirmOp] = useState<{ runnerID: number; op: RunnerConfirmOp } | null>(null)
  const [filterExpanded, setFilterExpanded] = useState<{ sig: string; map: Record<string, boolean> }>({
    sig: '',
    map: {},
  })
  const { busy: undrainBusy, undrain } = useRunnerUndrain()

  const metrics = computeFleetMetrics(data.Runners, c, data.BootingElastic)
  const availablePools = collectAvailablePools(data.Pools, data.Runners)
  const availablePlatforms = collectAvailablePlatforms(data.Runners)
  const hasEphemeral = data.Runners.some((r) => r.Ephemeral)
  const hasPersistent = data.Runners.some((r) => !r.Ephemeral)
  const showKindSelect = (hasEphemeral && hasPersistent) || ui.kind !== 'all'

  const filtered = filterRunners(data.Runners, {
    scope: ui.scope,
    search: ui.search,
    pool: ui.pool,
    platform: ui.platform,
    kind: ui.kind,
  })

  const defaultScope = serverStateToScope(data.State) ?? 'active'
  const hasClientFilters =
    ui.search.trim() !== '' ||
    ui.pool !== data.Pool ||
    ui.platform !== '' ||
    ui.kind !== 'all' ||
    ui.scope !== defaultScope
  const forceExpandGroups =
    ui.search.trim() !== '' ||
    ui.pool !== '' ||
    ui.platform !== '' ||
    ui.kind !== 'all' ||
    ui.scope === 'busy' ||
    ui.scope === 'attention' ||
    ui.scope === 'revoked'

  const filterSig = `${ui.scope}|${ui.search.trim().toLowerCase()}|${ui.pool}|${ui.platform}|${ui.kind}`
  const activeExpandedMap = forceExpandGroups
    ? filterExpanded.sig === filterSig
      ? filterExpanded.map
      : {}
    : ui.expandedGroups

  const toggleGroup = (key: string, nextOpen: boolean) => {
    if (forceExpandGroups) {
      setFilterExpanded((prev) => ({
        sig: filterSig,
        map: { ...(prev.sig === filterSig ? prev.map : {}), [key]: nextOpen },
      }))
      return
    }
    setGroupExpanded(key, nextOpen)
  }

  const setAllGroupsOpen = (entries: readonly [string, boolean][]) => {
    if (forceExpandGroups) {
      setFilterExpanded((prev) => {
        const next = { ...(prev.sig === filterSig ? prev.map : {}) }
        for (const [k, v] of entries) next[k] = v
        return { sig: filterSig, map: next }
      })
      return
    }
    setManyGroupsExpanded(entries)
  }

  const groups = ui.groupBy === 'flat' ? [] : groupRunners(filtered, ui.groupBy)
  const allExpanded =
    groups.length > 0 && groups.every((g) => isGroupExpanded(g, groups.length, activeExpandedMap, forceExpandGroups))

  const handleScopeChange = (nextScope: RunnerScope) => {
    setScope(nextScope)
    if (data.State !== '') {
      void navigate(runnersURL('', data.Pool))
    }
  }

  const handlePoolChange = (nextPool: string) => {
    setPool(nextPool)
    if (data.Pool !== '' && data.Pool !== nextPool) {
      void navigate(runnersURL(data.State, ''))
    }
  }

  const handleClearFilters = () => {
    resetFilters()
    if (data.Filtered) {
      void navigate('/runners')
    }
  }

  const handleUndrain = (name: string) => {
    undrain(name, { state: data.State, pool: data.Pool })
  }

  const handleRequestOp = (runner: RunnerView, op: RunnerConfirmOp) => {
    setInspectedID(null)
    setConfirmOp({ runnerID: runner.ID, op })
  }

  const inspectedRunner = inspectedID !== null ? (data.Runners.find((r) => r.ID === inspectedID) ?? null) : null
  const confirmRunner = confirmOp !== null ? (data.Runners.find((r) => r.ID === confirmOp.runnerID) ?? null) : null

  const scopePills: FilterPill<RunnerScope>[] = [
    { value: 'active', label: t('runnersPage.scopeActive'), count: metrics.activeTotal },
    {
      value: 'busy',
      label: t('runnersPage.scopeBusy'),
      count: metrics.busyRunners,
      tone: metrics.busyRunners > 0 ? 'accent' : 'default',
    },
    {
      value: 'attention',
      label: t('runnersPage.scopeAttention'),
      count: metrics.attentionRunners,
      tone: metrics.upgradeFailedCount > 0 ? 'danger' : metrics.attentionRunners > 0 ? 'warn' : 'default',
    },
    { value: 'all', label: t('runnersPage.scopeAll'), count: data.Filtered ? data.Runners.length : c.Total },
    {
      value: 'revoked',
      label: t('runnersPage.scopeRevoked'),
      count: data.Filtered ? metrics.revokedInList : c.Revoked,
      tone: c.Revoked > 0 ? 'danger' : 'default',
    },
  ]

  const hasAnyRunners = c.Total > 0 || data.Runners.length > 0 || data.BootingElastic.length > 0 || data.Filtered

  return (
    <div className={css.page}>
      <PageHeader
        title={t('runners.title')}
        description={t('runners.description')}
        actions={
          <>
            <IconButton
              icon={QuestionIcon}
              variant="invisible"
              aria-label={t('runners.helpSummary')}
              onClick={() => setHelpOpen(true)}
            />
            {admin && (
              <>
                <LinkButton href="/settings/runner-upgrade">{t('runners.upgradeSettings')}</LinkButton>
                <LinkButton href="/runners/new" variant="primary" leadingVisual={PlusIcon}>
                  {t('runners.register')}
                </LinkButton>
              </>
            )}
          </>
        }
      />

      {hasAnyRunners && (
        <RunnersSummary
          runners={data.Runners}
          counts={c}
          bootingElastic={data.BootingElastic}
          metrics={metrics}
          scope={ui.scope}
          filtered={data.Filtered}
          admin={admin}
          onScopeChange={handleScopeChange}
          onKindChange={setKind}
          onInspect={setInspectedID}
        />
      )}

      {data.Filtered && (
        <div className={css.filteredBar}>
          <span>{filteredText(data, t, text(data.StateLabel))}</span>
          <a href="/runners" onClick={resetFilters}>
            {t('runners.clearFilter')}
          </a>
        </div>
      )}

      {!hasAnyRunners ? (
        <Box>
          <EmptyState icon={ServerIcon} title={t('runners.emptyTitle')}>
            {t('runners.emptyText')}
            {admin ? '' : t('runners.needAdmin')}
          </EmptyState>
        </Box>
      ) : (
        <>
          <FilterToolbar
            label={t('runnersPage.toolbarLabel')}
            search={{
              value: ui.search,
              onChange: setSearch,
              placeholder: t('runnersPage.searchPlaceholder'),
              label: t('runnersPage.searchPlaceholder'),
            }}
            pills={scopePills}
            pillsLabel={t('runnersPage.scopeLabel')}
            activePill={ui.scope}
            onPillChange={handleScopeChange}
            liveSeconds={liveSeconds}
            hasActiveFilters={!data.Filtered && hasClientFilters}
            onClear={handleClearFilters}
            clearLabel={t('runners.clearFilter')}
          >
            {(availablePools.length > 1 || ui.pool !== '') && (
              <Select
                size="small"
                value={ui.pool}
                onChange={(e) => handlePoolChange(e.target.value)}
                aria-label={t('runnersPage.filterPoolLabel')}
              >
                <Select.Option value="">{t('runners.allPools')}</Select.Option>
                {availablePools.map((p) => (
                  <Select.Option key={p} value={p}>
                    {p}
                  </Select.Option>
                ))}
              </Select>
            )}

            {(availablePlatforms.length > 1 || ui.platform !== '') && (
              <Select
                size="small"
                value={ui.platform}
                onChange={(e) => setPlatform(e.target.value)}
                aria-label={t('runnersPage.filterPlatformLabel')}
              >
                <Select.Option value="">{t('runnersPage.allPlatforms')}</Select.Option>
                {availablePlatforms.map((plat) => (
                  <Select.Option key={plat} value={plat}>
                    {plat}
                  </Select.Option>
                ))}
              </Select>
            )}

            {showKindSelect && (
              <Select
                size="small"
                value={ui.kind}
                onChange={(e) => {
                  const v = e.target.value
                  if (isKindFilter(v)) setKind(v)
                }}
                aria-label={t('runnersPage.filterKindLabel')}
              >
                <Select.Option value="all">{t('runnersPage.kindAll')}</Select.Option>
                <Select.Option value="persistent">{t('runnersPage.kindPersistent')}</Select.Option>
                <Select.Option value="ephemeral">{t('runnersPage.kindEphemeral')}</Select.Option>
              </Select>
            )}

            <Select
              size="small"
              value={ui.groupBy}
              onChange={(e) => {
                const v = e.target.value
                if (isGroupBy(v)) setGroupBy(v)
              }}
              aria-label={t('runnersPage.groupByLabel')}
            >
              <Select.Option value="pool">{t('runnersPage.groupByPool')}</Select.Option>
              <Select.Option value="flat">{t('runnersPage.groupByFlat')}</Select.Option>
              <Select.Option value="platform">{t('runnersPage.groupByPlatform')}</Select.Option>
            </Select>

            {ui.groupBy !== 'flat' && groups.length > 1 && (
              <Button
                type="button"
                size="small"
                leadingVisual={allExpanded ? FoldIcon : UnfoldIcon}
                onClick={() => {
                  const next = !allExpanded
                  setAllGroupsOpen(groups.map((g): [string, boolean] => [g.key, next]))
                }}
              >
                {t(allExpanded ? 'runnersPage.collapseAll' : 'runnersPage.expandAll')}
              </Button>
            )}
          </FilterToolbar>

          <section aria-label={t('runners.listTitle')}>
            {filtered.length === 0 ? (
              <Box>
                <EmptyState
                  icon={SearchIcon}
                  title={t('runners.emptyFiltered')}
                  secondary={
                    data.Filtered
                      ? { label: t('runners.clearFilter'), href: '/runners' }
                      : { label: t('runners.clearFilter'), onClick: handleClearFilters }
                  }
                />
              </Box>
            ) : (
              <RunnerListView
                groupBy={ui.groupBy}
                filtered={filtered}
                groups={groups}
                totalCount={c.Total}
                now={data.Now}
                liveSeconds={liveSeconds}
                admin={admin}
                serverState={data.State}
                serverPool={data.Pool}
                expandedMap={activeExpandedMap}
                forceExpand={forceExpandGroups}
                onToggleGroup={toggleGroup}
                onInspect={(item) => setInspectedID(item.ID)}
                onRequestOp={handleRequestOp}
                onUndrain={handleUndrain}
              />
            )}
          </section>
        </>
      )}

      <RunnerInspectorDialog
        runner={inspectedRunner}
        admin={admin}
        undrainBusy={undrainBusy}
        onClose={() => setInspectedID(null)}
        onRequestOp={handleRequestOp}
        onUndrain={handleUndrain}
      />

      <RunnerHelpDialog
        open={helpOpen}
        offlineAfter={data.OfflineAfter}
        leaseTTL={data.LeaseTTL}
        longPoll={data.LongPoll}
        onClose={() => setHelpOpen(false)}
      />

      <RunnerConfirmDialog
        runner={confirmRunner}
        op={confirmOp?.op ?? null}
        fields={{ state: data.State, pool: data.Pool }}
        longPoll={data.LongPoll}
        leaseTTL={data.LeaseTTL}
        onClose={() => setConfirmOp(null)}
      />
    </div>
  )
}

export function filteredText(data: Pick<Data, 'Pool' | 'Runners'>, t: TFn, state: string): string {
  const parts = [state && t('runners.filteredState', { state }), data.Pool && t('runners.filteredPool', { pool: data.Pool })].filter(Boolean)
  return t('runners.filtered', { conditions: parts.join(''), count: data.Runners.length })
}

export default definePage(schema, Runners)
