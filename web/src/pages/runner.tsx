import { DatabaseIcon, KebabHorizontalIcon, PlayIcon, SyncIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, Breadcrumbs, Button, CounterLabel, IconButton, Label, LinkButton, ProgressBar } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { CollapsibleGroup, DisclosurePanel, type DisclosureFact } from '../components/CollapsibleGroup'
import { CopyButton } from '../components/CopyButton'
import { ConfirmForm, Form, SubmitButton } from '../components/Form'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { PageHeader } from '../components/PageHeader'
import {
  limitsText,
  requestStateText,
  resourcesText,
  runnerIdle,
  runnerViewSchema,
  upgradeRequestSchema,
  upgradeStateText,
  upgradeTone,
  upgrading,
  type RunnerUpgrade,
  type RunnerView,
  type UpgradeRequest,
} from '../components/RunnerSchema'
import { RunnerLabels } from '../components/RunnerStatus'
import { StatusIcon } from '../components/StatusIcon'
import { Ago } from '../components/Time'
import { Msg, Trans, useT, type Tags } from '../i18n/locale'
import { isEmpty } from '../i18n/messages'
import { list } from '../lib/envelope'
import { shortVersion, size } from '../lib/format'
import { CapacityBars } from './runners/CapacityBars'
import { parseCPU, parseMemoryBytes, runnerURL, usagePercent } from './runners/metrics'
import { RunnerConfirmDialog, type RunnerConfirmOp } from './runners/RunnerOpDialogs'
import css from './runner.module.css'
import table from './settings_people.module.css'

const schema = z.object({
  Runner: runnerViewSchema,
  History: list(upgradeRequestSchema),
  Registry: z.string(),
  RegistryDefault: z.boolean(),
  OfflineAfter: z.number(),
  LeaseTTL: z.number().optional().default(60),
  LongPoll: z.number(),
})
type Data = z.infer<typeof schema>

const upgradeAction = (name: string, op: 'start' | 'cancel' | 'check') =>
  `/runners/upgrade/${encodeURIComponent(name)}/${op}`

const rich: Tags = { code: (c) => <code>{c}</code> }

function upgradeLabelVariant(tone: 'ok' | 'bad' | 'warn' | 'run' | 'muted') {
  if (tone === 'bad') return 'danger'
  if (tone === 'warn') return 'attention'
  if (tone === 'run') return 'accent'
  if (tone === 'ok') return 'success'
  return 'secondary'
}

function upgradeKpiTone(tone: 'ok' | 'bad' | 'warn' | 'run' | 'muted') {
  if (tone === 'bad') return 'danger'
  if (tone === 'warn') return 'warn'
  if (tone === 'run') return 'accent'
  if (tone === 'ok') return 'ok'
  return 'default'
}

function DetailAttentionBanner({ runner: r, offlineAfter }: { runner: RunnerView; offlineAfter: number }) {
  const t = useT()
  const u = r.Upgrade
  if (r.Revoked) {
    return (
      <Callout tone="critical" title={t('runnerConn.revoked')}>
        {t('runnerIdle.revoked')}
      </Callout>
    )
  }
  if (!r.Online) {
    return (
      <Callout tone="warning" title={t('runnerDetail.offlineTitle')}>
        <Trans
          id="runnerDetail.offlineBody"
          params={{ offline: offlineAfter }}
          tags={{ ago: () => <Ago t={r.LastSeen} fallback={t('runners.never')} /> }}
        />
      </Callout>
    )
  }
  if (u) {
    const req = upgrading(u)
    if (req) {
      return (
        <Callout tone="info" title={upgradeStateText(r, u, t)}>
          <Trans
            id="runnerDetail.upgradingBanner"
            params={{ from: req.From || '—', version: req.Version }}
            tags={{ ago: () => <Ago t={req.Created} /> }}
          />
        </Callout>
      )
    }
    if (upgradeTone(r, u) === 'bad') {
      return (
        <Callout tone="critical" title={upgradeStateText(r, u, t)}>
          {u.Error || u.Request?.Error || t('runner.noReason')}
        </Callout>
      )
    }
  }
  return null
}

