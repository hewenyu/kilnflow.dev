import { AlertIcon, ChevronDownIcon, ChevronRightIcon, FoldIcon, PlusIcon, SearchIcon, ServerIcon, UnfoldIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label, Select, TextInput } from '@primer/react'
import { useState } from 'react'
import { Box } from '../../components/Box'
import { EmptyState } from '../../components/EmptyState'
import { useT } from '../../i18n/locale'
import { formatSpecRange, normalizePlatformKey, providerKindLabel, scaleModeLabel } from './format'
import type { ScopedAutoscaling } from './metrics'
import { scaleModes, type AutoscalingData, type CloudTemplate } from './schema'
import type { TemplateGroupBy } from './state'
import {
  AUTO_COLLAPSE_ACCOUNT_THRESHOLD,
  activeTemplateCount,
  buildAccountBuckets,
  buildActiveByTemplate,
  buildCrossPlatformClusters,
  buildModeSummary,
  buildSpotSummary,
  filterTemplates,
  type AccountBucket,
  type PlatformCluster,
} from './templateGroups'
import { TemplateRow } from './TemplateRow'
import css from './autoscaling.module.css'
import tplCss from './templates.module.css'

export function TemplatesTab({
  data,
  scoped,
  groupBy,
  expandedGroups,
  now,
  onChangeGroupBy,
  onToggleGroup,
  onSetManyGroups,
  onAddTemplate,
  onInspectTemplate,
  onEditTemplate,
}: {
  data: AutoscalingData
  scoped: ScopedAutoscaling
  groupBy: TemplateGroupBy
  expandedGroups: Readonly<Record<string, boolean>>
  now: number
  onChangeGroupBy: (mode: TemplateGroupBy) => void
  onToggleGroup: (key: string, expanded: boolean) => void
  onSetManyGroups: (entries: readonly [string, boolean][]) => void
  onAddTemplate: () => void
  onInspectTemplate: (template: CloudTemplate) => void
  onEditTemplate: (template: CloudTemplate) => void
}) {
  const t = useT()
  const [search, setSearch] = useState('')
  const [platformFilter, setPlatformFilter] = useState('')
  const [modeFilter, setModeFilter] = useState('')
  const [spotFilter, setSpotFilter] = useState<'all' | 'spot' | 'ondemand'>('all')
  const [onlyAlerts, setOnlyAlerts] = useState(false)

  const availablePlatforms = [...new Set(scoped.templates.map((tpl) => normalizePlatformKey(tpl.Platforms)))].sort()
  const effectivePlatform = availablePlatforms.includes(platformFilter) ? platformFilter : ''
  const hasActiveFilter =
    search.trim() !== '' || effectivePlatform !== '' || modeFilter !== '' || spotFilter !== 'all' || onlyAlerts

  const filtered = filterTemplates(
    scoped.templates,
    { query: search, platform: effectivePlatform, mode: modeFilter, spot: spotFilter, onlyAlerts },
    now,
  )
  const activeMap = buildActiveByTemplate(scoped.instances)

  const accountBuckets = groupBy === 'provider' ? buildAccountBuckets(filtered, data.Providers, activeMap, now) : []
  const crossPlatformClusters = groupBy === 'platform' ? buildCrossPlatformClusters(filtered, activeMap, now) : []

  const isClusterOpen = (key: string) => (hasActiveFilter ? true : (expandedGroups[key] ?? false))
  const isAccountOpen = (bucket: AccountBucket, idx: number, total: number) => {
    if (hasActiveFilter || total <= 1) return true
    if (Object.hasOwn(expandedGroups, bucket.accountKey)) return Boolean(expandedGroups[bucket.accountKey])
    if (total > AUTO_COLLAPSE_ACCOUNT_THRESHOLD && idx > 0 && bucket.alertCount === 0) return false
    return true
  }

  const visibleClusterKeys =
    groupBy === 'provider'
      ? accountBuckets.flatMap((b) => b.clusters.map((c) => c.key))
      : crossPlatformClusters.map((c) => c.key)
  const visibleAccountKeys = groupBy === 'provider' ? accountBuckets.map((b) => b.accountKey) : []
  const allExpanded = visibleClusterKeys.length > 0 && visibleClusterKeys.every((k) => isClusterOpen(k))

  const toggleExpandAll = () => {
    const target = !allExpanded
    const entries: [string, boolean][] = [
      ...visibleClusterKeys.map((k): [string, boolean] => [k, target]),
      ...(target ? visibleAccountKeys.map((k): [string, boolean] => [k, true]) : []),
    ]
    onSetManyGroups(entries)
  }

  const clearFilters = () => {
    setSearch('')
    setPlatformFilter('')
    setModeFilter('')
    setSpotFilter('all')
    setOnlyAlerts(false)
  }

  const renderPlatformCluster = (cluster: PlatformCluster, showProviderBadge: boolean) => {
    const open = isClusterOpen(cluster.key)
    return (
      <div key={cluster.key} className={tplCss.platformCluster}>
        <button
          type="button"
          className={tplCss.clusterHeader}
          aria-expanded={open}
          onClick={() => onToggleGroup(cluster.key, !open)}
        >
          <span className={tplCss.clusterLeft}>
            {open ? <ChevronDownIcon size={16} aria-hidden /> : <ChevronRightIcon size={16} aria-hidden />}
            <span className={`${tplCss.clusterPlatform} mono`}>{cluster.platformKey}</span>
            <span className={tplCss.clusterStat}>{t('autoscaling.templateCountLabel', { count: cluster.templates.length })}</span>
            <span className={`${tplCss.clusterSpec} num`}>{formatSpecRange(cluster.templates)}</span>
          </span>
          <span className={tplCss.clusterRight}>
            {showProviderBadge &&
              cluster.kinds.map((k) => (
                <Label key={k} variant="secondary">
                  {providerKindLabel(k, t)}
                </Label>
              ))}
            <span className={tplCss.clusterMuted}>{buildModeSummary(cluster.templates, t)}</span>
            <span className={tplCss.clusterMuted}>{buildSpotSummary(cluster.templates, t)}</span>
            {cluster.activeInstances > 0 && (
              <Label variant="success">{t('autoscaling.activeCountChip', { count: cluster.activeInstances })}</Label>
            )}
            {cluster.alertCount > 0 && (
              <Label variant="attention">{t('autoscaling.clusterAlertBadge', { count: cluster.alertCount })}</Label>
            )}
          </span>
        </button>

        {open && (
          <div className={tplCss.clusterBody}>
            {cluster.templates.map((tpl) => (
              <TemplateRow
                key={tpl.ID}
                template={tpl}
                showProviderBadge={showProviderBadge}
                activeInstanceCount={activeTemplateCount(activeMap, tpl)}
                now={now}
                onInspect={onInspectTemplate}
                onEdit={onEditTemplate}
              />
            ))}
          </div>
        )}
      </div>
    )
  }

  return (
    <div id="autoscaling-panel-templates" role="tabpanel" aria-labelledby="autoscaling-tab-templates" className={css.tabPanel}>
      <div className={css.toolbar} role="region" aria-label={t('autoscaling.templatesToolbarLabel')}>
        <div className={css.searchBox}>
          <TextInput
            size="small"
            block
            leadingVisual={SearchIcon}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder={t('autoscaling.searchTemplatesPlaceholder')}
            aria-label={t('autoscaling.searchTemplatesPlaceholder')}
          />
        </div>

        <Select
          size="small"
          value={effectivePlatform}
          onChange={(e) => setPlatformFilter(e.target.value)}
          aria-label={t('autoscaling.filterPlatform')}
        >
          <Select.Option value="">{t('autoscaling.filterAllPlatforms')}</Select.Option>
          {availablePlatforms.map((plat) => (
            <Select.Option key={plat} value={plat}>
              {plat}
            </Select.Option>
          ))}
        </Select>

        <Select
          size="small"
          value={modeFilter}
          onChange={(e) => setModeFilter(e.target.value)}
          aria-label={t('autoscaling.filterScaleMode')}
        >
          <Select.Option value="">{t('autoscaling.filterAllModes')}</Select.Option>
          {scaleModes.map((m) => (
            <Select.Option key={m} value={m}>
              {scaleModeLabel(m, t)}
            </Select.Option>
          ))}
        </Select>

        <Select
          size="small"
          value={spotFilter}
          onChange={(e) => setSpotFilter(e.target.value === 'spot' || e.target.value === 'ondemand' ? e.target.value : 'all')}
          aria-label={t('autoscaling.filterBilling')}
        >
          <Select.Option value="all">{t('autoscaling.filterAllBilling')}</Select.Option>
          <Select.Option value="spot">{t('runnerType.spot')}</Select.Option>
          <Select.Option value="ondemand">{t('autoscaling.onDemand')}</Select.Option>
        </Select>

        <Button
          type="button"
          size="small"
          leadingVisual={AlertIcon}
          variant={onlyAlerts ? 'primary' : 'default'}
          aria-pressed={onlyAlerts}
          onClick={() => setOnlyAlerts((v) => !v)}
        >
          {t('autoscaling.filterOnlyAlerts')}
        </Button>

        <div className={css.toolbarSpacer} />

        <div className={css.modeGroup} role="group" aria-label={t('autoscaling.groupByLabel')}>
          <Button
            type="button"
            size="small"
            variant={groupBy === 'provider' ? 'primary' : 'default'}
            aria-pressed={groupBy === 'provider'}
            onClick={() => onChangeGroupBy('provider')}
          >
            {t('autoscaling.groupByProvider')}
          </Button>
          <Button
            type="button"
            size="small"
            variant={groupBy === 'platform' ? 'primary' : 'default'}
            aria-pressed={groupBy === 'platform'}
            onClick={() => onChangeGroupBy('platform')}
          >
            {t('autoscaling.groupByPlatform')}
          </Button>
        </div>

        {visibleClusterKeys.length > 0 && !hasActiveFilter && (
          <Button
            type="button"
            size="small"
            leadingVisual={allExpanded ? FoldIcon : UnfoldIcon}
            onClick={toggleExpandAll}
          >
            {t(allExpanded ? 'autoscaling.collapseAll' : 'autoscaling.expandAll')}
          </Button>
        )}

        <Button
          type="button"
          size="small"
          variant={data.Providers.length > 0 && data.Templates.length === 0 ? 'primary' : 'default'}
          leadingVisual={PlusIcon}
          disabled={data.Providers.length === 0}
          onClick={onAddTemplate}
        >
          {t('autoscaling.addTemplate')}
        </Button>
      </div>

      {filtered.length === 0 ? (
        <Box>
          {hasActiveFilter ? (
            <div className={css.emptyWithAction}>
              <EmptyState icon={SearchIcon} title={t('autoscaling.templatesNoMatchTitle')}>
                {t('autoscaling.templatesNoMatchText')}
              </EmptyState>
              <Button type="button" size="small" onClick={clearFilters}>
                {t('autoscaling.clearFilters')}
              </Button>
            </div>
          ) : (
            <EmptyState icon={ServerIcon} title={t('autoscaling.templatesEmptyTitle')}>
              {t(data.Providers.length === 0 ? 'autoscaling.templatesNeedProvider' : 'autoscaling.templatesEmptyText')}
            </EmptyState>
          )}
        </Box>
      ) : groupBy === 'provider' ? (
        accountBuckets.map((bucket, idx) => {
          const singleAccount = accountBuckets.length === 1
          const open = isAccountOpen(bucket, idx, accountBuckets.length)
          return (
            <Box key={bucket.accountKey} as="section" aria-label={bucket.providerName}>
              {!singleAccount && (
                <button
                  type="button"
                  className={tplCss.groupToggleHeader}
                  aria-expanded={open}
                  onClick={() => onToggleGroup(bucket.accountKey, !open)}
                >
                  <span className={tplCss.groupToggleTitle}>
                    {open ? <ChevronDownIcon size={16} aria-hidden /> : <ChevronRightIcon size={16} aria-hidden />}
                    <span>{bucket.providerName}</span>
                    <Label variant="accent">{providerKindLabel(bucket.providerKind, t)}</Label>
                    {bucket.provider && (
                      <Label variant={bucket.provider.Enabled ? 'success' : 'secondary'}>
                        {t(bucket.provider.Enabled ? 'autoscaling.enabled' : 'autoscaling.disabled')}
                      </Label>
                    )}
                    <CounterLabel>{bucket.templateCount}</CounterLabel>
                  </span>
                  <span className={tplCss.clusterRight}>
                    {bucket.provider && (
                      <span className={`${tplCss.clusterMuted} num`}>
                        {t('autoscaling.activeCapRatio', { active: bucket.activeInstances, max: bucket.provider.MaxInstances })}
                      </span>
                    )}
                    {bucket.alertCount > 0 && (
                      <Label variant="attention">{t('autoscaling.clusterAlertBadge', { count: bucket.alertCount })}</Label>
                    )}
                  </span>
                </button>
              )}
              {open && bucket.clusters.map((cluster) => renderPlatformCluster(cluster, false))}
            </Box>
          )
        })
      ) : (
        <Box as="section" aria-label={t('autoscaling.groupByPlatform')}>
          {crossPlatformClusters.map((cluster) => renderPlatformCluster(cluster, true))}
        </Box>
      )}
    </div>
  )
}
