import { PencilIcon } from '@primer/octicons-react'
import { Button, Dialog, Label } from '@primer/react'
import { useRefreshLock } from '../../app/live'
import { Callout } from '../../components/Callout'
import { useLocale, useT } from '../../i18n/locale'
import { clock } from '../../lib/format'
import { settingsCss } from '../settings/common'
import {
  formatTemplateCacheDisk,
  formatTierCode,
  isFutureTimestamp,
  providerKindLabel,
  scaleModeLabel,
} from './format'
import { estimatedSchedulableMemoryGiB, formatGiB, type CloudTemplate } from './schema'
import dlg from './dialogs.module.css'

export function TemplateInspectorDialog({
  template,
  now,
  onClose,
  onEdit,
}: {
  template: CloudTemplate
  now: number
  onClose: () => void
  onEdit: (template: CloudTemplate) => void
}) {
  const t = useT()
  const { locale } = useLocale()
  useRefreshLock(true)

  const inCooldown = isFutureTimestamp(template.CooldownUntil, now)
  const schedMem =
    template.SchedulableMemoryGiB ??
    estimatedSchedulableMemoryGiB(template.MemoryGiB, template.NominalCapacity, template.MaxJobs)

  return (
    <Dialog
      title={template.Name}
      subtitle={`${template.ProviderName} · ${providerKindLabel(template.ProviderKind, t)} · ${template.Pool}`}
      onClose={onClose}
      width="xlarge"
    >
      <div className={dlg.dialogBody}>
        {(inCooldown || template.LastError) && (
          <div className={dlg.inspectorAlerts}>
            {inCooldown && (
              <Callout tone="warning" title={t('autoscaling.cooldownTitle')}>
                {t('autoscaling.cooldownUntil', { until: clock(template.CooldownUntil, locale) })}
              </Callout>
            )}
            {template.LastError && (
              <Callout tone="critical" title={t('autoscaling.colLastError')}>
                {template.LastError}
              </Callout>
            )}
          </div>
        )}

        <section className={dlg.inspectorSection}>
          <h3 className={dlg.inspectorHeading}>{t('autoscaling.inspectorSpecs')}</h3>
          <dl className={dlg.inspectorGrid}>
            <div>
              <dt>{t('autoscaling.platforms')}</dt>
              <dd className="mono">{template.Platforms.join(', ') || '—'}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.executors')}</dt>
              <dd>{template.Executors.join(', ') || '—'}</dd>
            </div>
            <div>
              <dt>pool</dt>
              <dd className="mono">{template.Pool}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.scaleMode')}</dt>
              <dd>
                <Label variant={template.ScaleMode === 'auto' ? 'success' : template.ScaleMode === 'missing_only' ? 'accent' : 'secondary'}>
                  {scaleModeLabel(template.ScaleMode, t)}
                </Label>
              </dd>
            </div>
            {template.NominalCapacity ? (
              <>
                <div>
                  <dt>{t('autoscaling.tierSpec')}</dt>
                  <dd className="num">
                    {t('autoscaling.tierSpecValue', {
                      cpu: template.CPU,
                      mem: formatGiB(template.MemoryGiB),
                      tier: formatTierCode(template.CPU, template.MemoryGiB),
                      jobs: template.MaxJobs,
                    })}
                  </dd>
                </div>
                <div>
                  <dt>{t('autoscaling.schedulableMemory')}</dt>
                  <dd className="num">{t('autoscaling.schedulableMemoryStrict', { mem: formatGiB(schedMem) })}</dd>
                </div>
              </>
            ) : (
              <>
                <div>
                  <dt>{t('autoscaling.spec')}</dt>
                  <dd className="num">
                    {t('autoscaling.specValue', {
                      cpu: template.CPU,
                      mem: formatGiB(template.MemoryGiB),
                      jobs: template.MaxJobs,
                    })}
                  </dd>
                </div>
                <div>
                  <dt>{t('autoscaling.schedulableMemory')}</dt>
                  <dd className="num">{t('autoscaling.schedulableMemoryExact', { mem: formatGiB(template.MemoryGiB) })}</dd>
                </div>
              </>
            )}
            <div>
              <dt>{t('autoscaling.maxInstances')}</dt>
              <dd className="num">{template.MaxInstances}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.priority')}</dt>
              <dd className="num">{template.Priority}</dd>
            </div>
          </dl>
        </section>

        <section className={dlg.inspectorSection}>
          <h3 className={dlg.inspectorHeading}>{t('autoscaling.inspectorMachine')}</h3>
          <dl className={dlg.inspectorGrid}>
            <div>
              <dt>{t('autoscaling.machineType')}</dt>
              <dd className="mono">{template.MachineType}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.zones')}</dt>
              <dd className="mono">{template.Zones.join(', ') || '—'}</dd>
            </div>
            <div className={dlg.formFull}>
              <dt>{t('autoscaling.image')}</dt>
              <dd className="mono">{template.Image || '—'}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.disk')}</dt>
              <dd className="mono">{t('autoscaling.diskValue', { size: template.DiskSizeGB, type: template.DiskType })}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.cacheDisk')}</dt>
              <dd className={template.CacheDiskEnabled ? 'mono' : settingsCss.muted}>{formatTemplateCacheDisk(template, t)}</dd>
            </div>
            {template.RunnerDownloadURL && (
              <div className={dlg.formFull}>
                <dt>{t('autoscaling.runnerDownloadURL')}</dt>
                <dd className="mono">{template.RunnerDownloadURL}</dd>
              </div>
            )}
          </dl>
        </section>

        <section className={dlg.inspectorSection}>
          <h3 className={dlg.inspectorHeading}>{t('autoscaling.inspectorBilling')}</h3>
          <dl className={dlg.inspectorGrid}>
            <div>
              <dt>{t('autoscaling.billingType')}</dt>
              <dd>
                <Label variant={template.Spot ? 'accent' : 'secondary'}>
                  {t(template.Spot ? 'runnerType.spot' : 'autoscaling.onDemand')}
                </Label>
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.hourlyCostUSD')}</dt>
              <dd className="num">{t('autoscaling.hourlyRate', { cost: template.HourlyCostUSD.toFixed(4) })}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.osLicenseCost')}</dt>
              <dd className={template.OSLicensePerVCPUHourlyUSD > 0 ? 'num' : settingsCss.muted}>
                {template.OSLicensePerVCPUHourlyUSD > 0
                  ? t('autoscaling.osLicenseRate', { cost: template.OSLicensePerVCPUHourlyUSD.toFixed(4) })
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.diskMonthlyCost')}</dt>
              <dd className={template.DiskGBMonthlyUSD > 0 ? 'num' : settingsCss.muted}>
                {template.DiskGBMonthlyUSD > 0
                  ? t('autoscaling.diskMonthlyRate', { cost: template.DiskGBMonthlyUSD.toFixed(4) })
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.ephemeralIPCost')}</dt>
              <dd className={template.EphemeralIPHourlyUSD > 0 ? 'num' : settingsCss.muted}>
                {template.EphemeralIPHourlyUSD > 0
                  ? t('autoscaling.hourlyRate', { cost: template.EphemeralIPHourlyUSD.toFixed(4) })
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.minBillingSeconds')}</dt>
              <dd className="num">{`${template.MinBillingSeconds}s`}</dd>
            </div>
          </dl>
        </section>

        <section className={dlg.inspectorSection}>
          <h3 className={dlg.inspectorHeading}>{t('autoscaling.inspectorTimeouts')}</h3>
          <dl className={dlg.inspectorGrid}>
            <div className={dlg.formFull}>
              <dt>{t('autoscaling.timeouts')}</dt>
              <dd className="num">
                {t('autoscaling.timeoutsValue', {
                  grace: template.QueueGraceSeconds,
                  idle: template.IdleTimeoutSeconds,
                  firstIdle: template.FirstIdleTimeoutSeconds,
                  lifetime: template.MaxLifetimeSeconds,
                })}
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.fastIdleTimeout')}</dt>
              <dd className={template.FastIdleTimeoutSeconds > 0 ? 'num' : settingsCss.muted}>
                {template.FastIdleTimeoutSeconds > 0 ? `${template.FastIdleTimeoutSeconds}s` : t('autoscaling.fastIdleDisabled')}
              </dd>
            </div>
            <div>
              <dt>{t('autoscaling.networkTier')}</dt>
              <dd className="mono">{template.NetworkTier || '—'}</dd>
            </div>
            <div>
              <dt>{t('autoscaling.externalIPLabel')}</dt>
              <dd>{t(template.ExternalIP ? 'autoscaling.enabled' : 'autoscaling.disabled')}</dd>
            </div>
          </dl>
        </section>

        <div className={dlg.dialogActions}>
          <Button type="button" onClick={onClose}>
            {t('autoscaling.close')}
          </Button>
          <Button type="button" variant="primary" leadingVisual={PencilIcon} onClick={() => onEdit(template)}>
            {t('autoscaling.editTemplateAction')}
          </Button>
        </div>
      </div>
    </Dialog>
  )
}
