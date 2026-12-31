import { Label } from '@primer/react'
import { Box, BoxFooter } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import type { RunnerView } from '../../components/RunnerSchema'
import { useT } from '../../i18n/locale'
import { timeOfDay } from '../../lib/format'
import {
  formatCPUNum,
  isGroupExpanded,
  type RunnerGroup,
  type RunnerGroupBy,
} from './metrics'
import type { RunnerConfirmOp } from './RunnerOpDialogs'
import { RunnerRow } from './RunnerRow'
import css from './runners.module.css'

export function RunnerListView({
  groupBy,
  filtered,
  groups,
  totalCount,
  now,
  liveSeconds,
  admin,
  serverState,
  serverPool,
  expandedMap,
  forceExpand,
  onToggleGroup,
  onInspect,
  onRequestOp,
  onUndrain,
}: {
  groupBy: RunnerGroupBy
  filtered: readonly RunnerView[]
  groups: readonly RunnerGroup[]
  totalCount: number
  now: string
  liveSeconds: number
  admin: boolean
  serverState: string
  serverPool: string
  expandedMap: Readonly<Record<string, boolean>>
  forceExpand: boolean
  onToggleGroup: (key: string, nextOpen: boolean) => void
  onInspect: (runner: RunnerView) => void
  onRequestOp: (runner: RunnerView, op: RunnerConfirmOp) => void
  onUndrain: (name: string) => void
}) {
  const t = useT()
  const footerText = t('runners.footer', { count: totalCount, time: timeOfDay(now), seconds: liveSeconds })

  if (groupBy === 'flat') {
    return (
      <Box>
        <ul className={css.rows} aria-label={t('runners.rowsLabel')}>
          {filtered.map((r) => (
            <RunnerRow
              key={r.ID}
              runner={r}
              hidePool={false}
              admin={admin}
              serverState={serverState}
              serverPool={serverPool}
              onInspect={onInspect}
              onRequestOp={onRequestOp}
              onUndrain={onUndrain}
            />
          ))}
        </ul>
        <BoxFooter className={css.footer}>{footerText}</BoxFooter>
      </Box>
    )
  }

  return (
    <>
      <div className={css.groups}>
        {groups.map((group) => {
          const open = isGroupExpanded(group, groups.length, expandedMap, forceExpand)
          const summaryParts = [
            t('runnersPage.groupOnline', { count: group.onlineCount }),
            t('runnersPage.groupJobs', { count: group.jobCount }),
          ]
          if (group.hasCapacity) {
            summaryParts.push(
              t('runnersPage.groupCpu', {
                allocated: formatCPUNum(group.allocatedCPU),
                allocatable: formatCPUNum(group.allocatableCPU),
              }),
            )
          }
          const chips =
            group.failedUpgradeCount > 0 || group.offlineCount > 0 ? (
              <>
                {group.failedUpgradeCount > 0 && (
                  <Label variant="danger">{t('runnersPage.attnPartUpgradeFailed', { count: group.failedUpgradeCount })}</Label>
                )}
                {group.offlineCount > 0 && (
                  <Label variant="attention">{t('runnersPage.attnPartOffline', { count: group.offlineCount })}</Label>
                )}
              </>
            ) : undefined

          return (
            <CollapsibleGroup
              key={group.key}
              title={groupBy === 'platform' ? <span className="mono">{group.title}</span> : group.title}
              count={group.runners.length}
              summary={summaryParts.join(' · ')}
              chips={chips}
              open={open}
              onToggle={() => onToggleGroup(group.key, !open)}
              label={group.title}
            >
              <ul className={css.rows} aria-label={group.title}>
                {group.runners.map((r) => (
                  <RunnerRow
                    key={r.ID}
                    runner={r}
                    hidePool={groupBy === 'pool'}
                    admin={admin}
                    serverState={serverState}
                    serverPool={serverPool}
                    onInspect={onInspect}
                    onRequestOp={onRequestOp}
                    onUndrain={onUndrain}
                  />
                ))}
              </ul>
            </CollapsibleGroup>
          )
        })}
      </div>
      <p className={css.footer}>{footerText}</p>
    </>
  )
}
