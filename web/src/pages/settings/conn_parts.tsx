import { ContainerIcon, OrganizationIcon, PackageIcon } from '@primer/octicons-react'
import { Label, LinkButton } from '@primer/react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { DisclosurePanel, type DisclosureFact } from '../../components/CollapsibleGroup'
import { Ago } from '../../components/Time'
import { Trans, useT } from '../../i18n/locale'
import {
  DockerStatusLabel,
  NpmStatusLabel,
  RefPolicy,
  dockerFieldLabels,
  settingsCss,
  settingsTags,
  withLink,
} from './common'
import type { DockerView, NpmView } from './schemas'
import css from '../settings.module.css'

export interface AccountConn {
  account: string
  docker: DockerView | null
  npm: NpmView | null
  dockerReady: boolean
  npmReady: boolean
  incomplete: boolean
  overridden: boolean
  needsAttention: boolean
  configured: boolean
  unconfigured: boolean
}

export function mergeAccountConns(docker: readonly DockerView[], npm: readonly NpmView[]): AccountConn[] {
  const npmByAccount = new Map<string, NpmView>()
  for (const n of npm) npmByAccount.set(n.Account, n)

  const seen = new Set<string>()
  const out: AccountConn[] = []
  const push = (account: string, d: DockerView | null, n: NpmView | null) => {
    seen.add(account)
    const dockerReady = d !== null && (d.Status === 'verified' || d.Status === 'saved')
    const npmReady = n !== null && n.Config !== null
    const incomplete = d !== null && d.Status === 'incomplete'
    const overridden = d !== null && (d.Env?.OverriddenIn.length ?? 0) > 0
    const configured = dockerReady || npmReady || incomplete
    out.push({
      account,
      docker: d,
      npm: n,
      dockerReady,
      npmReady,
      incomplete,
      overridden,
      needsAttention: incomplete || overridden,
      configured,
      unconfigured: !configured,
    })
  }

  for (const d of docker) push(d.Account, d, npmByAccount.get(d.Account) ?? null)
  for (const n of npm) {
    if (!seen.has(n.Account)) push(n.Account, null, n)
  }
  return out
}

function DockerRow({ v }: { v: DockerView }) {
  const t = useT()
  const missing = v.Missing.map((f) => t(dockerFieldLabels[f])).join(t('list.enum'))
  const overridden = (v.Env?.OverriddenIn.length ?? 0) > 0

  const details: DisclosureFact[] = []
  if (v.Status !== 'unconfigured') {
    details.push({
      label: t(dockerFieldLabels.token),
      value: v.Token ? (
        <>
          <span className={settingsCss.ok}>{t('settingsCommon.set')}</span>{' '}
          <span className={settingsCss.muted}>
            · <Ago t={v.Token.UpdatedAt} />
            {v.Token.UpdatedBy && t('settingsCommon.updatedBy', { login: v.Token.UpdatedBy })}
          </span>
        </>
      ) : (
        <span className={settingsCss.muted}>{t('settingsCommon.notSet')}</span>
      ),
    })
    if (v.Token) {
      details.push({
        label: t('docker.verifyLabel'),
        value: v.Verified ? (
          <>
            <span className={settingsCss.ok}>{t('docker.verifiedOK')}</span>{' '}
            <span className={settingsCss.muted}>
              · <code>{v.Verified.Image}:{v.Verified.Version}</code>
              {t('settingsCommon.comma')}
              <Ago t={v.Verified.At} />
            </span>
          </>
        ) : (
          <span className={settingsCss.muted}>{t('docker.notVerified')}</span>
        ),
      })
    }
    details.push({
      label: t('docker.publishRule'),
      value: v.Env ? <RefPolicy env={v.Env} /> : <span className={settingsCss.muted}>{t('docker.ruleOnFirstSave')}</span>,
    })
    if (v.Extra > 0 && v.Env) {
      details.push({
        label: t('settingsConn.extraItems'),
        value: <Trans id="docker.extra" params={{ count: v.Extra }} tags={withLink(v.Env.URL)} />,
      })
    }
    if (overridden && v.Env) {
      details.push({
        label: t('settingsConn.overrideBadge'),
        value: (
          <Trans
            id="docker.override"
            params={{ repos: v.Env.OverriddenIn.join(', '), env: v.Env.name }}
            tags={settingsTags}
          />
        ),
      })
    }
  }

  const ctaLabel =
    v.Status === 'unconfigured'
      ? t('settingsConn.configureDocker')
      : v.Status === 'incomplete'
        ? t('settingsConn.completeConfig')
        : t('settingsConn.editConnection')

  return (
    <BoxRow className={css.serviceRow}>
      <div className={css.serviceMain}>
        <div className={css.serviceHead}>
          <ContainerIcon className={css.serviceIcon} aria-hidden />
          <span className={css.serviceName}>{t('settingsConn.dockerService')}</span>
          <DockerStatusLabel status={v.Status} />
          {overridden && <Label variant="attention">{t('settingsConn.overrideBadge')}</Label>}
        </div>
        <div className={css.serviceSummary}>
          {v.Status === 'unconfigured' && <span className={css.muted}>{t('settingsConn.dockerUnconfiguredSummary')}</span>}
          {v.Status === 'incomplete' && (
            <span className={css.warnText}>{t('settingsConn.missing', { fields: missing })}</span>
          )}
          {(v.Status === 'verified' || v.Status === 'saved') && (
            <span className={css.summaryLine}>
              <code>docker.io/{v.Namespace}/…</code>
              <span className={css.dot} aria-hidden>
                ·
              </span>
              <code>{v.Username}</code>
              {v.Verified ? (
                <>
                  <span className={css.dot} aria-hidden>
                    ·
                  </span>
                  <span className={css.muted}>
                    <code>{v.Verified.Image}:{v.Verified.Version}</code> ({<Ago t={v.Verified.At} />})
                  </span>
                </>
              ) : (
                <>
                  <span className={css.dot} aria-hidden>
                    ·
                  </span>
                  <span className={css.muted}>{t('settingsConn.savedUnverifiedShort')}</span>
                </>
              )}
            </span>
          )}
        </div>
        {details.length > 0 && (
          <DisclosurePanel
            className={css.disclosure}
            label={t('ui.showDetails')}
            openLabel={t('ui.hideDetails')}
            items={details}
          />
        )}
      </div>
      <div className={css.serviceAction}>
        <LinkButton
          href={v.URL}
          size="small"
          variant="default"
          aria-label={t('settingsConn.dockerActionAria', { action: ctaLabel, account: v.Account })}
        >
          {ctaLabel}
        </LinkButton>
      </div>
    </BoxRow>
  )
}

