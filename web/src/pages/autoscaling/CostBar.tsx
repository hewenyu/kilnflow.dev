import { useT } from '../../i18n/locale'
import { formatUSD } from './format'
import css from './autoscaling.module.css'

export interface CostParts {
  compute: number
  license: number
  disk: number
  ip: number
  total?: number
}

export function CostBar({
  parts,
  compact = false,
}: {
  parts: CostParts
  compact?: boolean
}) {
  const t = useT()
  const sum = Math.max(0, parts.compute) + Math.max(0, parts.license) + Math.max(0, parts.disk) + Math.max(0, parts.ip)
  const pct = (v: number) => (sum > 0 ? Math.max(0, (v / sum) * 100) : 0)
  const segments = [
    { key: 'compute', cls: css.costSegCompute, label: t('autoscaling.colComputeCost'), value: parts.compute },
    { key: 'license', cls: css.costSegLicense, label: t('autoscaling.colLicenseCost'), value: parts.license },
    { key: 'disk', cls: css.costSegDisk, label: t('autoscaling.colDiskCost'), value: parts.disk },
    { key: 'ip', cls: css.costSegIP, label: t('autoscaling.colIPCost'), value: parts.ip },
  ] as const

  const summaryText = t('autoscaling.costBreakdown', {
    compute: formatUSD(parts.compute),
    license: formatUSD(parts.license),
    disk: formatUSD(parts.disk),
    ip: formatUSD(parts.ip),
  })

  return (
    <div className={compact ? css.costBarCompact : css.costBarWrap}>
      <div className={css.costTrack} role="img" aria-label={summaryText}>
        {sum > 0 ? (
          segments.map((seg) =>
            seg.value > 0 ? (
              <span
                key={seg.key}
                className={`${css.costSeg} ${seg.cls ?? ''}`}
                style={{ width: `${pct(seg.value).toFixed(2)}%` }}
                title={`${seg.label}: ${formatUSD(seg.value)}`}
              />
            ) : null,
          )
        ) : (
          <span className={css.costSegEmpty} />
        )}
      </div>
      {compact ? (
        <span className={css.kpiSub}>{summaryText}</span>
      ) : (
        <div className={css.costLegend}>
          {segments.map((seg) => (
            <span key={seg.key} className={css.costLegendItem}>
              <span className={`${css.costDot} ${seg.cls ?? ''}`} aria-hidden />
              <span className={css.costLegendLabel}>{seg.label}</span>
              <span className="num">{formatUSD(seg.value)}</span>
              {sum > 0 && <span className={css.costLegendPct}>{`${pct(seg.value).toFixed(0)}%`}</span>}
            </span>
          ))}
        </div>
      )}
    </div>
  )
}
