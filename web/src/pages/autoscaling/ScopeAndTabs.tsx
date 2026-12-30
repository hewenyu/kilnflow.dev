import { CloudIcon, GraphIcon, PulseIcon, ServerIcon, StackIcon, XIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, Button, CounterLabel, Label } from '@primer/react'
import type { KeyboardEvent } from 'react'
import { useT } from '../../i18n/locale'
import { providerKindLabel } from './format'
import type { HealthSummary, ScopedAutoscaling } from './metrics'
import type { AutoscalingData } from './schema'
import type { AutoscalingTab, AutoscalingUIState } from './state'
import css from './autoscaling.module.css'

const tabOrder: readonly AutoscalingTab[] = ['overview', 'templates', 'providers', 'runtime', 'usage']

export function ScopeAndTabs({
  data,
  scoped,
  cloudKinds,
  health,
  state,
  onSelectTab,
  onSelectCloudKind,
  onSelectProvider,
  onClearScope,
}: {
  data: AutoscalingData
  scoped: ScopedAutoscaling
  cloudKinds: readonly string[]
  health: HealthSummary
  state: AutoscalingUIState
  onSelectTab: (tab: AutoscalingTab) => void
  onSelectCloudKind: (kind: string | null) => void
  onSelectProvider: (providerID: number | null, kind?: string | null) => void
  onClearScope: () => void
}) {
  const t = useT()

  const templateCountByProvider = new Map<number, number>()
  for (const tpl of data.Templates) {
    templateCountByProvider.set(tpl.ProviderID, (templateCountByProvider.get(tpl.ProviderID) ?? 0) + 1)
  }

  const providerCountByKind = new Map<string, number>()
  for (const p of data.Providers) {
    providerCountByKind.set(p.Kind, (providerCountByKind.get(p.Kind) ?? 0) + 1)
  }

  const menuProviders = state.cloudKind ? data.Providers.filter((p) => p.Kind === state.cloudKind) : data.Providers
  const providersByKind = new Map<string, typeof data.Providers>()
  for (const p of menuProviders) {
    const arr = providersByKind.get(p.Kind) ?? []
    arr.push(p)
    providersByKind.set(p.Kind, arr)
  }

  const accountButtonText = scoped.selectedProvider
    ? `${scoped.selectedProvider.Name} · ${providerKindLabel(scoped.selectedProvider.Kind, t)}`
    : t('autoscaling.scopeAllAccounts', { count: menuProviders.length })

  const runtimeCount = scoped.instances.length + scoped.cacheDisks.length

  const tabs: {
    id: AutoscalingTab
    label: string
    icon: typeof PulseIcon
    count?: number
    attention?: boolean
    danger?: boolean
  }[] = [
    {
      id: 'overview',
      label: t('autoscaling.tabOverview'),
      icon: PulseIcon,
      attention: health.total > 0,
      danger: health.dangerCount > 0,
    },
    {
      id: 'templates',
      label: t('autoscaling.tabTemplates'),
      icon: StackIcon,
      count: scoped.templates.length,
      attention: health.templateCount > 0,
      danger: health.items.some((i) => i.kind === 'template_error'),
    },
    {
      id: 'providers',
      label: t('autoscaling.tabProviders'),
      icon: CloudIcon,
      count: scoped.providers.length,
      attention: health.providerCount > 0,
      danger: health.providerCount > 0,
    },
    {
      id: 'runtime',
      label: t('autoscaling.tabRuntime'),
      icon: ServerIcon,
      count: runtimeCount > 0 ? runtimeCount : undefined,
      attention: health.runtimeCount > 0,
      danger: health.items.some((i) => i.kind === 'disk_error'),
    },
    {
      id: 'usage',
      label: t('autoscaling.tabUsage'),
      icon: GraphIcon,
    },
  ]

  const onTabKeyDown = (e: KeyboardEvent<HTMLButtonElement>, idx: number) => {
    let nextIdx = -1
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % tabOrder.length
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + tabOrder.length) % tabOrder.length
    else if (e.key === 'Home') nextIdx = 0
    else if (e.key === 'End') nextIdx = tabOrder.length - 1
    if (nextIdx >= 0) {
      e.preventDefault()
      const next = tabOrder[nextIdx]
      if (next) {
        onSelectTab(next)
        document.getElementById(`autoscaling-tab-${next}`)?.focus()
      }
    }
  }

  const showScopeBar = data.Providers.length > 0

  return (
    <div className={css.chrome}>
      {showScopeBar && (
        <div className={css.scopeBar} role="region" aria-label={t('autoscaling.scopeBarLabel')}>
          {cloudKinds.length >= 2 && (
            <div className={css.kindGroup} role="group" aria-label={t('autoscaling.scopeCloudKindLabel')}>
              <Button
                type="button"
                size="small"
                variant={state.cloudKind === null ? 'primary' : 'default'}
                aria-pressed={state.cloudKind === null}
                onClick={() => onSelectCloudKind(null)}
              >
                {t('autoscaling.scopeAllKinds')}
              </Button>
              {cloudKinds.map((kind) => (
                <Button
                  key={kind}
                  type="button"
                  size="small"
                  variant={state.cloudKind === kind ? 'primary' : 'default'}
                  aria-pressed={state.cloudKind === kind}
                  onClick={() => onSelectCloudKind(kind)}
                >
                  {providerKindLabel(kind, t)}
                  {(providerCountByKind.get(kind) ?? 0) > 0 && (
                    <span className={css.kindCount}>{providerCountByKind.get(kind)}</span>
                  )}
                </Button>
              ))}
            </div>
          )}

          <div className={css.scopeAccountWrap}>
            <ActionMenu>
              <ActionMenu.Button size="small" leadingVisual={CloudIcon} aria-label={t('autoscaling.scopeAccountMenuLabel')}>
                {accountButtonText}
              </ActionMenu.Button>
              <ActionMenu.Overlay width="medium" className={css.accountMenuOverlay}>
                <ActionList selectionVariant="single">
                  <ActionList.Item selected={state.providerID === null} onSelect={() => onSelectProvider(null)}>
                    {t('autoscaling.scopeAllAccounts', { count: menuProviders.length })}
                  </ActionList.Item>
                  {[...providersByKind.entries()].map(([kind, list]) => (
                    <ActionList.Group key={kind}>
                      <ActionList.GroupHeading>{providerKindLabel(kind, t)}</ActionList.GroupHeading>
                      {list.map((prov) => (
                        <ActionList.Item
                          key={prov.ID}
                          selected={state.providerID === prov.ID}
                          onSelect={() => onSelectProvider(prov.ID, prov.Kind)}
                        >
                          {prov.Name}
                          <ActionList.Description variant="inline">
                            {t(prov.Enabled ? 'autoscaling.enabled' : 'autoscaling.disabled')}
                          </ActionList.Description>
                          <ActionList.TrailingVisual>
                            <CounterLabel>{templateCountByProvider.get(prov.ID) ?? 0}</CounterLabel>
                          </ActionList.TrailingVisual>
                        </ActionList.Item>
                      ))}
                    </ActionList.Group>
                  ))}
                </ActionList>
              </ActionMenu.Overlay>
            </ActionMenu>

            {cloudKinds.length === 1 && cloudKinds[0] && (
              <Label variant="secondary">{providerKindLabel(cloudKinds[0], t)}</Label>
            )}

            {scoped.isScoped && (
              <Button type="button" size="small" variant="invisible" leadingVisual={XIcon} onClick={onClearScope}>
                {t('autoscaling.scopeClear')}
              </Button>
            )}
          </div>
        </div>
      )}

      <div className={css.tabBar} role="tablist" aria-label={t('autoscaling.tabsLabel')}>
        {tabs.map((tab, idx) => {
          const Icon = tab.icon
          const selected = state.tab === tab.id
          return (
            <button
              key={tab.id}
              id={`autoscaling-tab-${tab.id}`}
              type="button"
              role="tab"
              aria-selected={selected}
              aria-controls={`autoscaling-panel-${tab.id}`}
              tabIndex={selected ? 0 : -1}
              className={`${css.tabBtn} ${selected ? css.tabBtnActive : ''}`}
              onClick={() => onSelectTab(tab.id)}
              onKeyDown={(e) => onTabKeyDown(e, idx)}
            >
              <Icon size={16} aria-hidden />
              <span>{tab.label}</span>
              {tab.count !== undefined && <CounterLabel>{tab.count}</CounterLabel>}
              {tab.attention && (
                <span
                  className={`${css.attnDot} ${tab.danger ? css.attnDotDanger : css.attnDotWarn}`}
                  aria-label={t('autoscaling.tabHasAttention')}
                />
              )}
            </button>
          )
        })}
      </div>
    </div>
  )
}
