import { DatabaseIcon, HistoryIcon, ServerIcon, TrashIcon, XIcon } from '@primer/octicons-react'
import { Button, LinkButton, ProgressBar } from '@primer/react'
import { useState } from 'react'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { AttentionBox, type AttentionItem } from '../components/AttentionBox'
import { Callout } from '../components/Callout'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { PageHeader } from '../components/PageHeader'
import { SubTabs, type SubTabItem } from '../components/SubTabs'
import { Ago } from '../components/Time'
import { Trans, useT } from '../i18n/locale'
import { isEmpty } from '../i18n/messages'
import { size } from '../lib/format'
import { useSessionState } from '../lib/sessionState'
import { HistoryTab } from './runner_cache/HistoryTab'
import { InventoryTab } from './runner_cache/InventoryTab'
import { PurgeTab } from './runner_cache/PurgeTab'
import {
  cacheKindText,
  runnerCacheSchema,
  scopeText,
  type Entry,
  type RunnerCacheData,
} from './runner_cache/schema'
import {
  buildCategoryBreakdown,
  buildScopeDraft,
  CACHE_STORAGE_KEY,
  defaultCacheUIState,
  diskMetrics,
  parseCacheUIState,
  reconcileCacheUIState,
  type CacheGroupBy,
  type CacheSortBy,
  type CacheTab,
  type CategorySlice,
  type PurgeScopeDraft,
} from './runner_cache/state'
import css from './runner_cache/runner_cache.module.css'

export { cacheKindText, scopeText } from './runner_cache/schema'

function kindToneClass(kind: string): string {
  switch (kind) {
    case 'toolcache':
      return css.kindAccent ?? ''
    case 'runtime':
      return css.kindDone ?? ''
    case 'git':
      return css.kindSuccess ?? ''
    case 'image':
      return css.kindAttention ?? ''
    case 'cas':
      return css.kindSevere ?? ''
    default:
      return css.kindNeutral ?? ''
  }
}

function CategoryBreakdown({
  slices,
  activeKind,
  onSelectKind,
}: {
  slices: readonly CategorySlice[]
  activeKind: string
  onSelectKind: (kind: string) => void
}) {
  const t = useT()
  if (slices.length === 0) return null

  return (
    <section className={css.breakdown} aria-label={t('runnerCache.breakdownLabel')}>
      <div className={css.breakdownHead}>
        <span className={css.breakdownTitle}>{t('runnerCache.breakdownLabel')}</span>
        {activeKind && (
          <Button type="button" size="small" variant="invisible" leadingVisual={XIcon} onClick={() => onSelectKind('')}>
            {t('runnerCache.breakdownClear')}
          </Button>
        )}
      </div>
      <div className={css.breakdownTrack} aria-hidden="true">
        {slices
          .filter((s) => s.bytes > 0)
          .map((slice) => {
            const label = t('runnerCache.breakdownItem', {
              kind: cacheKindText(slice.kind, t),
              size: size(slice.bytes),
              pct: slice.pctRounded,
            })
            const dimmed = activeKind !== '' && activeKind !== slice.kind
            return (
              <span
                key={slice.kind}
                className={`${css.breakdownSeg ?? ''} ${kindToneClass(slice.kind)} ${dimmed ? (css.breakdownSegDim ?? '') : ''}`}
                style={{ width: `${slice.pct.toFixed(2)}%` }}
                title={label}
                onClick={() => onSelectKind(activeKind === slice.kind ? '' : slice.kind)}
              />
            )
          })}
      </div>
      <div className={css.breakdownLegend}>
        {slices.map((slice) => {
          const active = activeKind === slice.kind
          return (
            <button
              key={slice.kind}
              type="button"
              className={`${css.legendBtn ?? ''} ${active ? (css.legendBtnActive ?? '') : ''}`}
              aria-pressed={active}
              onClick={() => onSelectKind(active ? '' : slice.kind)}
            >
              <span className={`${css.legendDot ?? ''} ${kindToneClass(slice.kind)}`} aria-hidden />
              <span>{cacheKindText(slice.kind, t)}</span>
              <span className={css.legendMeta}>{`${size(slice.bytes)} (${slice.pctRounded}%)`}</span>
            </button>
          )
        })}
      </div>
    </section>
  )
}

