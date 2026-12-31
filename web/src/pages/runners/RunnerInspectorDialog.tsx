import { PlayIcon } from '@primer/octicons-react'
import { Button, Label, LinkButton } from '@primer/react'
import { CopyButton } from '../../components/CopyButton'
import { InspectorDialog, type InspectorItem, type InspectorSection } from '../../components/InspectorDialog'
import {
  limitsText,
  resourcesText,
  runnerIdle,
  upgradeStateText,
  upgradeTone,
  type RunnerView,
} from '../../components/RunnerSchema'
import { RunnerLabels } from '../../components/RunnerStatus'
import { StatusIcon } from '../../components/StatusIcon'
import { Ago } from '../../components/Time'
import { Msg, Trans, useT } from '../../i18n/locale'
import { isEmpty } from '../../i18n/messages'
import { size } from '../../lib/format'
import { CapacityBars } from './CapacityBars'
import { parseCPU, parseMemoryBytes, runnerURL, usagePercent } from './metrics'
import type { RunnerConfirmOp } from './RunnerOpDialogs'
import css from './runners.module.css'

export function RunnerInspectorDialog({
  runner,
  admin,
  undrainBusy,
  onClose,
  onRequestOp,
  onUndrain,
}: {
  runner: RunnerView | null
  admin: boolean
  undrainBusy: boolean
  onClose: () => void
  onRequestOp: (runner: RunnerView, op: RunnerConfirmOp) => void
  onUndrain: (name: string) => void
}) {
  const t = useT()
  if (!runner) {
    return <InspectorDialog open={false} title="" onClose={onClose} />
  }

  const r = runner
  const c = r.Capacity
  const u = r.Upgrade
  const detailHref = runnerURL(r.Name)
  const cacheHref = `/runners/cache/${encodeURIComponent(r.Name)}`
  const reenrollHref = `/runners/new?name=${encodeURIComponent(r.Name)}&pool=${encodeURIComponent(r.Pool)}`

  const basicItems: InspectorItem[] = [
    {
      label: t('runnersPage.inspectorStatus'),
      value: (
        <span className={css.inspectorLabels}>
          <RunnerLabels runner={r} />
        </span>
      ),
    },
    { label: 'pool', value: r.Pool, mono: true },
    { label: t('runners.factPlatform'), value: r.Platforms.length > 0 ? r.Platforms.join(', ') : '—', mono: true },
    { label: 'executor', value: r.Executors.length > 0 ? r.Executors.join(', ') : '—' },
    {
      label: t('runners.factVersion'),
      value: r.Version ? (
        <span className={css.inspectorVersion}>
          <span className="mono">{r.Version}</span>
          <CopyButton value={r.Version} label={t('runners.copyVersion', { name: r.Name })} />
        </span>
      ) : (
        '—'
      ),
      fullWidth: true,
    },
    {
      label: t('runners.factHeartbeat'),
      value: <Ago t={r.LastSeen} fallback={t('runners.never')} />,
    },
  ]

  const capacityItems: InspectorItem[] = []
  if (c) {
    if (c.Nominal) {
      capacityItems.push({ label: t('runners.factNominal'), value: resourcesText(c.Nominal, t) })
    }
    capacityItems.push({
      label: c.Nominal ? t('runners.factMeasuredSpec') : t('runners.factSpec'),
      value: resourcesText(c.Machine, t),
    })
    capacityItems.push({ label: t('runnersPage.inspectorReserved'), value: resourcesText(c.Reserved, t) })
    capacityItems.push({ label: t('runnersPage.inspectorAllocatable'), value: resourcesText(c.Allocatable, t) })
    capacityItems.push({
      label: t('runnersPage.inspectorAllocated'),
      value: (
        <span title={t('runners.allocTitle', { reserved: resourcesText(c.Reserved, t), max: c.MaxJobs })}>
          {resourcesText(c.Allocated, t)}
        </span>
      ),
    })
    capacityItems.push({ label: t('runnersPage.inspectorMaxJobs'), value: String(c.MaxJobs) })

    const cpuPct = usagePercent(parseCPU(c.Allocated.CPU), parseCPU(c.Allocatable.CPU))
    const memPct = usagePercent(parseMemoryBytes(c.Allocated.Memory), parseMemoryBytes(c.Allocatable.Memory))
    if (cpuPct !== null || memPct !== null) {
      capacityItems.push({
        label: t('runners.factAlloc'),
        fullWidth: true,
        value: <CapacityBars capacity={c} />,
      })
    }

    if (c.Limits.length > 0) {
      capacityItems.push({
        label: t('runnersPage.inspectorLimits'),
        fullWidth: true,
        value: limitsText(c, t).join(t('list.separator')),
      })
    }
  } else {
    capacityItems.push({
      label: t('runners.factSpec'),
      fullWidth: true,
      value: t('runners.specNotReported'),
    })
  }

  const opsItems: InspectorItem[] = []
  if (u && !r.Revoked) {
    const uTone = upgradeTone(r, u)
    const uText = upgradeStateText(r, u, t)
    opsItems.push({
      label: t('runners.factUpgrade'),
      fullWidth: true,
      value: (
        <div>
          <Label variant={uTone === 'bad' ? 'danger' : uTone === 'warn' ? 'attention' : uTone === 'run' ? 'accent' : uTone === 'ok' ? 'success' : 'secondary'}>
            {uText}
          </Label>
          {uTone === 'bad' && (u.Error || u.Request?.Error) && (
            <div className={css.inspectorDanger} title={t('runners.upgradeErrorTitle')}>
              {u.Error || u.Request?.Error}
            </div>
          )}
          {uTone === 'muted' && !isEmpty(u.Reason) && (
            <div className={css.inspectorNote}>
              <Msg text={u.Reason} />
            </div>
          )}
        </div>
      ),
    })
  }

  opsItems.push({
    label: t('runners.factCache'),
    fullWidth: true,
    value: (
      <span>
        <a href={cacheHref} aria-label={t('runners.cacheLabel', { name: r.Name })}>
          {r.CacheReportedAt ? size(r.CacheBytes) : t('runners.notReported')}
        </a>
        {r.CacheReportedAt && (
          <span className={css.attnMeta}>
            <Trans id="runners.cacheReported" tags={{ ago: () => <Ago t={r.CacheReportedAt} /> }} />
          </span>
        )}
      </span>
    ),
  })

  const sections: InspectorSection[] = [
    { title: t('runnersPage.inspectorBasicSection'), items: basicItems },
    { title: t('runnersPage.inspectorCapacitySection'), items: capacityItems },
    { title: t('runnersPage.inspectorUpgradeCacheSection'), items: opsItems },
  ]

  const footer = (
    <div className={css.footerGroup}>
      <div className={css.footerActions}>
        <LinkButton size="small" href={detailHref}>
          {t('runnersPage.menuDetailUpgrade')}
        </LinkButton>
        <LinkButton size="small" href={cacheHref}>
          {t('runner.cache')}
        </LinkButton>
      </div>
      <div className={css.footerActions}>
        {admin &&
          (r.Revoked ? (
            <>
              <LinkButton size="small" href={reenrollHref}>
                {t('runners.reenroll')}
              </LinkButton>
              {r.Jobs.length > 0 ? (
                <span className={css.inspectorMuted}>{t('runners.deleteAfterJobs', { count: r.Jobs.length })}</span>
              ) : (
                <Button size="small" variant="danger" onClick={() => onRequestOp(r, 'delete')}>
                  {t('runners.delete')}
                </Button>
              )}
            </>
          ) : (
            <>
              {r.Drain ? (
                <Button
                  size="small"
                  leadingVisual={PlayIcon}
                  loading={undrainBusy}
                  onClick={() => onUndrain(r.Name)}
                >
                  {t('runners.undrain')}
                </Button>
              ) : (
                <Button size="small" onClick={() => onRequestOp(r, 'drain')}>
                  {t('runners.drain')}
                </Button>
              )}
              <Button size="small" variant="danger" onClick={() => onRequestOp(r, 'revoke')}>
                {t('runners.revoke')}
              </Button>
            </>
          ))}
        <Button size="small" onClick={onClose}>
          {t('runnersPage.closeInspector')}
        </Button>
      </div>
    </div>
  )

  return (
    <InspectorDialog
      open
      title={r.Name}
      subtitle={t('runner.description', { kind: t('runnerKind.ci'), pool: r.Pool })}
      onClose={onClose}
      sections={sections}
      footer={footer}
    >
      <section className={css.inspectorSection}>
        <h3 className={css.inspectorHeading}>
          {t('runnersPage.inspectorJobsSection', { count: r.Jobs.length })}
        </h3>
        {r.Jobs.length === 0 ? (
          <p className={css.inspectorMuted}>{runnerIdle(r, t)}</p>
        ) : (
          <>
            {r.Drain && <p className={css.inspectorMuted}>{t('runners.pausedWaiting', { count: r.Jobs.length })}</p>}
            <ul className={css.inspectorJobs} aria-label={t('runners.jobsLabel', { name: r.Name })}>
              {r.Jobs.map((j) => (
                <li key={j.JobID}>
                  <StatusIcon state="running" size={14} />
                  <a href={`/jobs/${j.JobID}`}>{j.Name}</a>
                  <span className={css.attnMeta}>
                    <Trans
                      id="runners.jobMeta"
                      params={{ repo: j.Repo, workflow: j.Workflow, run: j.RunID }}
                      tags={{ ago: () => <Ago t={j.Started} /> }}
                    />
                  </span>
                </li>
              ))}
            </ul>
          </>
        )}
      </section>
    </InspectorDialog>
  )
}
