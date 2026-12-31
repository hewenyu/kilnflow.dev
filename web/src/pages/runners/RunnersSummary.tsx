import { AlertFillIcon, CheckCircleFillIcon, EyeIcon } from '@primer/octicons-react'
import { Button, Label, LinkButton } from '@primer/react'
import { AttentionBox, type AttentionItem } from '../../components/AttentionBox'
import { KpiDeck, type KpiItem } from '../../components/KpiDeck'
import {
  elasticStateText,
  upgradeStateText,
  type BootingElastic,
  type RunnerCounts,
  type RunnerView,
} from '../../components/RunnerSchema'
import { Ago } from '../../components/Time'
import { Trans, useT } from '../../i18n/locale'
import {
  formatCPUNum,
  isOffline,
  isUpgradeFailed,
  runnerURL,
  type FleetMetrics,
  type RunnerKindFilter,
  type RunnerScope,
} from './metrics'
import css from './runners.module.css'

export function RunnersSummary({
  runners,
  counts: c,
  bootingElastic,
  metrics,
  scope,
  filtered,
  admin,
  onScopeChange,
  onKindChange,
  onInspect,
}: {
  runners: readonly RunnerView[]
  counts: RunnerCounts
  bootingElastic: readonly BootingElastic[]
  metrics: FleetMetrics
  scope: RunnerScope
  filtered: boolean
  admin: boolean
  onScopeChange: (scope: RunnerScope) => void
  onKindChange: (kind: RunnerKindFilter) => void
  onInspect: (id: number) => void
}) {
  const t = useT()

  const attentionParts: string[] = []
  if (metrics.noAccepting) attentionParts.push(t('runnersPage.attnPartNoAccepting'))
  if (metrics.offlineCount > 0) attentionParts.push(t('runnersPage.attnPartOffline', { count: metrics.offlineCount }))
  if (metrics.upgradeFailedCount > 0) {
    attentionParts.push(t('runnersPage.attnPartUpgradeFailed', { count: metrics.upgradeFailedCount }))
  }
  if (metrics.upgradeAvailableCount > 0) {
    attentionParts.push(t('runnersPage.attnPartUpgradable', { count: metrics.upgradeAvailableCount }))
  }

  const jobsSubParts: string[] = []
  if (metrics.hasCapacity) {
    jobsSubParts.push(
      t('runnersPage.kpiCpuSub', {
        allocated: formatCPUNum(metrics.allocatedCPU),
        allocatable: formatCPUNum(metrics.allocatableCPU),
      }),
    )
  }
  if (metrics.bootingElasticCount > 0) {
    jobsSubParts.push(t('runnersPage.kpiBootingSub', { count: metrics.bootingElasticCount }))
  }

  const attentionItems: AttentionItem[] = []
  if (metrics.noAccepting) {
    attentionItems.push({
      key: 'no-accepting',
      severity: 'danger',
      badge: t('runnersPage.attnNoAcceptingBadge'),
      title: t('runners.noAcceptingTitle'),
      detail: t(c.Paused > 0 ? 'runners.noAcceptingPaused' : 'runners.noAccepting'),
      action:
        c.Paused > 0 ? (
          <Button type="button" size="small" onClick={() => onScopeChange('active')}>
            {t('runnersPage.attnViewPaused')}
          </Button>
        ) : undefined,
    })
  }
  for (const r of runners) {
    if (isUpgradeFailed(r) && r.Upgrade) {
      const uText = upgradeStateText(r, r.Upgrade, t)
      attentionItems.push({
        key: `upgrade-failed-${r.ID}`,
        severity: 'danger',
        badge: t('runnersPage.attnUpgradeFailedBadge'),
        title: (
          <span className={css.attnInline}>
            <a href={runnerURL(r.Name)}>{r.Name}</a>
            <span className={css.attnMeta}>{r.Pool}</span>
          </span>
        ),
        detail: r.Upgrade.Error || r.Upgrade.Request?.Error || uText,
        action: (
          <>
            <Button type="button" size="small" leadingVisual={EyeIcon} onClick={() => onInspect(r.ID)}>
              {t('runnersPage.inspectShort')}
            </Button>
            <LinkButton size="small" href={runnerURL(r.Name)}>
              {t('runnersPage.menuDetailUpgrade')}
            </LinkButton>
          </>
        ),
      })
    }
  }
  for (const r of runners) {
    if (isOffline(r)) {
      attentionItems.push({
        key: `offline-${r.ID}`,
        severity: 'attention',
        badge: t('runnerConn.offline'),
        title: (
          <span className={css.attnInline}>
            <a href={runnerURL(r.Name)}>{r.Name}</a>
            <span className={css.attnMeta}>{r.Pool}</span>
          </span>
        ),
        detail: <Trans id="runnersPage.offlineSince" tags={{ ago: () => <Ago t={r.LastSeen} fallback={t('runners.never')} /> }} />,
        action: (
          <>
            <Button type="button" size="small" leadingVisual={EyeIcon} onClick={() => onInspect(r.ID)}>
              {t('runnersPage.inspectShort')}
            </Button>
            <LinkButton size="small" href={runnerURL(r.Name)}>
              {t('runnersPage.menuDetail')}
            </LinkButton>
          </>
        ),
      })
    }
  }
  for (const b of bootingElastic) {
    attentionItems.push({
      key: `booting-${b.ID}`,
      severity: 'attention',
      badge: elasticStateText(b.State, t),
      title: (
        <span className={css.attnInline}>
          <span className="mono">{b.Name}</span>
          {b.Spot && <Label variant="accent">{t('runnerType.spot')}</Label>}
        </span>
      ),
      detail: (
        <span className={css.attnInline}>
          <span>{b.Zone ? `${b.TemplateName} · ${b.Zone}` : b.TemplateName}</span>
          <Ago t={b.CreatedAt} />
        </span>
      ),
      action: admin ? (
        <LinkButton size="small" href="/settings/autoscaling">
          {t('runners.bootingManage')}
        </LinkButton>
      ) : undefined,
    })
  }

  const handleAttentionClick = () => {
    onScopeChange('attention')
    const el = document.getElementById('runners-attention')
    if (el && typeof el.scrollIntoView === 'function') {
      const reduced =
        typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches
      el.scrollIntoView({ behavior: reduced ? 'auto' : 'smooth', block: 'start' })
    }
  }

  const kpiItems: KpiItem[] = [
    {
      key: 'accepting',
      label: t('runnersPage.kpiAccepting'),
      value: `${c.Accepting} / ${metrics.activeTotal}`,
      tone: metrics.noAccepting ? 'danger' : c.Accepting < metrics.activeTotal ? 'warn' : 'ok',
      active: scope === 'active' && !filtered,
      onClick: () => onScopeChange('active'),
      sub: t('runnersPage.kpiAcceptingSub', { online: c.Online, paused: c.Paused }),
    },
    {
      key: 'jobs',
      label: t('runnersPage.kpiJobs'),
      value: String(c.Jobs),
      tone: c.Jobs > 0 ? 'accent' : 'default',
      active: scope === 'busy',
      onClick: () => onScopeChange('busy'),
      sub: jobsSubParts.length > 0 ? jobsSubParts.join(' · ') : t('runnersPage.kpiJobsIdleSub'),
    },
    metrics.attentionTotal === 0
      ? {
          key: 'attention',
          label: t('runnersPage.kpiAttention'),
          icon: <CheckCircleFillIcon size={16} aria-hidden />,
          value: t('runnersPage.healthOk'),
          tone: 'ok',
          sub: t('runnersPage.healthOkSub'),
        }
      : {
          key: 'attention',
          label: t('runnersPage.kpiAttention'),
          icon: <AlertFillIcon size={16} aria-hidden />,
          value: t('runnersPage.attentionCount', { count: metrics.attentionTotal }),
          tone: metrics.attentionDangerCount > 0 ? 'danger' : 'warn',
          active: scope === 'attention',
          onClick: handleAttentionClick,
          sub: attentionParts.join(' · '),
        },
    metrics.ephemeralCount > 0 || metrics.bootingElasticCount > 0
      ? {
          key: 'elastic',
          label: t('runnersPage.kpiElastic'),
          value: t('runnersPage.kpiElasticValue', {
            active: metrics.ephemeralCount,
            booting: metrics.bootingElasticCount,
          }),
          tone: metrics.bootingElasticCount > 0 ? 'accent' : 'default',
          href: admin ? '/settings/autoscaling' : undefined,
          onClick: admin ? undefined : () => onKindChange('ephemeral'),
          sub: t('runnersPage.kpiElasticSub', { revoked: c.Revoked }),
        }
      : {
          key: 'lifecycle',
          label: t('runnersPage.kpiLifecycle'),
          value:
            metrics.upgradeAvailableCount > 0
              ? t('runnersPage.upgradableCount', { count: metrics.upgradeAvailableCount })
              : t('runnersPage.revokedCount', { count: c.Revoked }),
          tone: metrics.upgradeAvailableCount > 0 ? 'warn' : 'default',
          active: scope === 'revoked',
          onClick:
            c.Revoked > 0
              ? () => onScopeChange(scope === 'revoked' ? 'active' : 'revoked')
              : metrics.upgradeAvailableCount > 0
                ? () => onScopeChange('attention')
                : undefined,
          sub: t('runnersPage.kpiLifecycleSub', {
            upgradable: metrics.upgradeAvailableCount,
            revoked: c.Revoked,
          }),
        },
  ]

  return (
    <>
      <KpiDeck items={kpiItems} label={t('runnersPage.kpiLabel')} columns={4} />
      <AttentionBox id="runners-attention" title={t('runnersPage.attentionTitle')} items={attentionItems} />
    </>
  )
}
