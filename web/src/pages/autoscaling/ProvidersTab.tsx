import { ChevronDownIcon, ChevronRightIcon, CloudIcon, PencilIcon, PlusIcon, SyncIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label } from '@primer/react'
import { useState } from 'react'
import { Box, BoxRow } from '../../components/Box'
import { EmptyState } from '../../components/EmptyState'
import { ConfirmForm, Form, SubmitButton } from '../../components/Form'
import { Ago } from '../../components/Time'
import { useT } from '../../i18n/locale'
import { settingsCss } from '../settings/common'
import { formatProviderDiskBudget, providerKindLabel } from './format'
import { isActiveInstanceState, type ScopedAutoscaling } from './metrics'
import type { AutoscalingData, CloudProvider } from './schema'
import css from './autoscaling.module.css'
import tplCss from './templates.module.css'

export function ProvidersTab({
  data,
  scoped,
  onAddProvider,
  onEditProvider,
}: {
  data: AutoscalingData
  scoped: ScopedAutoscaling
  onAddProvider: () => void
  onEditProvider: (provider: CloudProvider) => void
}) {
  const t = useT()
  const [collapsedKinds, setCollapsedKinds] = useState<Record<string, boolean>>({})
  const [expandedDetails, setExpandedDetails] = useState<Record<number, boolean>>({})

  const grouped = new Map<string, CloudProvider[]>()
  for (const p of scoped.providers) {
    const arr = grouped.get(p.Kind) ?? []
    arr.push(p)
    grouped.set(p.Kind, arr)
  }
  const kindEntries = [...grouped.entries()]

  const templateCount = (providerID: number) => data.Templates.filter((tpl) => tpl.ProviderID === providerID).length
  const activeCount = (p: CloudProvider) =>
    data.Instances.filter((i) => i.ProviderName === p.Name && i.ProviderKind === p.Kind && isActiveInstanceState(i.State)).length

  return (
    <div id="autoscaling-panel-providers" role="tabpanel" aria-labelledby="autoscaling-tab-providers" className={css.tabPanel}>
      <div className={css.sectionBar}>
        <p className={css.sectionBarDesc}>{t('autoscaling.providersDesc')}</p>
        <Button
          type="button"
          size="small"
          variant={data.Providers.length === 0 ? 'primary' : 'default'}
          leadingVisual={PlusIcon}
          disabled={!data.Configured}
          onClick={onAddProvider}
        >
          {t('autoscaling.addProvider')}
        </Button>
      </div>

      {kindEntries.length > 0 ? (
        kindEntries.map(([kind, providers]) => {
          const isCollapsed = collapsedKinds[kind] ?? false
          const showKindChrome = kindEntries.length >= 2
          return (
            <Box key={kind} as="section" aria-label={providerKindLabel(kind, t)}>
              {showKindChrome && (
                <button
                  type="button"
                  className={tplCss.groupToggleHeader}
                  aria-expanded={!isCollapsed}
                  onClick={() => setCollapsedKinds((prev) => ({ ...prev, [kind]: !isCollapsed }))}
                >
                  <span className={tplCss.groupToggleTitle}>
                    {isCollapsed ? <ChevronRightIcon size={16} aria-hidden /> : <ChevronDownIcon size={16} aria-hidden />}
                    <span>{providerKindLabel(kind, t)}</span>
                    <CounterLabel>{providers.length}</CounterLabel>
                  </span>
                </button>
              )}

              {!isCollapsed &&
                providers.map((p) => {
                  const detailOpen = expandedDetails[p.ID] ?? false
                  const tplCnt = templateCount(p.ID)
                  const instCnt = activeCount(p)
                  return (
                    <BoxRow key={p.ID} className={tplCss.itemBody}>
                      <div className={tplCss.itemHead}>
                        <div className={tplCss.itemTitle}>
                          <h3>{p.Name}</h3>
                          <Label variant="accent">{providerKindLabel(p.Kind, t)}</Label>
                          <Label variant={p.Enabled ? 'success' : 'secondary'}>
                            {t(p.Enabled ? 'autoscaling.enabled' : 'autoscaling.disabled')}
                          </Label>
                          {p.LastError && <Label variant="danger">{t('autoscaling.statusError')}</Label>}
                        </div>
                        <div className={tplCss.itemOps}>
                          <Form
                            action={`/settings/autoscaling/providers/${p.ID}/toggle`}
                            aria-label={t('autoscaling.toggleProviderLabel', { name: p.Name })}
                          >
                            <input type="hidden" name="enabled" value={p.Enabled ? 'false' : 'true'} />
                            <SubmitButton size="small">{t(p.Enabled ? 'autoscaling.disable' : 'autoscaling.enable')}</SubmitButton>
                          </Form>
                          <Form
                            action={`/settings/autoscaling/providers/${p.ID}/test`}
                            aria-label={t('autoscaling.testProviderLabel', { name: p.Name })}
                          >
                            <SubmitButton size="small" leadingVisual={SyncIcon}>
                              {t('autoscaling.testConnection')}
                            </SubmitButton>
                          </Form>
                          <Button type="button" size="small" leadingVisual={PencilIcon} onClick={() => onEditProvider(p)}>
                            {t('autoscaling.editRotate')}
                          </Button>
                          <ConfirmForm
                            action={`/settings/autoscaling/providers/${p.ID}/delete`}
                            button={t('autoscaling.delete')}
                            buttonProps={{ size: 'small' }}
                            title={t('autoscaling.deleteProviderTitle', { name: p.Name })}
                            confirmLabel={t('autoscaling.deleteProviderConfirm', { name: p.Name })}
                          >
                            {t('autoscaling.deleteProviderBody', { name: p.Name })}
                          </ConfirmForm>
                        </div>
                      </div>

                      <div className={tplCss.providerSummaryLine}>
                        <span>
                          <span className={settingsCss.muted}>{t('autoscaling.projectID')} </span>
                          <span className="mono">{p.ProjectID || '—'}</span>
                        </span>
                        <span className="num">{t('autoscaling.templateCountLabel', { count: tplCnt })}</span>
                        <span className="num">
                          {t('autoscaling.activeCapRatio', { active: instCnt, max: p.MaxInstances })}
                        </span>
                        <span className="num">
                          {t('autoscaling.idleDiskBudgetRatio', {
                            idle: p.IdleCacheDisks,
                            budget: formatProviderDiskBudget(p, t),
                          })}
                        </span>
                        {p.LastCheckedAt && (
                          <span className={settingsCss.muted}>
                            {t('autoscaling.lastChecked')} <Ago t={p.LastCheckedAt} />
                          </span>
                        )}
                        <button
                          type="button"
                          className={tplCss.inlineDisclosureBtn}
                          aria-expanded={detailOpen}
                          onClick={() => setExpandedDetails((prev) => ({ ...prev, [p.ID]: !detailOpen }))}
                        >
                          {detailOpen ? <ChevronDownIcon size={14} aria-hidden /> : <ChevronRightIcon size={14} aria-hidden />}
                          <span>{t(detailOpen ? 'autoscaling.hideDetails' : 'autoscaling.showDetails')}</span>
                        </button>
                      </div>

                      {p.LastError && <p className={css.err}>{p.LastError}</p>}

                      {detailOpen && (
                        <div className={tplCss.disclosurePanel}>
                          <dl className={tplCss.facts}>
                            {p.Network && (
                              <div>
                                <dt>{t('autoscaling.network')}</dt>
                                <dd className="mono">{p.Network}</dd>
                              </div>
                            )}
                            {p.Subnetwork && (
                              <div>
                                <dt>{t('autoscaling.subnetwork')}</dt>
                                <dd className="mono">{p.Subnetwork}</dd>
                              </div>
                            )}
                            {p.ClusterTag && (
                              <div>
                                <dt>{t('autoscaling.clusterTag')}</dt>
                                <dd className="mono">{p.ClusterTag}</dd>
                              </div>
                            )}
                            <div>
                              <dt>{t('autoscaling.credentials')}</dt>
                              <dd>
                                {p.CredentialsHint || p.HasCredentials ? (
                                  <span className="mono">{p.CredentialsHint || t('settingsCommon.set')}</span>
                                ) : (
                                  <span className={settingsCss.muted}>{t('settingsCommon.notSet')}</span>
                                )}
                              </dd>
                            </div>
                          </dl>
                          {p.HasCredentials && <p className={css.note}>{t('autoscaling.revokeKeyNote')}</p>}
                        </div>
                      )}
                    </BoxRow>
                  )
                })}
            </Box>
          )
        })
      ) : (
        <Box>
          <EmptyState icon={CloudIcon} title={t('autoscaling.providersEmptyTitle')}>
            {t('autoscaling.providersEmptyText')}
          </EmptyState>
        </Box>
      )}
    </div>
  )
}