function RunningJobsSection({ runner: r }: { runner: RunnerView }) {
  const t = useT()
  return (
    <Box as="section" aria-labelledby="jobs-title">
      <BoxHeader
        title={
          <span className={css.headerTitle}>
            <span id="jobs-title">{t('runnerDetail.jobsSection')}</span>
            {r.Jobs.length > 0 && <CounterLabel>{r.Jobs.length}</CounterLabel>}
          </span>
        }
      >
        {r.Drain && r.Jobs.length > 0 && <Label variant="attention">{t('runners.pausedWaiting', { count: r.Jobs.length })}</Label>}
      </BoxHeader>
      {r.Jobs.length === 0 ? (
        <BoxRow className={css.muted}>{runnerIdle(r, t)}</BoxRow>
      ) : (
        <ul className={css.jobsList} aria-label={t('runners.jobsLabel', { name: r.Name })}>
          {r.Jobs.map((j) => (
            <BoxRow as="li" key={j.JobID} className={css.jobRow}>
              <StatusIcon state="running" size={14} />
              <a href={`/jobs/${j.JobID}`} className={css.jobLink}>
                {j.Name}
              </a>
              <span className={css.jobMeta}>
                <Trans
                  id="runners.jobMeta"
                  params={{ repo: j.Repo, workflow: j.Workflow, run: j.RunID }}
                  tags={{ ago: () => <Ago t={j.Started} /> }}
                />
              </span>
            </BoxRow>
          ))}
        </ul>
      )}
    </Box>
  )
}

interface UpgradeSectionProps {
  runner: RunnerView
  registry: string
  registryDefault: boolean
  longPoll: number
  admin: boolean
}

function buildDiagnosticFacts(p: UpgradeSectionProps, u: RunnerUpgrade, t: ReturnType<typeof useT>): DisclosureFact[] {
  const r = p.runner
  const facts: DisclosureFact[] = [
    { label: t('runner.current'), value: r.Version || '—', mono: true },
    {
      label: t('runner.package'),
      value: u.Package ? <span className="mono">{u.Package}</span> : <span className={css.muted}>{t('runner.packageUnknown')}</span>,
    },
    {
      label: t('runner.latest'),
      value: (
        <>
          {u.Latest ? <span className="mono">{u.Latest}</span> : <span className={css.muted}>{t('runner.latestUnknown')}</span>}
          {u.CheckPending ? (
            <span className={css.muted}>{t('runner.checkPending', { poll: p.longPoll })}</span>
          ) : (
            u.CheckedAt && (
              <span className={css.muted}>
                <Trans id="runner.checkedAt" tags={{ ago: () => <Ago t={u.CheckedAt} /> }} />
              </span>
            )
          )}
          {u.CheckError && <div className={css.err}>{t('runner.checkError', { error: u.CheckError })}</div>}
        </>
      ),
    },
    {
      label: 'registry',
      value: (
        <>
          <span className="mono">{p.registry}</span>
          {p.registryDefault && <span className={css.muted}>{t('runner.registryDefault')}</span>}
        </>
      ),
    },
    {
      label: t('runner.launcher'),
      value: (
        <>
          {u.Launcher ? t('runner.launcherYes') : <span className={css.muted}>{t('runner.launcherNo')}</span>}
          {u.Disabled && (
            <span className={css.muted}>
              <Trans id="runner.disabled" tags={rich} />
            </span>
          )}
        </>
      ),
    },
  ]
  if (u.Previous) {
    facts.push({ label: t('runner.previous'), value: u.Previous, mono: true })
  }
  return facts
}

