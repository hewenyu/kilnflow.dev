import { ArrowRightIcon } from '@primer/octicons-react'
import { Button, Dialog, Label, LinkButton, type DialogHeaderProps } from '@primer/react'
import { useRefreshLock } from '../../app/live'
import { BoxRow } from '../../components/Box'
import { DisclosurePanel, type DisclosureFact } from '../../components/CollapsibleGroup'
import { Form, SubmitButton } from '../../components/Form'
import {
  connLabel,
  requestStateText,
  upgradeStateText,
  upgradeTone,
  type RunnerUpgrade,
  type RunnerView,
} from '../../components/RunnerSchema'
import { RunnerIcon } from '../../components/RunnerStatus'
import { Msg, Trans, useLocale, useT } from '../../i18n/locale'
import { isEmpty } from '../../i18n/messages'
import type { FormState } from '../../lib/envelope'
import { clock, shortVersion } from '../../lib/format'
import { FormAlert, TextField, settingsCss, settingsTags, withAgo } from './common'
import { classifyRunnerUpgrade, hasUpgradeDetails, runnerFailureMessage, type UpgradeStatusBucket } from './upgrade_model'
import css from '../settings_upgrade.module.css'

function badgeVariant(bucket: UpgradeStatusBucket): 'danger' | 'accent' | 'attention' | 'success' | 'secondary' {
  switch (bucket) {
    case 'failed':
      return 'danger'
    case 'running':
      return 'accent'
    case 'available':
      return 'attention'
    case 'upToDate':
      return 'success'
    case 'unsupported':
      return 'secondary'
    default: {
      const _exhaustive: never = bucket
      return _exhaustive
    }
  }
}

function ctaLabelKey(bucket: UpgradeStatusBucket) {
  switch (bucket) {
    case 'failed':
      return 'upgradePage.ctaInspectFailed' as const
    case 'running':
      return 'upgradePage.ctaProgress' as const
    case 'available':
      return 'upgradePage.ctaUpgrade' as const
    case 'upToDate':
    case 'unsupported':
      return 'upgradePage.ctaDetail' as const
    default: {
      const _exhaustive: never = bucket
      return _exhaustive
    }
  }
}

function buildDetailFacts(
  r: RunnerView,
  u: RunnerUpgrade,
  t: ReturnType<typeof useT>,
  locale: ReturnType<typeof useLocale>['locale'],
): DisclosureFact[] {
  const items: DisclosureFact[] = []
  if (r.Version) items.push({ label: t('upgradeSettings.version'), value: r.Version, mono: true })
  if (u.Latest) items.push({ label: t('upgradeSettings.latest'), value: u.Latest, mono: true })
  if (u.Package) items.push({ label: t('upgradePage.detailPackage'), value: u.Package, mono: true })
  if (u.Previous) items.push({ label: t('upgradePage.detailPrevious'), value: u.Previous, mono: true })
  if (u.Request) {
    const req = u.Request
    const summaryParts = [`#${req.ID}`, requestStateText(req.State, t)]
    if (req.Actor) summaryParts.push(req.Actor)
    if (req.Created) summaryParts.push(clock(req.Created, locale))
    items.push({ label: t('upgradePage.detailRequest'), value: summaryParts.join(' · ') })
    if (req.Finished) items.push({ label: t('upgradePage.detailFinished'), value: clock(req.Finished, locale) })
  }
  return items
}