function RunnerCache({ data, env }: PageProps<RunnerCacheData>) {
  const t = useT()
  const admin = env.Session?.Admin ?? false
  const r = data.Runner
  const canPurge = admin && !r.Revoked
  const pendingPurges = data.Purges.filter((p) => p.State === 'pending')
  useLive(pendingPurges.length > 0)

  const [persisted, setPersisted] = useSessionState(CACHE_STORAGE_KEY, defaultCacheUIState(), parseCacheUIState)
  const [userPickedTab, setUserPickedTab] = useState<CacheTab | null>(null)
  const [draftScope, setDraftScope] = useState<PurgeScopeDraft | null>(null)

  const previewSig = data.Preview
    ? `${data.Repo}|${data.KindsPicked.join(',')}|${data.Domain}|${isEmpty(data.Preview.Error) ? 'ok' : 'err'}`
    : null
  const [lastPreviewSig, setLastPreviewSig] = useState<string | null>(previewSig)
  if (previewSig !== lastPreviewSig) {
    setLastPreviewSig(previewSig)
    if (previewSig !== null) {
      setUserPickedTab(null)
      setDraftScope(null)
    }
  }

  const autoActivatePurge = data.Preview !== null && userPickedTab === null
  const baseState = userPickedTab !== null ? { ...persisted, tab: userPickedTab } : persisted
  const state = reconcileCacheUIState(baseState, data, canPurge, autoActivatePurge)

  const selectTab = (tab: CacheTab) => {
    setUserPickedTab(tab)
    setPersisted((prev) => ({ ...prev, tab }))
  }

  const setSearch = (search: string) => setPersisted((prev) => ({ ...prev, search }))
  const setKind = (kind: string) => setPersisted((prev) => ({ ...prev, kind }))
  const setRepo = (repo: string) => setPersisted((prev) => ({ ...prev, repo }))
  const setSortBy = (sortBy: CacheSortBy) => setPersisted((prev) => ({ ...prev, sortBy }))
  const setGroupBy = (groupBy: CacheGroupBy) => setPersisted((prev) => ({ ...prev, groupBy }))
  const clearFilters = () => setPersisted((prev) => ({ ...prev, search: '', kind: '', repo: '' }))

  const selectBreakdownKind = (kind: string) => {
    setUserPickedTab('inventory')
    setPersisted((prev) => ({ ...prev, tab: 'inventory', kind }))
  }

  const handleQuickPurge = (entry: Entry) => {
    setDraftScope(buildScopeDraft(entry, data))
    selectTab('purge')
  }

  const breakdown = buildCategoryBreakdown(data.Entries, data.TotalBytes)
  const gc = data.GC
  const gcFailures = gc?.Failures ?? []
  const failedPurges = data.Purges.filter((p) => p.Failures.length > 0)
  const totalFailures = gcFailures.length + failedPurges.reduce((sum, p) => sum + p.Failures.length, 0)

  const attentionItems: AttentionItem[] = []
  for (const p of pendingPurges) {
    attentionItems.push({
      key: `pending-${p.ID}`,
      severity: 'attention',
      badge: t('runnerCache.badgePendingPurge'),
      title: `#${p.ID} · ${scopeText(p.Repo, p.Kinds, p.Domain, t)}`,
      detail: t('runnerCache.purgePending'),
      action: (
        <Button type="button" size="small" onClick={() => selectTab('history')}>
          {t('runnerCache.viewHistory')}
        </Button>
      ),
    })
  }
  if (gcFailures.length > 0) {
    const first = gcFailures[0]
    attentionItems.push({
      key: 'gc-failures',
      severity: 'danger',
      badge: t('runnerCache.badgeGCFailed'),
      title: t('runnerCache.gcFailureSummary', { count: gcFailures.length }),
      detail: first ? `${first.Path || first.Kind}${t('runnerCache.colon')}${first.Error}` : undefined,
      action: (
        <Button type="button" size="small" onClick={() => selectTab('history')}>
          {t('runnerCache.viewHistory')}
        </Button>
      ),
    })
  }
  for (const p of failedPurges) {
    const first = p.Failures[0]
    attentionItems.push({
      key: `purge-fail-${p.ID}`,
      severity: 'danger',
      badge: t('runnerCache.badgePurgeFailed'),
      title: t('runnerCache.purgeFailureSummary', { id: p.ID, count: p.Failures.length }),
      detail: first ? `${first.Path || first.Kind}${t('runnerCache.colon')}${first.Error}` : undefined,
      action: (
        <Button type="button" size="small" onClick={() => selectTab('history')}>
          {t('runnerCache.viewHistory')}
        </Button>
      ),
    })
  }

  const kpiItems: KpiItem[] = [
    {
      key: 'total',
      label: t('runnerCache.total'),
      value: data.Generated ? size(data.TotalBytes) : '—',
      sub: data.Generated ? (
        <>
          {t('runnerCache.totalItems', { count: data.Entries.length })} ·{' '}
          <Trans id="runnerCache.generated" tags={{ ago: () => <Ago t={data.Generated} /> }} />
        </>
      ) : (
        t('runnerCache.notReported')
      ),
    },
  ]

  if (data.DiskTotal > 0) {
    const dm = diskMetrics(data.DiskFree, data.DiskTotal)
    kpiItems.push({
      key: 'disk',
      label: t('runnerCache.kpiDiskFree'),
      value: size(data.DiskFree),
      tone: dm.tone,
      progress: (
        <ProgressBar
          progress={dm.usedPct}
          barSize="small"
          bg={dm.tone === 'danger' ? 'danger.emphasis' : dm.tone === 'warn' ? 'attention.emphasis' : 'success.emphasis'}
          aria-label={t('runnerCache.diskValue', { free: size(data.DiskFree), total: size(data.DiskTotal) })}
        />
      ),
      sub: t('runnerCache.kpiDiskSub', { pct: dm.freePct, total: size(data.DiskTotal) }),
    })
  }

  const largest = breakdown[0]
  kpiItems.push({
    key: 'largest',
    label: t('runnerCache.kpiLargest'),
    value: largest ? cacheKindText(largest.kind, t) : '—',
    sub: largest
      ? t('runnerCache.kpiLargestSub', {
          size: size(largest.bytes),
          pct: largest.pctRounded,
          count: largest.count,
        })
      : t('runnerCache.emptyTitle'),
    active: largest !== undefined && state.tab === 'inventory' && state.kind === largest.kind,
    onClick: largest ? () => selectBreakdownKind(state.kind === largest.kind ? '' : largest.kind) : undefined,
  })

  kpiItems.push({
    key: 'activity',
    label: t('runnerCache.kpiActivity'),
    value:
      pendingPurges.length > 0
        ? t('runnerCache.kpiPending', { count: pendingPurges.length })
        : totalFailures > 0
          ? t('runnerCache.kpiFailures', { count: totalFailures })
          : gc
            ? size(gc.RemovedBytes)
            : '—',
    tone:
      totalFailures > 0
        ? 'danger'
        : pendingPurges.length > 0
          ? 'warn'
          : gc
            ? 'ok'
            : 'default',
    sub:
      pendingPurges.length > 0 && totalFailures > 0
        ? t('runnerCache.kpiFailures', { count: totalFailures })
        : gc
          ? (
            <>
              <Trans id="runnerCache.gcAt" tags={{ ago: () => <Ago t={gc.At} /> }} />
              {t('runnerCache.removed', { count: gc.Removed, size: size(gc.RemovedBytes) })}
            </>
          )
          : t('runnerCache.kpiGCNone'),
    active: state.tab === 'history',
    onClick: () => selectTab('history'),
  })

  const tabs: SubTabItem<CacheTab>[] = [
    {
      id: 'inventory',
      label: t('runnerCache.tabInventory'),
      icon: DatabaseIcon,
      count: data.Entries.length,
    },
  ]
  if (canPurge) {
    tabs.push({
      id: 'purge',
      label: t('runnerCache.tabPurge'),
      icon: TrashIcon,
      count: data.Preview && isEmpty(data.Preview.Error) ? data.Preview.Matched.length : undefined,
      alertTone: data.Preview && !isEmpty(data.Preview.Error) ? 'danger' : undefined,
    })
  }
  tabs.push({
    id: 'history',
    label: t('runnerCache.tabHistory'),
    icon: HistoryIcon,
    count: pendingPurges.length > 0 ? pendingPurges.length : undefined,
    alertTone: totalFailures > 0 ? 'danger' : pendingPurges.length > 0 ? 'attention' : undefined,
  })

  const detailHref = r.URL || `/runners/detail/${encodeURIComponent(r.Name)}`

  return (
    <div className={css.page}>
      <nav className={css.crumbs} aria-label={t('nav.breadcrumb')}>
        <a href="/runners">{t('nav.runners')}</a>
        <span aria-hidden>/</span>
        <a href={detailHref}>{r.Name}</a>
        <span aria-hidden>/</span>
        <span>{t('runner.cache')}</span>
      </nav>

      <PageHeader
        title={t('runnerCache.title', { name: r.Name })}
        description={t('runnerCache.description')}
        actions={
          <>
            {canPurge && (
              <Button
                type="button"
                variant="primary"
                leadingVisual={TrashIcon}
                onClick={() => selectTab('purge')}
              >
                {t('runnerCache.purgeTitle')}
              </Button>
            )}
            <LinkButton href={detailHref} leadingVisual={ServerIcon}>
              {t('runnerCache.runnerDetail')}
            </LinkButton>
          </>
        }
      />

      {r.Revoked && (
        <Callout tone="warning" title={t('runnerConn.revoked')}>
          {t('runnerCache.revoked', { name: r.Name })}
        </Callout>
      )}

      <AttentionBox title={t('runnerCache.attentionTitle')} items={attentionItems} />

      <KpiDeck items={kpiItems} label={t('runnerCache.kpiLabel')} columns={kpiItems.length === 3 ? 3 : 4} />

      {data.TotalBytes > 0 && (
        <CategoryBreakdown slices={breakdown} activeKind={state.kind} onSelectKind={selectBreakdownKind} />
      )}

      <SubTabs
        tabs={tabs}
        active={state.tab}
        onChange={selectTab}
        label={t('runnerCache.tabsLabel')}
        idPrefix="runner-cache"
      />

      {state.tab === 'inventory' && (
        <InventoryTab
          data={data}
          state={state}
          hasPendingPurge={pendingPurges.length > 0}
          onSearchChange={setSearch}
          onKindChange={setKind}
          onRepoChange={setRepo}
          onSortChange={setSortBy}
          onGroupChange={setGroupBy}
          onClearFilters={clearFilters}
          onQuickPurge={canPurge ? handleQuickPurge : undefined}
        />
      )}

      {state.tab === 'purge' && canPurge && (
        <PurgeTab data={data} draftScope={draftScope} onClearDraft={() => setDraftScope(null)} />
      )}

      {state.tab === 'history' && <HistoryTab data={data} />}

      {!admin && <p className={css.muted}>{t('runnerCache.needAdmin')}</p>}
    </div>
  )
}

export default definePage(runnerCacheSchema, RunnerCache)