function NpmRow({ v }: { v: NpmView }) {
  const t = useT()
  const c = v.Config
  const ctaLabel = c ? t('settingsConn.editNpm') : t('settingsConn.configureNpm')

  const details: DisclosureFact[] = c
    ? [
        {
          label: t('settingsConn.npmScopeLabel'),
          value: (
            <>
              <code>{c.Scope}</code>
              <span className={settingsCss.muted}>
                {' '}
                · <Trans id="npm.publishedAs" params={{ scope: c.Scope, pkg: '<name>' }} tags={settingsTags} />
              </span>
            </>
          ),
        },
        {
          label: t('settingsConn.npmRegistryLabel'),
          value: <code>{c.Registry}</code>,
        },
        {
          label: t('settingsConn.npmTokenLabel'),
          value: (
            <>
              <span className={settingsCss.ok}>{t('settingsCommon.set')}</span>{' '}
              <span className={settingsCss.muted}>
                · <Ago t={c.UpdatedAt} />
                {c.UpdatedBy && t('settingsCommon.updatedBy', { login: c.UpdatedBy })}
              </span>
            </>
          ),
        },
      ]
    : []

  return (
    <BoxRow className={css.serviceRow}>
      <div className={css.serviceMain}>
        <div className={css.serviceHead}>
          <PackageIcon className={css.serviceIcon} aria-hidden />
          <span className={css.serviceName}>{t('settingsConn.npmService')}</span>
          <NpmStatusLabel v={v} />
        </div>
        <div className={css.serviceSummary}>
          {c ? (
            <span className={css.summaryLine}>
              <code>{c.Scope}</code>
              <span className={css.dot} aria-hidden>
                ·
              </span>
              <code>{c.Registry}</code>
              <span className={css.dot} aria-hidden>
                ·
              </span>
              <span className={settingsCss.ok}>{t('settingsCommon.set')}</span>
              <span className={css.muted}>
                (<Ago t={c.UpdatedAt} />)
              </span>
            </span>
          ) : (
            <span className={css.muted}>{t('settingsConn.npmUnconfiguredSummary')}</span>
          )}
        </div>
        {details.length > 0 && (
          <DisclosurePanel
            className={css.disclosure}
            label={t('ui.showDetails')}
            openLabel={t('ui.hideDetails')}
            items={details}
          />
        )}
      </div>
      <div className={css.serviceAction}>
        <LinkButton
          href={v.URL}
          size="small"
          variant="default"
          aria-label={t('settingsConn.npmActionAria', { action: ctaLabel, account: v.Account })}
        >
          {ctaLabel}
        </LinkButton>
      </div>
    </BoxRow>
  )
}

export function AccountConnCard({ conn }: { conn: AccountConn }) {
  const t = useT()
  const titleID = `account-conn-${conn.account}`
  return (
    <Box as="section" aria-labelledby={titleID}>
      <BoxHeader
        id={titleID}
        title={
          <span className={css.cardTitle}>
            <OrganizationIcon aria-hidden />
            <span>{conn.account}</span>
          </span>
        }
      >
        {conn.needsAttention ? (
          <Label variant="attention">{t('settingsConn.needsAttention')}</Label>
        ) : conn.dockerReady && conn.npmReady ? (
          <Label variant="success">{t('settingsConn.allReady')}</Label>
        ) : conn.unconfigured ? (
          <Label variant="secondary">{t('settingsCommon.notConfigured')}</Label>
        ) : (
          <Label variant="accent">{t('settingsConn.partialReady')}</Label>
        )}
      </BoxHeader>
      {conn.docker && <DockerRow v={conn.docker} />}
      {conn.npm && <NpmRow v={conn.npm} />}
    </Box>
  )
}