export function UpgradeRunnerRow({ runner: r }: { runner: RunnerView }) {
  const t = useT()
  const { locale } = useLocale()
  const u = r.Upgrade
  const bucket = classifyRunnerUpgrade(r)
  const tone = u ? upgradeTone(r, u) : 'muted'
  const failMsg = runnerFailureMessage(u)
  const currentShort = r.Version ? shortVersion(r.Version) : '—'
  const showDiff = Boolean(u?.Latest && r.Version && r.Version.replace(/^v/, '') !== u.Latest.replace(/^v/, ''))

  return (
    <BoxRow as="li" className={css.row}>
      <div className={css.rowMain}>
        <div className={css.rowTop}>
          <RunnerIcon runner={r} running={r.Jobs.length} />
          <a href={r.URL} className={css.runnerName}>
            {r.Name}
          </a>
          {u && <Label variant={badgeVariant(bucket)}>{upgradeStateText(r, u, t)}</Label>}
          {!r.Online && <Label variant="attention">{connLabel(r, t)}</Label>}
          {r.Drain && <Label variant="secondary">{t('runnerAccept.paused')}</Label>}
        </div>

        <div className={css.rowMeta}>
          <span className="mono">{r.Pool}</span>
          {r.Platforms.length > 0 && <span className="mono">{r.Platforms.join(', ')}</span>}
          <span className={css.versionDiff} title={r.Version || undefined}>
            <code className="mono">{currentShort}</code>
            {showDiff && u && (
              <>
                <span aria-hidden>→</span>
                <code className="mono">{u.Latest}</code>
              </>
            )}
            {!showDiff && u && !u.Latest && (
              <span className={settingsCss.muted}>· {t('upgradeSettings.notFound')}</span>
            )}
          </span>
          {u?.CheckPending ? (
            <span className={settingsCss.muted}>{t('upgradeSettings.checkPending')}</span>
          ) : (
            u?.CheckedAt && (
              <span className={settingsCss.muted}>
                <Trans id="upgradeSettings.checkedAt" tags={withAgo(u.CheckedAt)} />
              </span>
            )
          )}
        </div>

        {failMsg && <p className={css.errLine}>{failMsg}</p>}
        {u?.CheckError && (
          <p className={css.errLine}>
            {t('upgradePage.checkErrorPrefix')} {u.CheckError}
          </p>
        )}
        {u && tone === 'muted' && !isEmpty(u.Reason) && (
          <p className={css.reasonLine}>
            <Msg text={u.Reason} />
          </p>
        )}

        {u && hasUpgradeDetails(u) && (
          <DisclosurePanel
            className={css.disclosure}
            label={t('upgradePage.showMetadata')}
            openLabel={t('upgradePage.hideMetadata')}
            items={buildDetailFacts(r, u, t, locale)}
          />
        )}
      </div>

      <div className={css.rowActions}>
        <LinkButton size="small" href={r.URL} trailingAction={ArrowRightIcon}>
          {t(ctaLabelKey(bucket))}
        </LinkButton>
      </div>
    </BoxRow>
  )
}

function RegistryDialogHeader({ dialogLabelId, dialogDescriptionId, title, subtitle, onClose }: DialogHeaderProps) {
  return (
    <Dialog.Header>
      <div className={css.dialogHeaderInner}>
        <div className={css.dialogHeaderText}>
          <h2 id={dialogLabelId} className={css.dialogTitle}>
            {title}
          </h2>
          {subtitle && (
            <p id={dialogDescriptionId} className={css.dialogSubtitle}>
              {subtitle}
            </p>
          )}
        </div>
        <Dialog.CloseButton
          onClose={() => onClose('close-button')}
          onKeyDown={(e) => {
            if (e.key === 'Escape') {
              e.stopPropagation()
              onClose('escape')
            }
          }}
        />
      </div>
    </Dialog.Header>
  )
}

export function RegistryConfigDialog({
  open,
  onClose,
  registry,
  defaultRegistry,
  form,
}: {
  open: boolean
  onClose: () => void
  registry: string
  defaultRegistry: string
  form: FormState
}) {
  const t = useT()
  useRefreshLock(open)
  if (!open) return null

  return (
    <Dialog
      title="npm registry"
      subtitle={t('upgradeSettings.registryDesc')}
      renderHeader={RegistryDialogHeader}
      onClose={onClose}
      width="large"
    >
      <div className={css.dialogBody}>
        <p className={css.currentRegistry}>
          {t('upgradeSettings.current')}
          <code className="mono">{registry || defaultRegistry}</code>
          {registry ? '' : t('upgradeSettings.official')}
        </p>
        <Form action="/settings/runner-upgrade/registry" className={settingsCss.form} aria-label="npm registry">
          <FormAlert form={form} />
          <TextField
            form={form}
            name="registry"
            mono
            label={t('upgradeSettings.registryLabel')}
            caption={<Trans id="upgradeSettings.registryCaption" params={{ registry: defaultRegistry }} tags={settingsTags} />}
          />
          <div className={css.dialogFooter}>
            <Button type="button" onClick={onClose}>
              {t('form.cancel')}
            </Button>
            <SubmitButton variant="primary">{t('settingsForm.save')}</SubmitButton>
          </div>
        </Form>
      </div>
    </Dialog>
  )
}
