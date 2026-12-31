import { ConfirmationDialog } from '@primer/react'
import { useCallback, useEffect, useRef, useState } from 'react'
import { useRefreshLock } from '../../app/live'
import { useRouter } from '../../app/router'
import { connLabel, type RunnerView } from '../../components/RunnerSchema'
import { Trans, useT, type Tags } from '../../i18n/locale'
import css from './runners.module.css'

export type RunnerConfirmOp = 'drain' | 'revoke' | 'delete'

const rich: Tags = { b: (c) => <b>{c}</b>, code: (c) => <code>{c}</code> }

export function useRunnerUndrain() {
  const { submit } = useRouter()
  const [busy, setBusy] = useState(false)
  const mounted = useRef(true)
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])
  useRefreshLock(busy)

  const undrain = useCallback(
    (name: string, fields: Record<string, string>) => {
      if (busy) return
      setBusy(true)
      const body = new URLSearchParams(fields)
      void submit({ action: `/runners/${encodeURIComponent(name)}/undrain`, body }).finally(() => {
        if (mounted.current) setBusy(false)
      })
    },
    [busy, submit],
  )

  return { busy, undrain }
}

export function RunnerConfirmDialog({
  runner,
  op,
  fields,
  longPoll,
  leaseTTL,
  onClose,
}: {
  runner: RunnerView | null
  op: RunnerConfirmOp | null
  fields: Record<string, string>
  longPoll: number
  leaseTTL: number
  onClose: () => void
}) {
  const { submit } = useRouter()
  const t = useT()
  const [busy, setBusy] = useState(false)
  const mounted = useRef(true)
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  const open = runner !== null && op !== null
  useRefreshLock(open || busy)
  if (!open) return null

  const name = runner.Name
  const n = runner.Jobs.length
  const danger = op !== 'drain'

  const handleClose = (gesture: 'confirm' | 'close-button' | 'cancel' | 'escape') => {
    if (busy) return
    if (gesture !== 'confirm') {
      onClose()
      return
    }
    setBusy(true)
    const body = new URLSearchParams(fields)
    void submit({ action: `/runners/${encodeURIComponent(name)}/${op}`, body }).finally(() => {
      if (mounted.current) {
        setBusy(false)
        onClose()
      }
    })
  }

  let title: string
  let confirmLabel: string
  if (op === 'drain') {
    title = t('runners.drainTitle', { name })
    confirmLabel = t('runners.drainConfirm')
  } else if (op === 'revoke') {
    title = t('runners.revokeTitle', { name })
    confirmLabel = t('runners.revokeConfirm', { name })
  } else {
    title = t('runners.deleteTitle', { name })
    confirmLabel = t('runners.deleteConfirm', { name })
  }

  return (
    <ConfirmationDialog
      title={title}
      onClose={handleClose}
      confirmButtonContent={confirmLabel}
      cancelButtonContent={t('form.cancel')}
      confirmButtonType={danger ? 'danger' : 'primary'}
      confirmButtonLoading={busy}
    >
      {op === 'drain' && (
        <ul className={css.confirmList}>
          <li>{t('runners.drainNote1', { name, poll: longPoll })}</li>
          <li>{n > 0 ? t('runners.drainNoteBusy', { count: n }) : t('runners.drainNoteIdle')}</li>
          <li>{t('runners.drainNote3')}</li>
        </ul>
      )}
      {op === 'revoke' && (
        <>
          <p className={css.confirmLead}>{t('runners.revokeLead', { pool: runner.Pool, conn: connLabel(runner, t), count: n })}</p>
          <ul className={css.confirmList}>
            <li>{t('runners.revokeNote1', { name })}</li>
            {n > 0 ? (
              <li>
                <Trans
                  id="runners.revokeNoteBusy"
                  params={{
                    count: n,
                    jobs: runner.Jobs.map((j) => j.Name).join(t('runner.enumSeparator')),
                    lease: leaseTTL,
                  }}
                  tags={rich}
                />
              </li>
            ) : (
              <li>{t('runners.revokeNoteIdle')}</li>
            )}
            <li>{t('runners.revokeNote3')}</li>
            <li>
              <Trans id="runners.revokeNote4" params={{ name }} tags={rich} />
            </li>
          </ul>
        </>
      )}
      {op === 'delete' && (
        <ul className={css.confirmList}>
          <li>{t('runners.deleteNote1', { name })}</li>
          <li>{t('runners.deleteNote2', { name })}</li>
          <li>{t('runners.deleteNote3', { name })}</li>
        </ul>
      )}
    </ConfirmationDialog>
  )
}
