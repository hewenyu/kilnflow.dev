import { EyeIcon, KebabHorizontalIcon, PlayIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, IconButton, Label } from '@primer/react'
import { BoxRow } from '../../components/Box'
import { Form, SubmitButton } from '../../components/Form'
import {
  resourcesText,
  runnerIdle,
  upgradeStateText,
  upgradeTone,
  type RunnerView,
} from '../../components/RunnerSchema'
import { RunnerIcon } from '../../components/RunnerStatus'
import { Ago } from '../../components/Time'
import { Trans, useT } from '../../i18n/locale'
import { shortVersion, size } from '../../lib/format'
import { runnerURL } from './metrics'
import type { RunnerConfirmOp } from './RunnerOpDialogs'
import css from './runners.module.css'

function RowStatusLabels({ runner: r, hidePool }: { runner: RunnerView; hidePool: boolean }) {
  const t = useT()
  return (
    <>
      {r.Revoked ? (
        <Label variant="danger">{t('runnerConn.revoked')}</Label>
      ) : !r.Online ? (
        <>
          <Label variant="attention">{t('runnerConn.offline')}</Label>
          {r.Drain && <Label variant="secondary">{t('runnerAccept.paused')}</Label>}
        </>
      ) : r.Drain ? (
        <Label variant="attention">{t('runnerAccept.paused')}</Label>
      ) : (
        <Label variant="success">{t('runnerAccept.accepting')}</Label>
      )}
      {!hidePool && (
        <Label variant="secondary" title="pool">
          {r.Pool}
        </Label>
      )}
      {r.Ephemeral && r.Spot ? (
        <Label variant="accent">{t('runnersPage.badgeEphemeralSpot')}</Label>
      ) : r.Ephemeral ? (
        <Label variant="secondary">{t('runnerType.ephemeral')}</Label>
      ) : r.Spot ? (
        <Label variant="accent">{t('runnerType.spot')}</Label>
      ) : null}
    </>
  )
}

function RowWorkload({ runner: r }: { runner: RunnerView }) {
  const t = useT()
  if (r.Jobs.length > 0) {
    const first = r.Jobs[0]
    const extra = r.Jobs.length - 1
    return (
      <span className={css.metaItem}>
        {first && (
          <a href={`/jobs/${first.JobID}`} className={css.jobLink}>
            {first.Name}
          </a>
        )}
        {extra > 0 && <span>{t('runnersPage.moreJobs', { count: extra })}</span>}
        {r.Capacity && <span className="num">{t('runnersPage.jobsRatio', { running: r.Jobs.length, max: r.Capacity.MaxJobs })}</span>}
      </span>
    )
  }
  if (r.Revoked) {
    return <span className={css.metaItem}>{t('runnerIdle.revoked')}</span>
  }
  if (!r.Online) {
    return (
      <span className={css.metaItem}>
        <Trans id="runnersPage.offlineSince" tags={{ ago: () => <Ago t={r.LastSeen} fallback={t('runners.never')} /> }} />
      </span>
    )
  }
  if (r.Capacity) {
    const spec = resourcesText(r.Capacity.Nominal ?? r.Capacity.Allocatable, t)
    return (
      <span className={css.metaItem}>
        {t(r.Drain ? 'runnersPage.pausedCapacity' : 'runnersPage.idleCapacity', { spec })}
      </span>
    )
  }
  return <span className={css.metaItem}>{runnerIdle(r, t)}</span>
}

