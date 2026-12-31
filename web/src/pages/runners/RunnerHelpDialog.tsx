import { Dialog } from '@primer/react'
import { Fragment } from 'react'
import { useRefreshLock } from '../../app/live'
import { Trans, useT, type Tags } from '../../i18n/locale'
import type { MsgKey } from '../../i18n/messages'
import css from './runners.module.css'

const rich: Tags = { b: (c) => <b>{c}</b>, code: (c) => <code>{c}</code> }

const HELP_ITEMS: readonly [MsgKey, MsgKey][] = [
  ['runners.helpConnTerm', 'runners.helpConn'],
  ['runners.helpAcceptTerm', 'runners.helpAccept'],
  ['runners.helpPoolTerm', 'runners.helpPool'],
  ['runners.helpPlatformTerm', 'runners.helpPlatform'],
  ['runners.helpExecutorTerm', 'runners.helpExecutor'],
  ['runners.helpRunningTerm', 'runners.helpRunning'],
  ['runners.helpVersionTerm', 'runners.helpVersion'],
  ['runners.helpUpgradeTerm', 'runners.helpUpgrade'],
  ['runners.helpHeartbeatTerm', 'runners.helpHeartbeat'],
  ['runners.helpSpecTerm', 'runners.helpSpec'],
  ['runners.helpAllocTerm', 'runners.helpAlloc'],
  ['runners.helpCacheTerm', 'runners.helpCache'],
]

export function RunnerHelpDialog({
  open,
  offlineAfter,
  leaseTTL,
  longPoll,
  onClose,
}: {
  open: boolean
  offlineAfter: number
  leaseTTL: number
  longPoll: number
  onClose: () => void
}) {
  const t = useT()
  useRefreshLock(open)
  if (!open) return null

  const params = { offline: offlineAfter, lease: leaseTTL, poll: longPoll }

  return (
    <Dialog title={t('runners.helpSummary')} onClose={onClose} width="large">
      <dl className={css.helpKv}>
        {HELP_ITEMS.map(([term, text]) => (
          <Fragment key={term}>
            <dt>{t(term)}</dt>
            <dd>
              <Trans id={text} params={params} tags={rich} />
            </dd>
          </Fragment>
        ))}
      </dl>
    </Dialog>
  )
}