function UpgradeSection(p: UpgradeSectionProps) {
  const t = useT()
  const r = p.runner
  const u = r.Upgrade
  const tone = u && !r.Revoked ? upgradeTone(r, u) : null
  const text = u && !r.Revoked ? upgradeStateText(r, u, t) : ''
  const req = u ? upgrading(u) : null
  const autoOpenDetails =
    u != null &&
    (tone === 'bad' || Boolean(u.CheckError) || (tone === 'muted' && !isEmpty(u.Reason)))

  return (
    <Box as="section" aria-labelledby="upgrade-title">
      <BoxHeader title={t('runner.upgradeSection')} id="upgrade-title">
        {u && !r.Revoked && tone && <Label variant={upgradeLabelVariant(tone)}>{text}</Label>}
      </BoxHeader>
      {u ? (
        <>
          <BoxRow className={css.block}>
            <div className={css.upgradeHero}>
              <div className={css.upgradeVersions}>
                <span className="mono" title={r.Version || undefined}>
                  {shortVersion(r.Version) || '—'}
                </span>
                <span className={css.muted} aria-hidden>
                  →
                </span>
                <span className={u.Latest ? 'mono' : css.muted}>{u.Latest || t('runner.latestUnknown')}</span>
                {u.CheckPending ? (
                  <span className={css.metaInline}>{t('runner.checkPending', { poll: p.longPoll })}</span>
                ) : (
                  u.CheckedAt && (
                    <span className={css.metaInline}>
                      <Trans id="runner.checkedAt" tags={{ ago: () => <Ago t={u.CheckedAt} /> }} />
                    </span>
                  )
                )}
              </div>

              {p.admin && !r.Revoked && (
                <div className={css.actions}>
                  {req ? (
                    <ConfirmForm
                      action={upgradeAction(r.Name, 'cancel')}
                      button={t('runner.cancel')}
                      buttonProps={{ size: 'small' }}
                      danger={false}
                      title={t('runner.cancelTitle', { name: r.Name, version: req.Version })}
                      confirmLabel={t('runner.cancelConfirm')}
                      cancelLabel={t('runner.cancelBack')}
                    >
                      {t('runner.cancelText')}
                    </ConfirmForm>
                  ) : (
                    <>
                      {u.CanUpgrade && (
                        <ConfirmForm
                          action={upgradeAction(r.Name, 'start')}
                          fields={{ version: u.Latest }}
                          button={t('runner.upgradeButton', { version: u.Latest })}
                          buttonProps={{ size: 'small', variant: 'primary' }}
                          danger={false}
                          title={t('runner.upgradeTitle', { name: r.Name, version: u.Latest })}
                          confirmLabel={t('runner.upgradeConfirm')}
                        >
                          <ul className={css.list}>
                            <li>
                              <Trans
                                id="runner.upgradeNote1"
                                params={{ name: r.Name, registry: p.registry, pkg: u.Package, version: u.Latest }}
                                tags={{ pkg: (c) => <span className="mono">{c}</span> }}
                              />
                            </li>
                            <li>
                              {r.Jobs.length > 0
                                ? t('runner.upgradeNoteBusy', { count: r.Jobs.length })
                                : t('runner.upgradeNoteIdle')}
                            </li>
                            <li>{t('runner.upgradeNoteRollback', { version: r.Version || t('runner.originalVersion') })}</li>
                            {!r.Online && <li>{t('runner.upgradeNoteOffline')}</li>}
                          </ul>
                        </ConfirmForm>
                      )}
                      <Form action={upgradeAction(r.Name, 'check')} aria-label={t('runner.checkLabel', { name: r.Name })}>
                        <SubmitButton size="small" leadingVisual={SyncIcon} disabled={u.CheckPending}>
                          {t('runner.check')}
                        </SubmitButton>
                      </Form>
                    </>
                  )}
                </div>
              )}
            </div>

            {req ? (
              <p className={css.p}>
                <Trans
                  id={r.Online ? 'runner.pendingText' : 'runner.pendingTextOffline'}
                  params={{ actor: req.Actor, from: req.From || '—', version: req.Version }}
                  tags={{ ago: () => <Ago t={req.Created} /> }}
                />
              </p>
            ) : (
              <>
                {tone === 'bad' && (u.Error || u.Request) && (
                  <p className={`${css.p} ${css.err}`}>{u.Error || u.Request?.Error || t('runner.noReason')}</p>
                )}
                {u.CanUpgrade ? (
                  <p className={`${css.p} ${css.upWarn}`}>
                    <Trans
                      id="runner.canUpgrade"
                      params={{ version: u.Latest }}
                      tags={{ v: (v) => <span className="mono">{v}</span> }}
                    />
                  </p>
                ) : (
                  <p className={`${css.p} ${tone === 'ok' ? '' : css.muted}`}>
                    {isEmpty(u.Reason) ? text : <Msg text={u.Reason} />}
                  </p>
                )}
              </>
            )}

            {u.CheckError && <p className={`${css.p} ${css.err}`}>{t('runner.checkError', { error: u.CheckError })}</p>}
            {!p.admin && !r.Revoked && <p className={`${css.p} ${css.muted}`}>{t('runner.needAdmin')}</p>}
          </BoxRow>

          <BoxRow className={css.block}>
            <DisclosurePanel
              defaultOpen={autoOpenDetails}
              label={t('runnerDetail.upgradeDetailsShow')}
              openLabel={t('runnerDetail.upgradeDetailsHide')}
              items={buildDiagnosticFacts(p, u, t)}
            />
          </BoxRow>
        </>
      ) : (
        <BoxRow className={css.muted}>{t('runner.noUpgrade')}</BoxRow>
      )}
    </Box>
  )
}

