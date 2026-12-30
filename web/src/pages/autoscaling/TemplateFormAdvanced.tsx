import { Checkbox, FormControl, Select, TextInput } from '@primer/react'
import { useState } from 'react'
import { Msg, useT } from '../../i18n/locale'
import type { FormState } from '../../lib/envelope'
import { networkTierOptionLabel } from './format'
import {
  fieldErrProps,
  formVal,
  hasAnyFieldError,
  networkTiers,
  templateBillingFields,
  templateTimeoutNetworkFields,
  type CloudTemplate,
} from './schema'
import dlg from './dialogs.module.css'

export function TemplateFormAdvanced({
  template,
  form,
  externalIP,
  onExternalIPChange,
}: {
  template: CloudTemplate | null
  form: FormState
  externalIP: boolean
  onExternalIPChange: (checked: boolean) => void
}) {
  const t = useT()
  const [billingOpen, setBillingOpen] = useState(() => hasAnyFieldError(form, templateBillingFields))
  const [timeoutsOpen, setTimeoutsOpen] = useState(() => hasAnyFieldError(form, templateTimeoutNetworkFields))

  const costErr = fieldErrProps(form, 'hourly_cost_usd')
  const osLicenseErr = fieldErrProps(form, 'os_license_per_vcpu_hourly_usd')
  const diskCostErr = fieldErrProps(form, 'disk_gb_monthly_usd')
  const ipCostErr = fieldErrProps(form, 'ephemeral_ip_hourly_usd')
  const minBillingErr = fieldErrProps(form, 'min_billing_seconds')
  const priorityErr = fieldErrProps(form, 'priority')
  const graceErr = fieldErrProps(form, 'queue_grace_seconds')
  const idleErr = fieldErrProps(form, 'idle_timeout_seconds')
  const firstIdleErr = fieldErrProps(form, 'first_idle_timeout_seconds')
  const fastIdleErr = fieldErrProps(form, 'fast_idle_timeout_seconds')
  const lifetimeErr = fieldErrProps(form, 'max_lifetime_seconds')
  const networkTierErr = fieldErrProps(form, 'network_tier')
  const dlErr = fieldErrProps(form, 'runner_download_url')

  return (
    <>
      <details
        className={`${dlg.advancedSection} ${dlg.formFull}`}
        open={billingOpen}
        onToggle={(e) => setBillingOpen(e.currentTarget.open)}
      >
        <summary className={dlg.advancedSummary}>{t('autoscaling.formSectionBilling')}</summary>
        <div className={dlg.advancedGrid}>
          <FormControl required>
            <FormControl.Label>{t('autoscaling.hourlyCostUSD')}</FormControl.Label>
            <TextInput
              name="hourly_cost_usd"
              type="number"
              step="0.0001"
              min={0}
              block
              defaultValue={formVal(form, 'hourly_cost_usd', String(template?.HourlyCostUSD ?? 0.05))}
              validationStatus={costErr.validationStatus}
              aria-invalid={costErr['aria-invalid']}
            />
            {costErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={costErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.osLicenseCost')}</FormControl.Label>
            <TextInput
              name="os_license_per_vcpu_hourly_usd"
              type="number"
              step="0.0001"
              min={0}
              block
              defaultValue={formVal(form, 'os_license_per_vcpu_hourly_usd', String(template?.OSLicensePerVCPUHourlyUSD ?? 0))}
              validationStatus={osLicenseErr.validationStatus}
              aria-invalid={osLicenseErr['aria-invalid']}
            />
            {osLicenseErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={osLicenseErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.diskMonthlyCost')}</FormControl.Label>
            <TextInput
              name="disk_gb_monthly_usd"
              type="number"
              step="0.0001"
              min={0}
              block
              defaultValue={formVal(form, 'disk_gb_monthly_usd', String(template?.DiskGBMonthlyUSD ?? 0))}
              validationStatus={diskCostErr.validationStatus}
              aria-invalid={diskCostErr['aria-invalid']}
            />
            {diskCostErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={diskCostErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.ephemeralIPCost')}</FormControl.Label>
            <TextInput
              name="ephemeral_ip_hourly_usd"
              type="number"
              step="0.0001"
              min={0}
              block
              defaultValue={formVal(form, 'ephemeral_ip_hourly_usd', String(template?.EphemeralIPHourlyUSD ?? 0))}
              validationStatus={ipCostErr.validationStatus}
              aria-invalid={ipCostErr['aria-invalid']}
            />
            {ipCostErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={ipCostErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.minBillingSeconds')}</FormControl.Label>
            <TextInput
              name="min_billing_seconds"
              type="number"
              min={0}
              block
              defaultValue={formVal(form, 'min_billing_seconds', String(template?.MinBillingSeconds ?? 60))}
              validationStatus={minBillingErr.validationStatus}
              aria-invalid={minBillingErr['aria-invalid']}
            />
            {minBillingErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={minBillingErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl required>
            <FormControl.Label>{t('autoscaling.priority')}</FormControl.Label>
            <TextInput
              name="priority"
              type="number"
              block
              defaultValue={formVal(form, 'priority', String(template?.Priority ?? 100))}
              validationStatus={priorityErr.validationStatus}
              aria-invalid={priorityErr['aria-invalid']}
            />
            {priorityErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={priorityErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>
        </div>
      </details>

      <details
        className={`${dlg.advancedSection} ${dlg.formFull}`}
        open={timeoutsOpen}
        onToggle={(e) => setTimeoutsOpen(e.currentTarget.open)}
      >
        <summary className={dlg.advancedSummary}>{t('autoscaling.formSectionTimeouts')}</summary>
        <div className={dlg.advancedGrid}>
          <FormControl required>
            <FormControl.Label>{t('autoscaling.queueGraceSeconds')}</FormControl.Label>
            <TextInput
              name="queue_grace_seconds"
              type="number"
              min={0}
              block
              defaultValue={formVal(form, 'queue_grace_seconds', String(template?.QueueGraceSeconds ?? 60))}
              validationStatus={graceErr.validationStatus}
              aria-invalid={graceErr['aria-invalid']}
            />
            {graceErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={graceErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl required>
            <FormControl.Label>{t('autoscaling.idleTimeoutSeconds')}</FormControl.Label>
            <TextInput
              name="idle_timeout_seconds"
              type="number"
              min={60}
              block
              defaultValue={formVal(form, 'idle_timeout_seconds', String(template?.IdleTimeoutSeconds ?? 600))}
              validationStatus={idleErr.validationStatus}
              aria-invalid={idleErr['aria-invalid']}
            />
            {idleErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={idleErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl required>
            <FormControl.Label>{t('autoscaling.firstIdleTimeoutSeconds')}</FormControl.Label>
            <TextInput
              name="first_idle_timeout_seconds"
              type="number"
              min={60}
              block
              defaultValue={formVal(form, 'first_idle_timeout_seconds', String(template?.FirstIdleTimeoutSeconds ?? 300))}
              validationStatus={firstIdleErr.validationStatus}
              aria-invalid={firstIdleErr['aria-invalid']}
            />
            {firstIdleErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={firstIdleErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.fastIdleTimeoutSeconds')}</FormControl.Label>
            <TextInput
              name="fast_idle_timeout_seconds"
              type="number"
              min={0}
              block
              defaultValue={formVal(form, 'fast_idle_timeout_seconds', template ? String(template.FastIdleTimeoutSeconds) : '')}
              placeholder="60"
              validationStatus={fastIdleErr.validationStatus}
              aria-invalid={fastIdleErr['aria-invalid']}
            />
            <FormControl.Caption>{t('autoscaling.fastIdleTimeoutCaption')}</FormControl.Caption>
            {fastIdleErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={fastIdleErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl required>
            <FormControl.Label>{t('autoscaling.maxLifetimeSeconds')}</FormControl.Label>
            <TextInput
              name="max_lifetime_seconds"
              type="number"
              min={300}
              block
              defaultValue={formVal(form, 'max_lifetime_seconds', String(template?.MaxLifetimeSeconds ?? 21600))}
              validationStatus={lifetimeErr.validationStatus}
              aria-invalid={lifetimeErr['aria-invalid']}
            />
            {lifetimeErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={lifetimeErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.networkTier')}</FormControl.Label>
            <Select
              name="network_tier"
              block
              defaultValue={formVal(form, 'network_tier', template?.NetworkTier || 'STANDARD')}
              validationStatus={networkTierErr.validationStatus}
              aria-invalid={networkTierErr['aria-invalid']}
            >
              {networkTiers.map((tier) => (
                <Select.Option key={tier} value={tier}>
                  {networkTierOptionLabel(tier, t)}
                </Select.Option>
              ))}
            </Select>
            <FormControl.Caption>{t('autoscaling.networkTierCaption')}</FormControl.Caption>
            {networkTierErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={networkTierErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl className={dlg.formFull}>
            <Checkbox checked={externalIP} onChange={(e) => onExternalIPChange(e.target.checked)} />
            <FormControl.Label>{t('autoscaling.externalIPLabel')}</FormControl.Label>
            <FormControl.Caption>{t('autoscaling.externalIPCaption')}</FormControl.Caption>
          </FormControl>

          <FormControl className={dlg.formFull}>
            <FormControl.Label>{t('autoscaling.runnerDownloadURL')}</FormControl.Label>
            <TextInput
              name="runner_download_url"
              block
              monospace
              defaultValue={formVal(form, 'runner_download_url', template?.RunnerDownloadURL ?? '')}
              autoComplete="off"
              validationStatus={dlErr.validationStatus}
              aria-invalid={dlErr['aria-invalid']}
            />
            {dlErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={dlErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>
        </div>
      </details>
    </>
  )
}
