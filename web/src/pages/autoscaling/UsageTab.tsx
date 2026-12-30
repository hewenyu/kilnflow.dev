import { ChevronDownIcon, ChevronRightIcon } from '@primer/octicons-react'
import { Button, Label, Select } from '@primer/react'
import { Fragment, useState } from 'react'
import { Box, BoxBody, BoxRow } from '../../components/Box'
import { useT } from '../../i18n/locale'
import { settingsCss } from '../settings/common'
import table from '../settings_people.module.css'
import { CostBar } from './CostBar'
import { formatEfficiency, formatRuntime, formatUSD, providerKindLabel } from './format'
import type { ScopedAutoscaling } from './metrics'
import type { CloudUsage } from './schema'
import { ALL_MONTHS_VALUE, type UsageViewMode } from './state'
import css from './autoscaling.module.css'
import tplCss from './templates.module.css'

interface UsageDisplayRow {
  rowKey: string
  month: string
  providerName: string
  providerKind: string
  templateName: string | null
  spot: boolean | null
  launches: number
  failures: number
  preemptions: number
  jobsExecuted: number
  runtimeSeconds: number
  execSeconds: number
  computeCostUSD: number
  licenseCostUSD: number
  diskCostUSD: number
  ipCostUSD: number
  estimatedCostUSD: number
}

function aggregateByProvider(rows: readonly CloudUsage[], includeMonth: boolean): UsageDisplayRow[] {
  const byKey = new Map<string, UsageDisplayRow>()
  for (const u of rows) {
    const key = includeMonth ? `${u.Month}\0${u.ProviderKind}\0${u.ProviderName}` : `${u.ProviderKind}\0${u.ProviderName}`
    const existing = byKey.get(key)
    if (existing) {
      existing.launches += u.Launches
      existing.failures += u.Failures
      existing.preemptions += u.Preemptions
      existing.jobsExecuted += u.JobsExecuted
      existing.runtimeSeconds += u.RuntimeSeconds
      existing.execSeconds += u.ExecSeconds
      existing.computeCostUSD += u.ComputeCostUSD
      existing.licenseCostUSD += u.LicenseCostUSD
      existing.diskCostUSD += u.DiskCostUSD
      existing.ipCostUSD += u.IPCostUSD
      existing.estimatedCostUSD += u.EstimatedCostUSD
    } else {
      byKey.set(key, {
        rowKey: `prov:${key}`,
        month: includeMonth ? u.Month : '',
        providerName: u.ProviderName,
        providerKind: u.ProviderKind,
        templateName: null,
        spot: null,
        launches: u.Launches,
        failures: u.Failures,
        preemptions: u.Preemptions,
        jobsExecuted: u.JobsExecuted,
        runtimeSeconds: u.RuntimeSeconds,
        execSeconds: u.ExecSeconds,
        computeCostUSD: u.ComputeCostUSD,
        licenseCostUSD: u.LicenseCostUSD,
        diskCostUSD: u.DiskCostUSD,
        ipCostUSD: u.IPCostUSD,
        estimatedCostUSD: u.EstimatedCostUSD,
      })
    }
  }
  return [...byKey.values()].sort((a, b) => b.estimatedCostUSD - a.estimatedCostUSD || a.providerName.localeCompare(b.providerName))
}

