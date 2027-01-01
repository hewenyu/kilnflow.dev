import { Button, CounterLabel, Label, Select } from '@primer/react'
import { useState } from 'react'
import { liveSeconds } from '../../app/live'
import { Box, BoxRow } from '../../components/Box'
import { ConfirmForm } from '../../components/Form'
import { elasticStateText } from '../../components/RunnerSchema'
import { Ago } from '../../components/Time'
import { useLocale, useT } from '../../i18n/locale'
import { clock } from '../../lib/format'
import { settingsCss } from '../settings/common'
import table from '../settings_people.module.css'
import {
  cacheDiskStateText,
  cacheDiskStateVariant,
  diskDeletionReasonText,
  elasticStateVariant,
  formatCacheDiskSpec,
  isFutureTimestamp,
  providerKindLabel,
  terminationReasonText,
} from './format'
import type { ScopedAutoscaling } from './metrics'
import type { RuntimeSubTab } from './state'
import css from './autoscaling.module.css'

export function RuntimeTab({
  scoped,
  subTab,
  liveActive,
  now,
  onChangeSubTab,
}: {
  scoped: ScopedAutoscaling
  subTab: RuntimeSubTab
  liveActive: boolean
  now: number
  onChangeSubTab: (sub: RuntimeSubTab) => void
}) {
  const t = useT()
  const { locale } = useLocale()
  const [instanceStateFilter, setInstanceStateFilter] = useState('')
  const [instanceTemplateFilter, setInstanceTemplateFilter] = useState('')
  const [diskStateFilter, setDiskStateFilter] = useState('')
  const [diskProviderFilter, setDiskProviderFilter] = useState('')
  const [diskTemplateFilter, setDiskTemplateFilter] = useState('')

  const instanceStates = [...new Set(scoped.instances.map((i) => i.State).filter(Boolean))].sort()
  const instanceTemplates = [...new Set(scoped.instances.map((i) => i.TemplateName).filter(Boolean))].sort()
  const diskStates = [...new Set(scoped.cacheDisks.map((d) => d.State).filter(Boolean))].sort()
  const diskProviders = [...new Set(scoped.cacheDisks.map((d) => d.ProviderName).filter(Boolean))].sort()
  const diskTemplates = [...new Set(scoped.cacheDisks.map((d) => d.TemplateName).filter(Boolean))].sort()

  const effectiveInstState = instanceStates.includes(instanceStateFilter) ? instanceStateFilter : ''
  const effectiveInstTemplate = instanceTemplates.includes(instanceTemplateFilter) ? instanceTemplateFilter : ''
  const effectiveDiskState = diskStates.includes(diskStateFilter) ? diskStateFilter : ''
  const effectiveDiskProvider = diskProviders.includes(diskProviderFilter) ? diskProviderFilter : ''
  const effectiveDiskTemplate = diskTemplates.includes(diskTemplateFilter) ? diskTemplateFilter : ''

  const filteredInstances = scoped.instances.filter((inst) => {
    if (effectiveInstState && inst.State !== effectiveInstState) return false
    if (effectiveInstTemplate && inst.TemplateName !== effectiveInstTemplate) return false
    return true
  })

  const filteredDisks = scoped.cacheDisks.filter((disk) => {
    if (effectiveDiskState && disk.State !== effectiveDiskState) return false
    if (effectiveDiskProvider && disk.ProviderName !== effectiveDiskProvider) return false
    if (effectiveDiskTemplate && disk.TemplateName !== effectiveDiskTemplate) return false
    return true
  })

  return (
    <div id="autoscaling-panel-runtime" role="tabpanel" aria-labelledby="autoscaling-tab-runtime" className={css.tabPanel}>
      <div className={css.toolbar}>
        <div className={css.modeGroup} role="group" aria-label={t('autoscaling.runtimeSubTabsLabel')}>
          <Button
            type="button"
            size="small"
            variant={subTab === 'instances' ? 'primary' : 'default'}
            aria-pressed={subTab === 'instances'}
            onClick={() => onChangeSubTab('instances')}
          >
            <span>{t('autoscaling.subTabInstances')}</span>
            <CounterLabel className={css.btnCounter}>{scoped.instances.length}</CounterLabel>
          </Button>
          <Button
            type="button"
            size="small"
            variant={subTab === 'disks' ? 'primary' : 'default'}
            aria-pressed={subTab === 'disks'}
            onClick={() => onChangeSubTab('disks')}
          >
            <span>{t('autoscaling.subTabDisks')}</span>
            <CounterLabel className={css.btnCounter}>{scoped.cacheDisks.length}</CounterLabel>
          </Button>
        </div>

        {subTab === 'instances' ? (
          <>
            <Select
              size="small"
              value={effectiveInstState}
              onChange={(e) => setInstanceStateFilter(e.target.value)}
              aria-label={t('autoscaling.filterState')}
            >
              <Select.Option value="">{t('autoscaling.filterAllStates')}</Select.Option>
              {instanceStates.map((st) => (
                <Select.Option key={st} value={st}>
                  {elasticStateText(st, t)}
                </Select.Option>
              ))}
            </Select>
            <Select
              size="small"
              value={effectiveInstTemplate}
              onChange={(e) => setInstanceTemplateFilter(e.target.value)}
              aria-label={t('autoscaling.filterTemplate')}
            >
              <Select.Option value="">{t('autoscaling.filterAllTemplates')}</Select.Option>
              {instanceTemplates.map((tpl) => (
                <Select.Option key={tpl} value={tpl}>
                  {tpl}
                </Select.Option>
              ))}
            </Select>
          </>
        ) : (
          <>
            <Select
              size="small"
              value={effectiveDiskState}
              onChange={(e) => setDiskStateFilter(e.target.value)}
              aria-label={t('autoscaling.filterState')}
            >
              <Select.Option value="">{t('autoscaling.filterAllStates')}</Select.Option>
              {diskStates.map((st) => (
                <Select.Option key={st} value={st}>
                  {cacheDiskStateText(st, t)}
                </Select.Option>
              ))}
            </Select>
            {diskProviders.length > 1 && (
              <Select
                size="small"
                value={effectiveDiskProvider}
                onChange={(e) => setDiskProviderFilter(e.target.value)}
                aria-label={t('autoscaling.filterProvider')}
              >
                <Select.Option value="">{t('autoscaling.filterAllProviders')}</Select.Option>
                {diskProviders.map((prov) => (
                  <Select.Option key={prov} value={prov}>
                    {prov}
                  </Select.Option>
                ))}
              </Select>
            )}
            <Select
              size="small"
              value={effectiveDiskTemplate}
              onChange={(e) => setDiskTemplateFilter(e.target.value)}
              aria-label={t('autoscaling.filterTemplate')}
            >
              <Select.Option value="">{t('autoscaling.filterAllTemplates')}</Select.Option>
              {diskTemplates.map((tpl) => (
                <Select.Option key={tpl} value={tpl}>
                  {tpl}
                </Select.Option>
              ))}
            </Select>
          </>
        )}

        <div className={css.toolbarSpacer} />

        {liveActive && <span className={css.liveHint}>{t('autoscaling.liveEvery', { seconds: liveSeconds })}</span>}
      </div>

      {subTab === 'instances' ? (
        <Box as="section" aria-label={t('autoscaling.instancesTitle')}>
          {filteredInstances.length > 0 ? (
            <div className={table.scroll} role="region" aria-label={t('autoscaling.instancesTitle')} tabIndex={0}>
              <table className={table.table} aria-label={t('autoscaling.instancesTitle')}>
                <thead>
                  <tr>
                    <th scope="col">{t('autoscaling.colInstance')}</th>
                    <th scope="col">{t('autoscaling.colTemplate')}</th>
                    <th scope="col">{t('autoscaling.colState')}</th>
                    <th scope="col">{t('autoscaling.colDiskTrigger')}</th>
                    <th scope="col">{t('autoscaling.colJobsUptime')}</th>
                    <th scope="col">
                      <span className="visually-hidden">{t('autoscaling.colActions')}</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {filteredInstances.map((inst) => (
                    <tr key={inst.ID}>
                      <td data-label={t('autoscaling.colInstance')}>
                        <div className={css.cellStack}>
                          <span className={table.mono}>{inst.Name}</span>
                          <span className={`${settingsCss.muted} mono`}>{inst.Zone || '—'}</span>
                          {inst.ZoneFallbackNote && (
                            <span className={`${settingsCss.muted} mono`}>
                              {t('autoscaling.zoneFallbackNote', { note: inst.ZoneFallbackNote })}
                            </span>
                          )}
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colTemplate')}>
                        <div className={css.cellStack}>
                          <span>{inst.TemplateName}</span>
                          <span className={settingsCss.muted}>
                            {inst.ProviderName} · {providerKindLabel(inst.ProviderKind, t)}
                          </span>
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colState')}>
                        <div className={css.cellStack}>
                          <span className={css.labels}>
                            <Label variant={elasticStateVariant(inst.State)}>{elasticStateText(inst.State, t)}</Label>
                            {inst.Spot && <Label variant="accent">{t('runnerType.spot')}</Label>}
                          </span>
                          {inst.TerminationReason && (
                            <span className={settingsCss.muted}>{terminationReasonText(inst.TerminationReason, t)}</span>
                          )}
                          {inst.LastError && <span className={table.err}>{inst.LastError}</span>}
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colDiskTrigger')}>
                        <div className={css.cellStack}>
                          <span className={table.mono}>{inst.CacheDiskName || '—'}</span>
                          <span className={settingsCss.muted}>{inst.TriggerReason || '—'}</span>
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colJobsUptime')}>
                        <div className={css.cellStack}>
                          <span className="num">{t('autoscaling.quickJobs', { count: inst.JobsExecuted })}</span>
                          <span className={table.nowrap}>
                            <Ago t={inst.BootedAt || inst.CreatedAt} />
                          </span>
                        </div>
                      </td>
                      <td>
                        {(inst.State === 'booting' || inst.State === 'online') && (
                          <ConfirmForm
                            action={`/settings/autoscaling/instances/${inst.ID}/terminate`}
                            button={t('autoscaling.terminate')}
                            buttonProps={{ size: 'small' }}
                            title={t('autoscaling.terminateTitle', { name: inst.Name })}
                            confirmLabel={t('autoscaling.terminateConfirm', { name: inst.Name })}
                          >
                            {t('autoscaling.terminateBody', { name: inst.Name })}
                          </ConfirmForm>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <BoxRow className={css.empty}>
              {scoped.instances.length > 0 ? t('autoscaling.filterEmpty') : t('autoscaling.instancesEmpty')}
            </BoxRow>
          )}
        </Box>
      ) : (
        <Box as="section" aria-label={t('autoscaling.cacheDisksTitle')}>
          {filteredDisks.length > 0 ? (
            <div className={table.scroll} role="region" aria-label={t('autoscaling.cacheDisksTitle')} tabIndex={0}>
              <table className={table.table} aria-label={t('autoscaling.cacheDisksTitle')}>
                <thead>
                  <tr>
                    <th scope="col">{t('autoscaling.colCacheDisk')}</th>
                    <th scope="col">{t('autoscaling.colCreatedByTemplate')}</th>
                    <th scope="col">{t('autoscaling.colState')}</th>
                    <th scope="col">{t('autoscaling.colAttachedInstance')}</th>
                    <th scope="col">{t('autoscaling.colFailuresUsage')}</th>
                    <th scope="col">
                      <span className="visually-hidden">{t('autoscaling.colActions')}</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {filteredDisks.map((disk) => {
                    const inCooldown = isFutureTimestamp(disk.CooldownUntil, now)
                    const diskSpec = formatCacheDiskSpec(disk.SizeGB, disk.DiskType, t)
                    const poolSummary = [disk.Zone, disk.ArchKey, diskSpec].filter(Boolean).join(' · ')
                    const showFault =
                      disk.ErrorKind === 'disk_fault' ||
                      (disk.ErrorKind === '' && Boolean(disk.LastError))
                    return (
                      <tr key={disk.ID}>
                        <td data-label={t('autoscaling.colCacheDisk')}>
                          <div className={css.cellStack}>
                            <span className={table.mono}>{disk.Name}</span>
                            <span className={`${settingsCss.muted} mono`}>{poolSummary}</span>
                          </div>
                        </td>
                        <td data-label={t('autoscaling.colCreatedByTemplate')}>
                          <div className={css.cellStack}>
                            <span>{disk.TemplateName || '—'}</span>
                            {disk.ProviderName && (
                              <span className={settingsCss.muted}>
                                {disk.ProviderName} · {providerKindLabel(disk.ProviderKind, t)}
                              </span>
                            )}
                          </div>
                        </td>
                        <td data-label={t('autoscaling.colState')}>
                          <div className={css.cellStack}>
                            <span className={css.labels}>
                              <Label variant={cacheDiskStateVariant(disk.State)}>{cacheDiskStateText(disk.State, t)}</Label>
                            </span>
                            {inCooldown && (
                              <span className={css.inlineWarn}>
                                {t('autoscaling.cooldownUntil', { until: clock(disk.CooldownUntil, locale) })}
                              </span>
                            )}
                            {disk.ErrorKind === 'retired' && (
                              <span className={settingsCss.muted}>
                                {t('autoscaling.diskRetiredReason', {
                                  reason: diskDeletionReasonText(disk.DeletionReason, t),
                                })}
                              </span>
                            )}
                            {disk.ErrorKind === 'create_failed' && (
                              <span className={css.inlineWarn}>
                                {disk.LastError
                                  ? t('autoscaling.diskCreateFailedDetail', { detail: disk.LastError })
                                  : t('autoscaling.diskCreateFailed')}
                              </span>
                            )}
                            {showFault && (
                              <span className={table.err}>
                                {disk.LastError || diskDeletionReasonText(disk.DeletionReason, t)}
                              </span>
                            )}
                          </div>
                        </td>
                        <td data-label={t('autoscaling.colAttachedInstance')} className={table.mono}>
                          {disk.AttachedInstanceName || '—'}
                        </td>
                        <td data-label={t('autoscaling.colFailuresUsage')}>
                          <div className={css.cellStack}>
                            <span className={disk.BootFailures > 0 ? css.inlineWarn : 'num'}>
                              {t('autoscaling.diskBootFailuresShort', { count: disk.BootFailures })}
                            </span>
                            <span className={table.nowrap}>
                              <Ago t={disk.LastUsedAt} fallback="—" />
                            </span>
                          </div>
                        </td>
                        <td>
                          {disk.State === 'idle' ? (
                            <ConfirmForm
                              action="/settings/autoscaling/disks/delete"
                              fields={{ name: disk.Name }}
                              button={t('autoscaling.delete')}
                              buttonProps={{ size: 'small' }}
                              title={t('autoscaling.deleteCacheDiskTitle', { name: disk.Name })}
                              confirmLabel={t('autoscaling.deleteCacheDiskConfirm', { name: disk.Name })}
                            >
                              {t('autoscaling.deleteCacheDiskBody', { name: disk.Name })}
                            </ConfirmForm>
                          ) : disk.State === 'attached' || disk.State === 'creating' ? (
                            <span className={settingsCss.muted}>{t('autoscaling.deleteCacheDiskTerminateFirst')}</span>
                          ) : null}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            <BoxRow className={css.empty}>
              {scoped.cacheDisks.length > 0 ? t('autoscaling.filterEmpty') : t('autoscaling.cacheDisksEmpty')}
            </BoxRow>
          )}
        </Box>
      )}
    </div>
  )
}
