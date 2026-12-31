import { ProgressBar } from '@primer/react'
import type { CapacityView } from '../../components/RunnerSchema'
import { useT } from '../../i18n/locale'
import { parseCPU, parseMemoryBytes, usagePercent } from './metrics'
import css from './runners.module.css'

export function CapacityBars({ capacity: c, twoCol = false }: { capacity: CapacityView; twoCol?: boolean }) {
  const t = useT()
  const cpuPct = usagePercent(parseCPU(c.Allocated.CPU), parseCPU(c.Allocatable.CPU))
  const memPct = usagePercent(parseMemoryBytes(c.Allocated.Memory), parseMemoryBytes(c.Allocatable.Memory))
  if (cpuPct === null && memPct === null) return null

  return (
    <div className={twoCol ? css.allocBarsTwoCol : css.inspectorBars}>
      {cpuPct !== null && (
        <div className={css.barRow}>
          <div className={css.barHead}>
            <span className={css.barLabel}>{t('runnersPage.cpuAllocation')}</span>
            <span className="num">
              {t('runnersPage.cpuRatio', {
                allocated: c.Allocated.CPU,
                allocatable: c.Allocatable.CPU,
                pct: cpuPct,
              })}
            </span>
          </div>
          <ProgressBar
            progress={cpuPct}
            barSize="small"
            aria-label={t('runnersPage.cpuAllocationLabel', { pct: cpuPct })}
          />
        </div>
      )}
      {memPct !== null && (
        <div className={css.barRow}>
          <div className={css.barHead}>
            <span className={css.barLabel}>{t('runnersPage.memAllocation')}</span>
            <span className="num">
              {t('runnersPage.memRatio', {
                allocated: c.Allocated.Memory,
                allocatable: c.Allocatable.Memory,
                pct: memPct,
              })}
            </span>
          </div>
          <ProgressBar
            progress={memPct}
            barSize="small"
            aria-label={t('runnersPage.memAllocationLabel', { pct: memPct })}
          />
        </div>
      )}
    </div>
  )
}