function SpecsSection({ runner: r, offlineAfter }: { runner: RunnerView; offlineAfter: number }) {
  const t = useT()
  const c = r.Capacity
  const ver = shortVersion(r.Version)
  const cpuPct = c ? usagePercent(parseCPU(c.Allocated.CPU), parseCPU(c.Allocatable.CPU)) : null
  const memPct = c ? usagePercent(parseMemoryBytes(c.Allocated.Memory), parseMemoryBytes(c.Allocatable.Memory)) : null

  return (
    <Box as="section" aria-labelledby="specs-title">
      <BoxHeader title={t('runner.summary')} id="specs-title" />
      <BoxRow className={css.block}>
        <dl className={css.specGrid}>
          <div>
            <dt>pool</dt>
            <dd className="mono">{r.Pool}</dd>
          </div>
          <div>
            <dt>{t('runners.factPlatform')}</dt>
            <dd className="mono">{r.Platforms.length > 0 ? r.Platforms.join(', ') : '—'}</dd>
          </div>
          <div>
            <dt>executor</dt>
            <dd>{r.Executors.length > 0 ? r.Executors.join(', ') : '—'}</dd>
          </div>
          <div>
            <dt>{t('runners.factVersion')}</dt>
            <dd>
              {r.Version ? (
                <span className={css.versionValue}>
                  <span className="mono" title={r.Version}>
                    {ver}
                  </span>
                  {ver !== r.Version && <CopyButton value={r.Version} label={t('runners.copyVersion', { name: r.Name })} />}
                </span>
              ) : (
                '—'
              )}
            </dd>
          </div>
          <div>
            <dt>{t('runners.factHeartbeat')}</dt>
            <dd>
              <Ago t={r.LastSeen} fallback={t('runners.never')} />
              <span className={css.metaInline}>{t('runnerDetail.offlineThreshold', { offline: offlineAfter })}</span>
            </dd>
          </div>
          <div>
            <dt>{t('runners.factCache')}</dt>
            <dd>
              <a href={`/runners/cache/${encodeURIComponent(r.Name)}`} aria-label={t('runners.cacheLabel', { name: r.Name })}>
                {r.CacheReportedAt ? size(r.CacheBytes) : t('runners.notReported')}
              </a>
              {r.CacheReportedAt && (
                <span className={css.metaInline}>
                  <Trans id="runners.cacheReported" tags={{ ago: () => <Ago t={r.CacheReportedAt} /> }} />
                </span>
              )}
            </dd>
          </div>

          {c ? (
            <>
              {c.Nominal && (
                <div>
                  <dt>{t('runners.factNominal')}</dt>
                  <dd>{resourcesText(c.Nominal, t)}</dd>
                </div>
              )}
              <div>
                <dt>{c.Nominal ? t('runners.factMeasuredSpec') : t('runners.factSpec')}</dt>
                <dd>{resourcesText(c.Machine, t)}</dd>
              </div>
              <div>
                <dt>{t('runnersPage.inspectorReserved')}</dt>
                <dd>{resourcesText(c.Reserved, t)}</dd>
              </div>
              <div>
                <dt>{t('runnersPage.inspectorAllocatable')}</dt>
                <dd>{resourcesText(c.Allocatable, t)}</dd>
              </div>
              <div>
                <dt>{t('runnersPage.inspectorAllocated')}</dt>
                <dd title={t('runners.allocTitle', { reserved: resourcesText(c.Reserved, t), max: c.MaxJobs })}>
                  {resourcesText(c.Allocated, t)}
                </dd>
              </div>
              <div>
                <dt>{t('runnersPage.inspectorMaxJobs')}</dt>
                <dd className="num">{c.MaxJobs}</dd>
              </div>
              {(cpuPct !== null || memPct !== null) && (
                <div className={css.specFull}>
                  <dt>{t('runners.factAlloc')}</dt>
                  <dd>
                    <CapacityBars capacity={c} twoCol />
                  </dd>
                </div>
              )}
              {c.Limits.length > 0 && (
                <div className={css.specFull}>
                  <dt>{t('runnersPage.inspectorLimits')}</dt>
                  <dd>{limitsText(c, t).join(t('list.separator'))}</dd>
                </div>
              )}
            </>
          ) : (
            <div className={css.specFull}>
              <dt>{t('runners.factSpec')}</dt>
              <dd className={css.muted}>{t('runners.specNotReported')}</dd>
            </div>
          )}
        </dl>
      </BoxRow>
    </Box>
  )
}