export function UsageTab({
  scoped,
  currentMonth,
  selectedMonth,
  viewMode,
  onSelectMonth,
  onChangeViewMode,
}: {
  scoped: ScopedAutoscaling
  currentMonth: string
  selectedMonth: string
  viewMode: UsageViewMode
  onSelectMonth: (month: string) => void
  onChangeViewMode: (view: UsageViewMode) => void
}) {
  const t = useT()
  const [expandedRows, setExpandedRows] = useState<Record<string, boolean>>({})

  const months = [...new Set(scoped.monthlyUsage.map((u) => u.Month).filter(Boolean))].sort((a, b) => b.localeCompare(a))
  const defaultMonth = months.includes(currentMonth) ? currentMonth : (months[0] ?? ALL_MONTHS_VALUE)
  const effectiveMonth =
    selectedMonth === ALL_MONTHS_VALUE
      ? ALL_MONTHS_VALUE
      : selectedMonth && months.includes(selectedMonth)
        ? selectedMonth
        : defaultMonth

  const filteredUsage =
    effectiveMonth === ALL_MONTHS_VALUE
      ? scoped.monthlyUsage
      : scoped.monthlyUsage.filter((u) => u.Month === effectiveMonth)

  const totals = filteredUsage.reduce(
    (acc, u) => ({
      launches: acc.launches + u.Launches,
      failures: acc.failures + u.Failures,
      preemptions: acc.preemptions + u.Preemptions,
      jobs: acc.jobs + u.JobsExecuted,
      runtime: acc.runtime + u.RuntimeSeconds,
      exec: acc.exec + u.ExecSeconds,
      compute: acc.compute + u.ComputeCostUSD,
      license: acc.license + u.LicenseCostUSD,
      disk: acc.disk + u.DiskCostUSD,
      ip: acc.ip + u.IPCostUSD,
      total: acc.total + u.EstimatedCostUSD,
    }),
    { launches: 0, failures: 0, preemptions: 0, jobs: 0, runtime: 0, exec: 0, compute: 0, license: 0, disk: 0, ip: 0, total: 0 },
  )

  const showAllMonths = effectiveMonth === ALL_MONTHS_VALUE
  const rows: UsageDisplayRow[] =
    viewMode === 'provider'
      ? aggregateByProvider(filteredUsage, showAllMonths)
      : filteredUsage.map((u, idx) => ({
          rowKey: `tpl:${u.Month}-${u.ProviderKind}-${u.ProviderName}-${u.TemplateName}-${u.Spot ? 's' : 'o'}-${idx}`,
          month: u.Month,
          providerName: u.ProviderName,
          providerKind: u.ProviderKind,
          templateName: u.TemplateName,
          spot: u.Spot,
          launches: u.Launches,
          failures: u.Failures,
          preemptions: u.Preemptions,
          jobsExecuted: u.JobsExecuted,
          runtimeSeconds: u.RuntimeSeconds,
          execSeconds: u.ExecSeconds,
          computeCostUSD: u.ComputeCostUSD,
          licenseCostUSD: u.LicenseCostUSD,
          diskCostUSD: u.DiskCostUSD,
          ipCostUSD: u.IPCostUSD,
          estimatedCostUSD: u.EstimatedCostUSD,
        }))

  const toggleRow = (key: string) => setExpandedRows((prev) => ({ ...prev, [key]: !prev[key] }))

  return (
    <div id="autoscaling-panel-usage" role="tabpanel" aria-labelledby="autoscaling-tab-usage" className={css.tabPanel}>
      <div className={css.toolbar}>
        <Select
          size="small"
          value={effectiveMonth}
          onChange={(e) => onSelectMonth(e.target.value)}
          aria-label={t('autoscaling.usageMonthSelect')}
        >
          {months.map((m) => (
            <Select.Option key={m} value={m}>
              {m}
            </Select.Option>
          ))}
          <Select.Option value={ALL_MONTHS_VALUE}>{t('autoscaling.usageAllMonths')}</Select.Option>
        </Select>

        <div className={css.modeGroup} role="group" aria-label={t('autoscaling.usageViewLabel')}>
          <Button
            type="button"
            size="small"
            variant={viewMode === 'template' ? 'primary' : 'default'}
            aria-pressed={viewMode === 'template'}
            onClick={() => onChangeViewMode('template')}
          >
            {t('autoscaling.usageViewByTemplate')}
          </Button>
          <Button
            type="button"
            size="small"
            variant={viewMode === 'provider' ? 'primary' : 'default'}
            aria-pressed={viewMode === 'provider'}
            onClick={() => onChangeViewMode('provider')}
          >
            {t('autoscaling.usageViewByProvider')}
          </Button>
        </div>

        <div className={css.toolbarSpacer} />
        <p className={css.sectionBarDesc}>{t('autoscaling.usageDesc')}</p>
      </div>

      {filteredUsage.length > 0 && (
        <Box as="section" aria-label={t('autoscaling.usageSummaryLabel')}>
          <BoxBody className={tplCss.usageSummaryBody}>
            <div className={tplCss.usageSummaryMetrics}>
              <div className={tplCss.usageSummaryItem}>
                <span className={css.kpiLabel}>{t('autoscaling.colCost')}</span>
                <span className={tplCss.usageTotalValue}>{formatUSD(totals.total)}</span>
              </div>
              <div className={tplCss.usageSummaryItem}>
                <span className={css.kpiLabel}>{t('autoscaling.colLaunches')}</span>
                <span className={`${tplCss.usageSubValue} num`}>{totals.launches}</span>
              </div>
              <div className={tplCss.usageSummaryItem}>
                <span className={css.kpiLabel}>{t('autoscaling.colJobs')}</span>
                <span className={`${tplCss.usageSubValue} num`}>{totals.jobs}</span>
              </div>
              <div className={tplCss.usageSummaryItem}>
                <span className={css.kpiLabel}>{t('autoscaling.colRuntime')}</span>
                <span className={`${tplCss.usageSubValue} num`}>{formatRuntime(totals.runtime, t)}</span>
              </div>
              <div className={tplCss.usageSummaryItem}>
                <span className={css.kpiLabel}>{t('autoscaling.colExecEfficiency')}</span>
                <span className={`${tplCss.usageSubValue} num`}>{formatEfficiency(totals.exec, totals.runtime)}</span>
              </div>
            </div>
            <CostBar
              parts={{
                compute: totals.compute,
                license: totals.license,
                disk: totals.disk,
                ip: totals.ip,
                total: totals.total,
              }}
            />
          </BoxBody>
        </Box>
      )}

      <Box as="section" aria-label={t('autoscaling.usageTitle')}>
        {rows.length > 0 ? (
          <div className={table.scroll} role="region" aria-label={t('autoscaling.usageTitle')} tabIndex={0}>
            <table className={table.table} aria-label={t('autoscaling.usageTitle')}>
              <thead>
                <tr>
                  <th scope="col">{viewMode === 'provider' ? t('autoscaling.colProvider') : t('autoscaling.colTemplate')}</th>
                  <th scope="col">{t('autoscaling.colLaunchesAlerts')}</th>
                  <th scope="col">{t('autoscaling.colJobs')}</th>
                  <th scope="col">{t('autoscaling.colRuntime')}</th>
                  <th scope="col">{t('autoscaling.colExecEfficiency')}</th>
                  <th scope="col">{t('autoscaling.colCost')}</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) => {
                  const open = expandedRows[row.rowKey] ?? false
                  const primaryLabel = row.templateName ?? row.providerName
                  return (
                    <Fragment key={row.rowKey}>
                      <tr>
                        <td data-label={viewMode === 'provider' ? t('autoscaling.colProvider') : t('autoscaling.colTemplate')}>
                          <div className={css.cellStack}>
                            <button
                              type="button"
                              className={tplCss.usageExpandBtn}
                              aria-expanded={open}
                              onClick={() => toggleRow(row.rowKey)}
                            >
                              {open ? <ChevronDownIcon size={14} aria-hidden /> : <ChevronRightIcon size={14} aria-hidden />}
                              <span>{primaryLabel}</span>
                              {row.spot !== null && (
                                <Label variant={row.spot ? 'accent' : 'secondary'}>
                                  {t(row.spot ? 'runnerType.spot' : 'autoscaling.onDemand')}
                                </Label>
                              )}
                              {showAllMonths && row.month && <Label variant="secondary">{row.month}</Label>}
                            </button>
                            <span className={settingsCss.muted}>
                              {row.templateName
                                ? `${row.providerName} · ${providerKindLabel(row.providerKind, t)}`
                                : providerKindLabel(row.providerKind, t)}
                            </span>
                          </div>
                        </td>
                        <td data-label={t('autoscaling.colLaunchesAlerts')}>
                          <div className={css.cellStack}>
                            <span className="num">{row.launches}</span>
                            {(row.failures > 0 || row.preemptions > 0) && (
                              <span className={css.inlineWarn}>
                                {t('autoscaling.usageFailPreemptShort', { failures: row.failures, preemptions: row.preemptions })}
                              </span>
                            )}
                          </div>
                        </td>
                        <td data-label={t('autoscaling.colJobs')} className="num">
                          {row.jobsExecuted}
                        </td>
                        <td data-label={t('autoscaling.colRuntime')} className="num">
                          {formatRuntime(row.runtimeSeconds, t)}
                        </td>
                        <td data-label={t('autoscaling.colExecEfficiency')} className="num">
                          {formatEfficiency(row.execSeconds, row.runtimeSeconds)}
                        </td>
                        <td data-label={t('autoscaling.colCost')} className="num">
                          <strong>{formatUSD(row.estimatedCostUSD)}</strong>
                        </td>
                      </tr>
                      {open && (
                        <tr className={tplCss.usageDetailRow}>
                          <td colSpan={6}>
                            <div className={tplCss.usageDetailBox}>
                              <CostBar
                                parts={{
                                  compute: row.computeCostUSD,
                                  license: row.licenseCostUSD,
                                  disk: row.diskCostUSD,
                                  ip: row.ipCostUSD,
                                  total: row.estimatedCostUSD,
                                }}
                              />
                              <dl className={tplCss.facts}>
                                <div>
                                  <dt>{t('autoscaling.colFailures')}</dt>
                                  <dd className="num">{row.failures}</dd>
                                </div>
                                <div>
                                  <dt>{t('autoscaling.colPreemptions')}</dt>
                                  <dd className="num">{row.preemptions}</dd>
                                </div>
                                <div>
                                  <dt>{t('autoscaling.usageExecTime')}</dt>
                                  <dd className="num">{formatRuntime(row.execSeconds, t)}</dd>
                                </div>
                                <div>
                                  <dt>{t('autoscaling.colMonth')}</dt>
                                  <dd className="mono">{row.month || t('autoscaling.usageAllMonths')}</dd>
                                </div>
                              </dl>
                            </div>
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  )
                })}
              </tbody>
            </table>
          </div>
        ) : (
          <BoxRow className={css.empty}>{t('autoscaling.usageEmpty')}</BoxRow>
        )}
      </Box>
    </div>
  )
}
