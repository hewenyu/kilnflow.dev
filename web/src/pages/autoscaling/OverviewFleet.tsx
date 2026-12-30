import { CloudIcon, PlusIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label } from '@primer/react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { EmptyState } from '../../components/EmptyState'
import { useT } from '../../i18n/locale'
import { formatUSD, providerKindLabel } from './format'
import type { FleetKindGroup } from './metrics'
import type { JumpTarget } from './state'
import css from './autoscaling.module.css'

const MAX_FLEET_PLATFORM_PILLS = 3

export function OverviewFleet({
  fleetGroups,
  providerCount,
  configured,
  onJump,
  onAddProvider,
}: {
  fleetGroups: readonly FleetKindGroup[]
  providerCount: number
  configured: boolean
  onJump: (target: JumpTarget) => void
  onAddProvider: () => void
}) {
  const t = useT()

  return (
    <Box as="section" aria-labelledby="fleet-summary-title">
      <BoxHeader
        id="fleet-summary-title"
        title={
          <span className={css.headerWithCount}>
            <span>{t('autoscaling.fleetTitle')}</span>
            {providerCount > 0 && <CounterLabel>{providerCount}</CounterLabel>}
          </span>
        }
      >
        <Button type="button" size="small" variant="invisible" onClick={() => onJump({ tab: 'providers' })}>
          {t('autoscaling.manageProviders')}
        </Button>
      </BoxHeader>
      {fleetGroups.length > 0 ? (
        fleetGroups.map((group) => (
          <div key={group.kind}>
            {fleetGroups.length >= 2 && (
              <div className={css.groupSubheader}>
                <span>{providerKindLabel(group.kind, t)}</span>
                <CounterLabel>{group.rows.length}</CounterLabel>
              </div>
            )}
            {group.rows.map((row) => (
              <BoxRow key={row.provider.ID} className={css.fleetRow}>
                <div className={css.fleetMain}>
                  <div className={css.fleetTop}>
                    <strong>{row.provider.Name}</strong>
                    {fleetGroups.length < 2 && <Label variant="accent">{providerKindLabel(row.provider.Kind, t)}</Label>}
                    <Label variant={row.provider.Enabled ? 'success' : 'secondary'}>
                      {t(row.provider.Enabled ? 'autoscaling.enabled' : 'autoscaling.disabled')}
                    </Label>
                    {row.issueCount > 0 && (
                      <Label variant="attention">{t('autoscaling.fleetIssueBadge', { count: row.issueCount })}</Label>
                    )}
                  </div>
                  <div className={css.fleetMeta}>
                    <span>{t('autoscaling.templateCountLabel', { count: row.templateCount })}</span>
                    {row.platforms.slice(0, MAX_FLEET_PLATFORM_PILLS).map((plat) => (
                      <code key={plat}>{plat}</code>
                    ))}
                    {row.platforms.length > MAX_FLEET_PLATFORM_PILLS && (
                      <span>{`+${row.platforms.length - MAX_FLEET_PLATFORM_PILLS}`}</span>
                    )}
                  </div>
                </div>
                <div className={css.fleetStats}>
                  <div className={css.fleetStatItem}>
                    <span className={css.fleetStatLabel}>{t('autoscaling.fleetInstances')}</span>
                    <span className="num">{`${row.activeInstances} / ${row.provider.MaxInstances}`}</span>
                  </div>
                  <div className={css.fleetStatItem}>
                    <span className={css.fleetStatLabel}>{t('autoscaling.fleetMonthCost')}</span>
                    <span className="num">{formatUSD(row.monthCostUSD)}</span>
                  </div>
                  <Button
                    type="button"
                    size="small"
                    onClick={() =>
                      onJump({
                        tab: 'templates',
                        cloudKind: row.provider.Kind,
                        providerID: row.provider.ID,
                      })
                    }
                  >
                    {t('autoscaling.viewTemplates')}
                  </Button>
                </div>
              </BoxRow>
            ))}
          </div>
        ))
      ) : (
        <div className={css.emptyWithAction}>
          <EmptyState icon={CloudIcon} title={t('autoscaling.providersEmptyTitle')} size="small">
            {t('autoscaling.providersEmptyText')}
          </EmptyState>
          <Button
            type="button"
            variant="primary"
            size="small"
            leadingVisual={PlusIcon}
            disabled={!configured}
            onClick={onAddProvider}
          >
            {t('autoscaling.addProvider')}
          </Button>
        </div>
      )}
    </Box>
  )
}