export function RunnerRow({
  runner: r,
  hidePool,
  admin,
  serverState,
  serverPool,
  onInspect,
  onRequestOp,
  onUndrain,
}: {
  runner: RunnerView
  hidePool: boolean
  admin: boolean
  serverState: string
  serverPool: string
  onInspect: (runner: RunnerView) => void
  onRequestOp: (runner: RunnerView, op: RunnerConfirmOp) => void
  onUndrain: (name: string) => void
}) {
  const t = useT()
  const ver = shortVersion(r.Version)
  const u = r.Upgrade
  const uTone = u && !r.Revoked ? upgradeTone(r, u) : null
  const showUpgradeChip = uTone === 'bad' || uTone === 'warn' || uTone === 'run'
  const upgradeText = u && showUpgradeChip ? upgradeStateText(r, u, t) : ''
  const detailHref = runnerURL(r.Name)
  const cacheHref = `/runners/cache/${encodeURIComponent(r.Name)}`
  const reenrollHref = `/runners/new?name=${encodeURIComponent(r.Name)}&pool=${encodeURIComponent(r.Pool)}`

  return (
    <BoxRow as="li" id={`r-${r.ID}`} className={`${css.row ?? ''} ${r.Revoked ? (css.revoked ?? '') : ''}`}>
      <span className={css.icon}>
        <RunnerIcon runner={r} running={r.Jobs.length} />
      </span>
      <div className={css.main}>
        <div className={css.head}>
          <h3 className={css.name}>
            <a href={detailHref}>{r.Name}</a>
          </h3>
          <RowStatusLabels runner={r} hidePool={hidePool} />
        </div>
        <div className={css.meta}>
          <span className={`${css.metaItem ?? ''} mono`}>
            {r.Platforms.length > 0 ? r.Platforms.join(', ') : '—'}
          </span>
          <RowWorkload runner={r} />
          {(r.Version || showUpgradeChip) && (
            <span className={css.metaItem}>
              {r.Version && (
                <span className="mono" title={r.Version}>
                  {ver}
                </span>
              )}
              {showUpgradeChip && (
                <a
                  href={detailHref}
                  className={css.upgradeLink}
                  aria-label={t('runners.upgradeLabel', { name: r.Name, state: upgradeText })}
                >
                  <Label variant={uTone === 'bad' ? 'danger' : uTone === 'run' ? 'accent' : 'attention'}>
                    {upgradeText}
                  </Label>
                </a>
              )}
            </span>
          )}
          {(r.CacheReportedAt || !r.Revoked) && (
            <span className={css.metaItem}>
              <a href={cacheHref} className={css.cacheLink} aria-label={t('runners.cacheLabel', { name: r.Name })}>
                {r.CacheReportedAt ? t('runnersPage.cacheSize', { size: size(r.CacheBytes) }) : t('runnersPage.cacheUnreported')}
              </a>
            </span>
          )}
        </div>
      </div>
      <div className={css.ops}>
        <IconButton
          icon={EyeIcon}
          variant="invisible"
          size="small"
          aria-label={t('runnersPage.inspectRunner', { name: r.Name })}
          onClick={() => onInspect(r)}
        />
        {admin && !r.Revoked && r.Drain && (
          <Form action={`/runners/${encodeURIComponent(r.Name)}/undrain`} aria-label={t('runners.undrainLabel', { name: r.Name })}>
            <input type="hidden" name="state" value={serverState} />
            <input type="hidden" name="pool" value={serverPool} />
            <SubmitButton size="small" leadingVisual={PlayIcon} title={t('runners.undrainTitle')}>
              {t('runners.undrain')}
            </SubmitButton>
          </Form>
        )}
        {admin && (
          <ActionMenu>
            <ActionMenu.Anchor>
              <IconButton
                icon={KebabHorizontalIcon}
                variant="invisible"
                size="small"
                aria-label={t('runnersPage.moreActions', { name: r.Name })}
              />
            </ActionMenu.Anchor>
            <ActionMenu.Overlay align="end" width="small">
              <ActionList>
                {r.Revoked ? (
                  <>
                    <ActionList.LinkItem href={detailHref}>{t('runnersPage.menuDetail')}</ActionList.LinkItem>
                    <ActionList.LinkItem href={cacheHref}>{t('runner.cache')}</ActionList.LinkItem>
                    <ActionList.LinkItem href={reenrollHref}>{t('runners.reenroll')}</ActionList.LinkItem>
                    <ActionList.Divider />
                    {r.Jobs.length > 0 ? (
                      <ActionList.Item disabled>{t('runners.deleteAfterJobs', { count: r.Jobs.length })}</ActionList.Item>
                    ) : (
                      <ActionList.Item variant="danger" onSelect={() => onRequestOp(r, 'delete')}>
                        {t('runners.delete')}
                      </ActionList.Item>
                    )}
                  </>
                ) : (
                  <>
                    {r.Drain ? (
                      <ActionList.Item onSelect={() => onUndrain(r.Name)}>{t('runners.undrain')}</ActionList.Item>
                    ) : (
                      <ActionList.Item onSelect={() => onRequestOp(r, 'drain')}>{t('runners.drain')}</ActionList.Item>
                    )}
                    <ActionList.LinkItem href={detailHref}>{t('runnersPage.menuDetailUpgrade')}</ActionList.LinkItem>
                    <ActionList.LinkItem href={cacheHref}>{t('runner.cache')}</ActionList.LinkItem>
                    <ActionList.Divider />
                    <ActionList.Item variant="danger" onSelect={() => onRequestOp(r, 'revoke')}>
                      {t('runners.revoke')}
                    </ActionList.Item>
                  </>
                )}
              </ActionList>
            </ActionMenu.Overlay>
          </ActionMenu>
        )}
      </div>
    </BoxRow>
  )
}
