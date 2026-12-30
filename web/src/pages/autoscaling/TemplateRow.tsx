import { EyeIcon, PencilIcon } from '@primer/octicons-react'
import { Button, Label } from '@primer/react'
import { BoxRow } from '../../components/Box'
import { ConfirmForm, Form, SubmitButton } from '../../components/Form'
import { useLocale, useT } from '../../i18n/locale'
import { clock } from '../../lib/format'
import {
  formatTemplateCacheDisk,
  formatTierCode,
  isFutureTimestamp,
  providerKindLabel,
  scaleModeLabel,
} from './format'
import { scaleModes, type CloudTemplate } from './schema'
import css from './autoscaling.module.css'
import tplCss from './templates.module.css'

export function TemplateRow({
  template,
  showProviderBadge,
  activeInstanceCount,
  now,
  onInspect,
  onEdit,
}: {
  template: CloudTemplate
  showProviderBadge: boolean
  activeInstanceCount: number
  now: number
  onInspect: (template: CloudTemplate) => void
  onEdit: (template: CloudTemplate) => void
}) {
  const t = useT()
  const { locale } = useLocale()
  const inCooldown = isFutureTimestamp(template.CooldownUntil, now)
  const tierCode = formatTierCode(template.CPU, template.MemoryGiB)

  return (
    <BoxRow className={tplCss.templateRow}>
      <div className={tplCss.templateMain}>
        <div className={tplCss.templateTop}>
          <button type="button" className={tplCss.templateNameBtn} onClick={() => onInspect(template)}>
            {template.Name}
          </button>
          <Label variant={template.NominalCapacity ? 'done' : 'secondary'}>
            {template.NominalCapacity
              ? t('autoscaling.tierBadgeNominal', { tier: tierCode })
              : t('autoscaling.tierBadgeExact', { tier: tierCode, jobs: template.MaxJobs })}
          </Label>
          <Label variant={template.Spot ? 'accent' : 'secondary'}>
            {t(template.Spot ? 'runnerType.spot' : 'autoscaling.onDemand')}
          </Label>
          <Label>{template.Pool}</Label>
          {template.CacheDiskEnabled && (
            <Label variant="secondary" title={formatTemplateCacheDisk(template, t)}>
              {t('autoscaling.cacheDiskBadge', { size: template.CacheDiskSizeGB })}
            </Label>
          )}
          {showProviderBadge && (
            <Label variant="secondary">
              {template.ProviderName} · {providerKindLabel(template.ProviderKind, t)}
            </Label>
          )}
          {activeInstanceCount > 0 && (
            <Label variant="success">{t('autoscaling.activeCountChip', { count: activeInstanceCount })}</Label>
          )}
        </div>

        <div className={tplCss.templateMeta}>
          <span className="mono">{template.MachineType}</span>
          <span title={template.Zones.join(', ')}>
            {t('autoscaling.zoneCount', { count: template.Zones.length })}
          </span>
          <span className="num">{t('autoscaling.hourlyRate', { cost: template.HourlyCostUSD.toFixed(4) })}</span>
          {template.MaxInstances > 0 && (
            <span className="num">{t('autoscaling.maxCapChip', { max: template.MaxInstances })}</span>
          )}
          {inCooldown && (
            <span className={css.inlineWarn}>{t('autoscaling.cooldownUntil', { until: clock(template.CooldownUntil, locale) })}</span>
          )}
        </div>

        {template.LastError && <p className={css.err}>{template.LastError}</p>}
      </div>

      <div className={tplCss.itemOps}>
        <div className={css.modeGroup} role="group" aria-label={t('autoscaling.modeGroupLabel', { name: template.Name })}>
          {scaleModes.map((mode) => (
            <Form
              key={mode}
              action={`/settings/autoscaling/templates/${template.ID}/mode`}
              aria-label={t('autoscaling.switchModeLabel', { name: template.Name, mode: scaleModeLabel(mode, t) })}
            >
              <input type="hidden" name="scale_mode" value={mode} />
              <SubmitButton
                size="small"
                variant={template.ScaleMode === mode ? 'primary' : 'default'}
                aria-pressed={template.ScaleMode === mode}
              >
                {scaleModeLabel(mode, t)}
              </SubmitButton>
            </Form>
          ))}
        </div>
        <Button type="button" size="small" leadingVisual={EyeIcon} onClick={() => onInspect(template)}>
          {t('autoscaling.inspect')}
        </Button>
        <Button type="button" size="small" leadingVisual={PencilIcon} onClick={() => onEdit(template)}>
          {t('autoscaling.edit')}
        </Button>
        <ConfirmForm
          action={`/settings/autoscaling/templates/${template.ID}/delete`}
          button={t('autoscaling.delete')}
          buttonProps={{ size: 'small' }}
          title={t('autoscaling.deleteTemplateTitle', { name: template.Name })}
          confirmLabel={t('autoscaling.deleteTemplateConfirm', { name: template.Name })}
        >
          {t('autoscaling.deleteTemplateBody', { name: template.Name })}
        </ConfirmForm>
      </div>
    </BoxRow>
  )
}
