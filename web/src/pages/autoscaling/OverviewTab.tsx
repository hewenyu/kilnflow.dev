import { AlertFillIcon, ArrowRightIcon, CheckCircleFillIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label, TextInput } from '@primer/react'
import { Box, BoxFooter, BoxHeader, BoxRow } from '../../components/Box'
import { ConfirmForm, Form, SubmitButton } from '../../components/Form'
import { elasticStateText } from '../../components/RunnerSchema'
import { Ago } from '../../components/Time'
import { useLocale, useT } from '../../i18n/locale'
import { clock } from '../../lib/format'
import { settingsCss } from '../settings/common'
import { CostBar } from './CostBar'
import { OverviewFleet } from './OverviewFleet'
import {
  elasticStateVariant,
  formatEfficiency,
  formatGlobalDiskBudget,
  formatRuntime,
  formatUSD,
  providerKindLabel,
  terminationReasonText,
} from './format'
import {
  buildFleetSummary,
  isActiveInstanceState,
  type HealthIssue,
  type HealthSummary,
  type ScopedAutoscaling,
} from './metrics'
import type { AutoscalingData } from './schema'
import type { JumpTarget } from './state'
import css from './autoscaling.module.css'

const MAX_QUICK_INSTANCES = 5

export function OverviewTab({
  data,
  scoped,
  health,
  onJump,
  onAddProvider,
}: {
  data: AutoscalingData
  scoped: ScopedAutoscaling
  health: HealthSummary
  onJump: (target: JumpTarget) => void
  onAddProvider: () => void
}) {
  const t = useT()
  const { locale } = useLocale()
  const m = scoped.summary

  const sortedInstances = [...scoped.instances].sort((a, b) => {
    const aActive = isActiveInstanceState(a.State) ? 0 : 1
    const bActive = isActiveInstanceState(b.State) ? 0 : 1
    return aActive - bActive || b.ID - a.ID
  })
  const quickInstances = sortedInstances.slice(0, MAX_QUICK_INSTANCES)

  const fleetGroups = buildFleetSummary(
    scoped.providers,
    scoped.templates,
    scoped.instances,
    scoped.monthlyUsage,
    data.CurrentMonth.Month,
    health.items,
  )

  const jumpForIssue = (issue: HealthIssue) => {
    switch (issue.kind) {
      case 'provider_error':
        onJump({ tab: 'providers', cloudKind: issue.providerKind, providerID: issue.providerID })
        return
      case 'template_error':
      case 'template_cooldown':
        onJump({
          tab: 'templates',
          cloudKind: issue.providerKind,
          providerID: issue.providerID,
          expandGroupKeys: [`acct:${issue.providerID}`, `plat:${issue.providerID}:${issue.platformKey}`, `xplat:${issue.platformKey}`],
        })
        return
      case 'disk_error':
      case 'disk_attention':
        onJump({
          tab: 'runtime',
          runtimeSubTab: 'disks',
          cloudKind: issue.providerKind || null,
          providerID: issue.providerID,
        })
        return
      default: {
        const _exhaustive: never = issue
        return _exhaustive
      }
    }
  }

  const issueDescription = (issue: HealthIssue): string => {
    switch (issue.kind) {
      case 'provider_error':
      case 'template_error':
        return issue.detail
      case 'template_cooldown':
        return t('autoscaling.cooldownUntil', { until: clock(issue.until, locale) })
      case 'disk_error':
        return issue.detail || t('autoscaling.issueDiskFailed')
      case 'disk_attention': {
        const parts: string[] = []
        if (issue.bootFailures > 0) parts.push(t('autoscaling.issueDiskBootFailures', { count: issue.bootFailures }))
        if (issue.until) parts.push(t('autoscaling.cooldownUntil', { until: clock(issue.until, locale) }))
        return parts.join(' · ')
      }
      default: {
        const _exhaustive: never = issue
        return _exhaustive
      }
    }
  }

  const issueTypeLabel = (issue: HealthIssue): string => {
    switch (issue.kind) {
      case 'provider_error':
        return t('autoscaling.issueKindProvider')
      case 'template_error':
      case 'template_cooldown':
        return t('autoscaling.issueKindTemplate')
      case 'disk_error':
      case 'disk_attention':
        return t('autoscaling.issueKindDisk')
      default: {
        const _exhaustive: never = issue
        return _exhaustive
      }
    }
  }

  const onHealthClick = () => {
    const el = document.getElementById('autoscaling-attention')
    if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' })
    else if (health.items[0]) jumpForIssue(health.items[0])
  }

  return (
    <div id="autoscaling-panel-overview" role="tabpanel" aria-labelledby="autoscaling-tab-overview" className={css.tabPanel}>
      <Box as="section" aria-labelledby="global-control-title">
        <BoxHeader title={t('autoscaling.globalTitle')} id="global-control-title">
          <Label variant={data.GlobalEnabled ? 'success' : 'secondary'}>
            {t(data.GlobalEnabled ? 'autoscaling.globalOn' : 'autoscaling.globalOff')}
          </Label>
        </BoxHeader>
        <BoxRow className={css.globalRow}>
          <div className={css.globalText}>
            <p>{t('autoscaling.globalDesc')}</p>
          </div>
          <Form action="/settings/autoscaling/global" aria-label={t('autoscaling.globalFormLabel')}>
            <input type="hidden" name="enabled" value={data.GlobalEnabled ? 'false' : 'true'} />
            <SubmitButton size="small" variant={data.GlobalEnabled ? 'default' : 'primary'} disabled={!data.Configured && !data.GlobalEnabled}>
              {t(data.GlobalEnabled ? 'autoscaling.disableGlobal' : 'autoscaling.enableGlobal')}
            </SubmitButton>
          </Form>
        </BoxRow>
        <BoxRow className={css.globalRow}>
          <div className={css.globalText}>
            <div className={css.budgetHeader}>
              <strong>{t('autoscaling.globalDiskBudgetTitle')}</strong>
              <Label variant="secondary">
                {t('autoscaling.globalDiskBudgetStatus', {
                  idle: data.IdleCacheDisks,
                  budget: formatGlobalDiskBudget(data.GlobalMaxIdleCacheDisks, t),
                })}
              </Label>
            </div>
            <p>{t('autoscaling.globalDiskBudgetDesc')}</p>
          </div>
          <div className={css.budgetActions}>
            <Form
              key={`budget-${data.GlobalMaxIdleCacheDisks ?? 'none'}`}
              action="/settings/autoscaling/disk-budget"
              className={css.budgetForm}
              aria-label={t('autoscaling.globalDiskBudgetFormLabel')}
            >
              <TextInput
                name="max_idle_cache_disks"
                type="number"
                min={0}
                size="small"
                className={css.budgetInput}
                defaultValue={data.GlobalMaxIdleCacheDisks != null ? String(data.GlobalMaxIdleCacheDisks) : ''}
                placeholder={t('autoscaling.globalDiskBudgetPlaceholder')}
                aria-label={t('autoscaling.globalDiskBudgetTitle')}
              />
              <SubmitButton size="small" disabled={!data.Configured}>
                {t('settingsForm.save')}
              </SubmitButton>
            </Form>
            {data.GlobalMaxIdleCacheDisks != null && (
              <Form action="/settings/autoscaling/disk-budget" aria-label={t('autoscaling.globalDiskBudgetClear')}>
                <input type="hidden" name="max_idle_cache_disks" value="" />
                <SubmitButton size="small" disabled={!data.Configured}>
                  {t('autoscaling.globalDiskBudgetClear')}
                </SubmitButton>
              </Form>
            )}
          </div>
        </BoxRow>
      </Box>

      <div className={css.kpiDeck} role="region" aria-label={t('autoscaling.kpiLabel', { month: m.Month })}>
        <button
          type="button"
          className={`${css.kpiTile} ${css.kpiTileInteractive}`}
          onClick={() => onJump({ tab: 'runtime', runtimeSubTab: 'instances' })}
        >
          <span className={css.kpiHead}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiActiveBooting')}</span>
            <ArrowRightIcon size={12} className={css.kpiArrow} aria-hidden />
          </span>
          <span className={css.kpiValue}>{m.ActiveInstances}</span>
          <span className={css.kpiSub}>
            {t('autoscaling.kpiBootingSub', { booting: m.BootingInstances, launches: m.Launches })}
          </span>
        </button>

        <button type="button" className={`${css.kpiTile} ${css.kpiTileInteractive}`} onClick={() => onJump({ tab: 'usage' })}>
          <span className={css.kpiHead}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiCost', { month: m.Month })}</span>
            <ArrowRightIcon size={12} className={css.kpiArrow} aria-hidden />
          </span>
          <span className={css.kpiValue}>{formatUSD(m.EstimatedCostUSD)}</span>
          <CostBar
            compact
            parts={{
              compute: m.ComputeCostUSD,
              license: m.LicenseCostUSD,
              disk: m.DiskCostUSD,
              ip: m.IPCostUSD,
            }}
          />
        </button>

        <div className={css.kpiTile}>
          <span className={css.kpiLabel}>{t('autoscaling.kpiExecEfficiency')}</span>
          <span className={css.kpiValue}>{formatEfficiency(m.ExecSeconds, m.RuntimeSeconds)}</span>
          <span className={css.kpiSub}>
            {m.RuntimeSeconds > 0
              ? t('autoscaling.kpiExecRuntimeSub', {
                  exec: formatRuntime(m.ExecSeconds, t),
                  runtime: formatRuntime(m.RuntimeSeconds, t),
                })
              : t('autoscaling.kpiNoRuntime')}
          </span>
        </div>

        {health.total === 0 ? (
          <div className={css.kpiTile}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiHealth')}</span>
            <span className={`${css.kpiValue} ${css.healthOk}`}>
              <CheckCircleFillIcon size={16} aria-hidden />
              <span>{t('autoscaling.healthOK')}</span>
            </span>
            <span className={css.kpiSub}>{t('autoscaling.healthOKSub')}</span>
          </div>
        ) : (
          <button type="button" className={`${css.kpiTile} ${css.kpiTileInteractive}`} onClick={onHealthClick}>
            <span className={css.kpiHead}>
              <span className={css.kpiLabel}>{t('autoscaling.kpiHealth')}</span>
              <ArrowRightIcon size={12} className={css.kpiArrow} aria-hidden />
            </span>
            <span className={`${css.kpiValue} ${health.dangerCount > 0 ? css.healthDanger : css.healthWarn}`}>
              <AlertFillIcon size={16} aria-hidden />
              <span>{t('autoscaling.healthIssuesCount', { count: health.total })}</span>
            </span>
            <span className={css.kpiSub}>
              {t('autoscaling.healthIssuesBreakdown', { danger: health.dangerCount, attention: health.attentionCount })}
            </span>
          </button>
        )}
      </div>

      {health.total > 0 && (
        <Box as="section" id="autoscaling-attention" aria-labelledby="attention-panel-title">
          <BoxHeader
            id="attention-panel-title"
            title={
              <span className={css.headerWithCount}>
                <span>{t('autoscaling.attentionTitle')}</span>
                <CounterLabel>{health.total}</CounterLabel>
              </span>
            }
          />
          {health.items.map((issue) => (
            <BoxRow key={issue.id} className={css.attentionRow}>
              <div className={css.attentionMain}>
                <div className={css.attentionTop}>
                  <Label variant={issue.severity === 'danger' ? 'danger' : 'attention'}>{issueTypeLabel(issue)}</Label>
                  <strong className="mono">{issue.resourceName}</strong>
                  {issue.providerName && (
                    <span className={settingsCss.muted}>
                      {issue.providerName} · {providerKindLabel(issue.providerKind, t)}
                    </span>
                  )}
                </div>
                <p className={issue.severity === 'danger' ? css.err : css.warn}>{issueDescription(issue)}</p>
              </div>
              <Button type="button" size="small" trailingAction={ArrowRightIcon} onClick={() => jumpForIssue(issue)}>
                {t('autoscaling.attentionInspect')}
              </Button>
            </BoxRow>
          ))}
        </Box>
      )}

      <Box as="section" aria-labelledby="overview-instances-title">
        <BoxHeader
          id="overview-instances-title"
          title={
            <span className={css.headerWithCount}>
              <span>{t('autoscaling.instancesTitle')}</span>
              {scoped.instances.length > 0 && <CounterLabel>{scoped.instances.length}</CounterLabel>}
            </span>
          }
        >
          {scoped.instances.length > 0 && (
            <Button
              type="button"
              size="small"
              variant="invisible"
              trailingAction={ArrowRightIcon}
              onClick={() => onJump({ tab: 'runtime', runtimeSubTab: 'instances' })}
            >
              {t('autoscaling.viewAll')}
            </Button>
          )}
        </BoxHeader>
        {quickInstances.length > 0 ? (
          <>
            {quickInstances.map((inst) => (
              <BoxRow key={inst.ID} className={css.quickRow}>
                <div className={css.quickMain}>
                  <div className={css.quickTop}>
                    <strong className="mono">{inst.Name}</strong>
                    <Label variant={elasticStateVariant(inst.State)}>{elasticStateText(inst.State, t)}</Label>
                    {inst.Spot && <Label variant="accent">{t('runnerType.spot')}</Label>}
                  </div>
                  <div className={css.quickMeta}>
                    <span>{inst.TemplateName}</span>
                    <span>
                      {inst.ProviderName} · {providerKindLabel(inst.ProviderKind, t)}
                    </span>
                    {inst.Zone && <span className="mono">{inst.Zone}</span>}
                    {inst.ZoneFallbackNote && (
                      <span className="mono">{t('autoscaling.zoneFallbackNote', { note: inst.ZoneFallbackNote })}</span>
                    )}
                    <span className="num">{t('autoscaling.quickJobs', { count: inst.JobsExecuted })}</span>
                    <Ago t={inst.BootedAt || inst.CreatedAt} />
                    {inst.TerminationReason && <span>{terminationReasonText(inst.TerminationReason, t)}</span>}
                  </div>
                  {inst.LastError && <p className={css.err}>{inst.LastError}</p>}
                </div>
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
              </BoxRow>
            ))}
            {scoped.instances.length > MAX_QUICK_INSTANCES && (
              <BoxFooter className={css.footerLinkRow}>
                <Button
                  type="button"
                  size="small"
                  variant="invisible"
                  trailingAction={ArrowRightIcon}
                  onClick={() => onJump({ tab: 'runtime', runtimeSubTab: 'instances' })}
                >
                  {t('autoscaling.viewAllInstances', { count: scoped.instances.length })}
                </Button>
              </BoxFooter>
            )}
          </>
        ) : (
          <BoxRow className={css.empty}>{t('autoscaling.instancesEmpty')}</BoxRow>
        )}
      </Box>

      <OverviewFleet
        fleetGroups={fleetGroups}
        providerCount={scoped.providers.length}
        configured={data.Configured}
        onJump={onJump}
        onAddProvider={onAddProvider}
      />
    </div>
  )
}