function UpgradeHistorySection({ items }: { items: UpgradeRequest[] }) {
  const t = useT()
  const hasAlert = items.some((q) => q.State === 'pending' || q.State === 'failed')
  const [userOpen, setUserOpen] = useState<boolean | null>(null)
  const open = userOpen ?? hasAlert

  if (items.length === 0) {
    return (
      <Box as="section" aria-labelledby="history-title">
        <BoxHeader title={t('runner.history')} id="history-title" />
        <BoxRow className={css.muted}>{t('runner.historyEmpty')}</BoxRow>
      </Box>
    )
  }

  const latest = items[0]
  const cols = {
    version: t('runner.colVersion'),
    state: t('runner.colState'),
    actor: t('runner.colActor'),
    created: t('runner.colCreated'),
    finished: t('runner.colFinished'),
  }
  const pendingCount = items.filter((q) => q.State === 'pending').length
  const failedCount = items.filter((q) => q.State === 'failed').length

  return (
    <CollapsibleGroup
      title={t('runner.history')}
      count={items.length}
      label={t('runner.history')}
      summary={
        latest ? (
          <span>
            {t('runnerDetail.historyLatest', {
              from: latest.From || '—',
              version: latest.Version,
              state: requestStateText(latest.State, t),
            })}
          </span>
        ) : undefined
      }
      chips={
        pendingCount > 0 || failedCount > 0 ? (
          <>
            {pendingCount > 0 && <Label variant="accent">{requestStateText('pending', t)}</Label>}
            {failedCount > 0 && <Label variant="danger">{requestStateText('failed', t)}</Label>}
          </>
        ) : undefined
      }
      open={open}
      onToggle={() => setUserOpen(!open)}
    >
      <div className={table.scroll} role="region" tabIndex={0} aria-label={t('runner.history')}>
        <table className={table.table} aria-label={t('runner.history')}>
          <thead>
            <tr>
              <th scope="col">{cols.version}</th>
              <th scope="col">{cols.state}</th>
              <th scope="col">{cols.actor}</th>
              <th scope="col">{cols.created}</th>
              <th scope="col">{cols.finished}</th>
            </tr>
          </thead>
          <tbody>
            {items.map((q) => (
              <tr key={q.ID}>
                <td data-label={cols.version} className={table.mono}>
                  {q.From || '—'} → {q.Version}
                </td>
                <td data-label={cols.state}>
                  <Label
                    variant={
                      q.State === 'failed'
                        ? 'danger'
                        : q.State === 'succeeded'
                          ? 'success'
                          : q.State === 'pending'
                            ? 'accent'
                            : 'secondary'
                    }
                  >
                    {requestStateText(q.State, t)}
                  </Label>
                  {q.Error && <div className={q.State === 'failed' ? table.err : css.muted}>{q.Error}</div>}
                </td>
                <td data-label={cols.actor}>{q.Actor}</td>
                <td data-label={cols.created} className={table.nowrap}>
                  <Ago t={q.Created} />
                </td>
                <td data-label={cols.finished} className={table.nowrap}>
                  <Ago t={q.Finished} fallback="—" />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </CollapsibleGroup>
  )
}

function Runner({ data, env }: PageProps<Data>) {
  const t = useT()
  const admin = env.Session?.Admin ?? false
  const r: RunnerView = data.Runner
  const u = r.Upgrade
  const c = r.Capacity
  const [pendingOp, setPendingOp] = useState<RunnerConfirmOp | null>(null)

  useLive((!!u && (upgrading(u) !== null || u.CheckPending)) || r.Jobs.length > 0)

  const uTone = u && !r.Revoked ? upgradeTone(r, u) : null
  const cpuPct = c ? usagePercent(parseCPU(c.Allocated.CPU), parseCPU(c.Allocatable.CPU)) : null
  const cacheHref = `/runners/cache/${encodeURIComponent(r.Name)}`
  const reenrollHref = `/runners/new?name=${encodeURIComponent(r.Name)}&pool=${encodeURIComponent(r.Pool)}`

  const kpiItems: KpiItem[] = [
    {
      key: 'jobs',
      label: t('runnerDetail.kpiJobs'),
      value: c ? `${r.Jobs.length} / ${c.MaxJobs}` : String(r.Jobs.length),
      tone: r.Jobs.length > 0 ? 'accent' : 'default',
      sub:
        r.Jobs.length === 0
          ? runnerIdle(r, t)
          : r.Drain
            ? t('runners.pausedWaiting', { count: r.Jobs.length })
            : t('runnerDetail.kpiJobsRunning', { count: r.Jobs.length }),
    },
    c
      ? {
          key: 'capacity',
          label: t('runnerDetail.kpiCapacity'),
          value: t('runnerDetail.kpiCpuValue', { allocated: c.Allocated.CPU, allocatable: c.Allocatable.CPU }),
          progress:
            cpuPct !== null ? (
              <ProgressBar
                progress={cpuPct}
                barSize="small"
                aria-label={t('runnersPage.cpuAllocationLabel', { pct: cpuPct })}
              />
            ) : undefined,
          sub: t('runnerDetail.kpiMemSub', { allocated: c.Allocated.Memory, allocatable: c.Allocatable.Memory }),
        }
      : {
          key: 'capacity',
          label: t('runnerDetail.kpiCapacity'),
          value: t('runners.notReported'),
          sub: t('runners.specNotReported'),
        },
    {
      key: 'version',
      label: t('runnerDetail.kpiVersion'),
      value: <span className="mono">{shortVersion(r.Version) || '—'}</span>,
      tone: uTone ? upgradeKpiTone(uTone) : 'default',
      sub: u && !r.Revoked ? upgradeStateText(r, u, t) : t('runner.noUpgrade'),
    },
    {
      key: 'cache',
      label: t('runners.factCache'),
      value: r.CacheReportedAt ? size(r.CacheBytes) : t('runners.notReported'),
      href: cacheHref,
      sub: r.CacheReportedAt ? (
        <Trans id="runnerDetail.kpiCacheUpdated" tags={{ ago: () => <Ago t={r.CacheReportedAt} /> }} />
      ) : (
        t('runnerDetail.kpiCacheEmpty')
      ),
    },
  ]

  return (
    <div className={css.page}>
      <Breadcrumbs>
        <Breadcrumbs.Item href="/runners">{t('runners.title')}</Breadcrumbs.Item>
        <Breadcrumbs.Item href={runnerURL(r.Name)} selected>
          {r.Name}
        </Breadcrumbs.Item>
      </Breadcrumbs>

      <PageHeader
        title={r.Name}
        description={
          <span className={css.headMeta}>
            <RunnerLabels runner={r} />
            <span>{t('runner.description', { kind: t('runnerKind.ci'), pool: r.Pool })}</span>
          </span>
        }
        actions={
          <>
            {admin && !r.Revoked &&
              (r.Drain ? (
                <Form
                  action={`/runners/${encodeURIComponent(r.Name)}/undrain`}
                  aria-label={t('runners.undrainLabel', { name: r.Name })}
                >
                  <input type="hidden" name="return_to" value="detail" />
                  <SubmitButton leadingVisual={PlayIcon} title={t('runners.undrainTitle')}>
                    {t('runners.undrain')}
                  </SubmitButton>
                </Form>
              ) : (
                <Button type="button" onClick={() => setPendingOp('drain')}>
                  {t('runners.drain')}
                </Button>
              ))}
            <LinkButton href={cacheHref} leadingVisual={DatabaseIcon}>
              {t('runner.cache')}
            </LinkButton>
            {admin && (
              <ActionMenu>
                <ActionMenu.Anchor>
                  <IconButton
                    icon={KebabHorizontalIcon}
                    variant="invisible"
                    aria-label={t('runnersPage.moreActions', { name: r.Name })}
                  />
                </ActionMenu.Anchor>
                <ActionMenu.Overlay align="end" width="small">
                  <ActionList>
                    <ActionList.LinkItem href={reenrollHref}>{t('runners.reenroll')}</ActionList.LinkItem>
                    <ActionList.Divider />
                    {r.Revoked ? (
                      r.Jobs.length > 0 ? (
                        <ActionList.Item disabled>{t('runners.deleteAfterJobs', { count: r.Jobs.length })}</ActionList.Item>
                      ) : (
                        <ActionList.Item variant="danger" onSelect={() => setPendingOp('delete')}>
                          {t('runners.delete')}
                        </ActionList.Item>
                      )
                    ) : (
                      <ActionList.Item variant="danger" onSelect={() => setPendingOp('revoke')}>
                        {t('runners.revoke')}
                      </ActionList.Item>
                    )}
                  </ActionList>
                </ActionMenu.Overlay>
              </ActionMenu>
            )}
          </>
        }
      />

      <KpiDeck items={kpiItems} label={t('runnerDetail.kpiLabel')} columns={4} />

      <DetailAttentionBanner runner={r} offlineAfter={data.OfflineAfter} />

      <RunningJobsSection runner={r} />

      <UpgradeSection
        runner={r}
        registry={data.Registry}
        registryDefault={data.RegistryDefault}
        longPoll={data.LongPoll}
        admin={admin}
      />

      <SpecsSection runner={r} offlineAfter={data.OfflineAfter} />

      <UpgradeHistorySection items={data.History} />

      <RunnerConfirmDialog
        runner={pendingOp ? r : null}
        op={pendingOp}
        fields={pendingOp === 'delete' ? {} : { return_to: 'detail' }}
        longPoll={data.LongPoll}
        leaseTTL={data.LeaseTTL}
        onClose={() => setPendingOp(null)}
      />
    </div>
  )
}

export default definePage(schema, Runner)
