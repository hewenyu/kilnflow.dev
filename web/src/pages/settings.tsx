import {
  AlertIcon,
  CheckCircleIcon,
  CloudIcon,
  KeyIcon,
  OrganizationIcon,
  SearchIcon,
} from '@primer/octicons-react'
import { LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { AttentionBox, type AttentionItem } from '../components/AttentionBox'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { CollapsibleGroup } from '../components/CollapsibleGroup'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../components/FilterToolbar'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Trans, useT } from '../i18n/locale'
import { list } from '../lib/envelope'
import { useSessionState } from '../lib/sessionState'
import { dockerFieldLabels, settingsTags, withLink } from './settings/common'
import { AccountConnCard, mergeAccountConns } from './settings/conn_parts'
import { dockerViewSchema, npmViewSchema } from './settings/schemas'
import css from './settings.module.css'

// 设置 · 连接与发布凭据：按 GitHub 账号统一聚合 Docker Hub 与 npm 凭据，优先呈现需关注项与概览指标。

const schema = z.object({
  Section: z.string(),
  Docker: list(dockerViewSchema),
  Npm: list(npmViewSchema),
})
type Data = z.infer<typeof schema>

const STATUS_VALUES = ['all', 'configured', 'attention', 'unconfigured'] as const
type StatusFilter = (typeof STATUS_VALUES)[number]

interface ConnUIState {
  query: string
  status: StatusFilter
  showUnconfigured: boolean
}

const DEFAULT_UI_STATE: ConnUIState = {
  query: '',
  status: 'all',
  showUnconfigured: false,
}

const uiStateSchema = z.object({
  query: z.string().default(''),
  status: z.enum(STATUS_VALUES).default('all'),
  showUnconfigured: z.boolean().default(false),
})

function parseConnUIState(raw: unknown): ConnUIState | null {
  const res = uiStateSchema.safeParse(raw)
  return res.success ? res.data : null
}

function Settings({ data }: PageProps<Data>) {
  const t = useT()
  const accounts = mergeAccountConns(data.Docker, data.Npm)
  const [ui, setUI] = useSessionState('kiln.settings.conn.ui.v1', DEFAULT_UI_STATE, parseConnUIState)

  const dockerReadyCount = accounts.filter((a) => a.dockerReady).length
  const dockerVerifiedCount = accounts.filter((a) => a.docker?.Status === 'verified').length
  const npmReadyCount = accounts.filter((a) => a.npmReady).length
  const configuredAccounts = accounts.filter((a) => a.configured)
  const unconfiguredAccounts = accounts.filter((a) => a.unconfigured)
  const attentionAccounts = accounts.filter((a) => a.needsAttention)

  const attentionItems: AttentionItem[] = []
  for (const a of accounts) {
    const d = a.docker
    if (d && d.Status === 'incomplete') {
      const missing = d.Missing.map((f) => t(dockerFieldLabels[f])).join(t('list.enum'))
      attentionItems.push({
        key: `incomplete:${a.account}`,
        severity: 'attention',
        badge: t('dockerStatus.incomplete'),
        title: `${t('settingsConn.dockerService')} · ${a.account}`,
        detail: t('settingsConn.missing', { fields: missing }),
        action: (
          <LinkButton href={d.URL} size="small">
            {t('settingsConn.completeConfig')}
          </LinkButton>
        ),
      })
    }
    if (d && d.Env && d.Env.OverriddenIn.length > 0) {
      attentionItems.push({
        key: `override:${a.account}`,
        severity: 'attention',
        badge: t('settingsConn.overrideBadge'),
        title: `${t('settingsConn.dockerService')} · ${a.account}`,
        detail: (
          <Trans
            id="docker.override"
            params={{ repos: d.Env.OverriddenIn.join(', '), env: d.Env.name }}
            tags={settingsTags}
          />
        ),
        action: (
          <LinkButton href={d.Env.URL} size="small">
            {t('settingsConn.viewOverride')}
          </LinkButton>
        ),
      })
    }
  }

  const showToolbar = accounts.length >= 2
  const effectiveStatus: StatusFilter =
    !showToolbar || (ui.status === 'attention' && attentionAccounts.length === 0) ? 'all' : ui.status
  const q = showToolbar ? ui.query.trim().toLowerCase() : ''
  const matchesQuery = (account: string) => q === '' || account.toLowerCase().includes(q)
  const matchesStatus = (a: (typeof accounts)[number]) => {
    if (effectiveStatus === 'configured') return a.configured
    if (effectiveStatus === 'attention') return a.needsAttention
    if (effectiveStatus === 'unconfigured') return a.unconfigured
    return true
  }

  const filtered = accounts.filter((a) => matchesQuery(a.account) && matchesStatus(a))
  const foldUnconfigured =
    q === '' &&
    effectiveStatus === 'all' &&
    accounts.length > 3 &&
    configuredAccounts.length > 0 &&
    unconfiguredAccounts.length > 0

  const resetFilters = () => setUI((prev) => ({ ...prev, query: '', status: 'all' }))

  const kpis: KpiItem[] = [
    {
      key: 'docker',
      label: t('settingsConn.dockerService'),
      value: `${dockerReadyCount} / ${accounts.length}`,
      tone: dockerReadyCount > 0 ? 'accent' : 'default',
      sub: t('settingsConn.kpiDockerSub', { verified: dockerVerifiedCount }),
    },
    {
      key: 'npm',
      label: t('settingsConn.npmService'),
      value: `${npmReadyCount} / ${accounts.length}`,
      tone: npmReadyCount > 0 ? 'accent' : 'default',
      sub: t('settingsConn.kpiNpmSub'),
    },
    attentionItems.length === 0
      ? {
          key: 'attention',
          label: t('settingsConn.kpiAttention'),
          value: t('settingsConn.kpiHealthy'),
          icon: <CheckCircleIcon size={16} aria-hidden />,
          tone: 'ok',
          sub: t('settingsConn.kpiHealthySub'),
        }
      : {
          key: 'attention',
          label: t('settingsConn.kpiAttention'),
          value: attentionItems.length,
          icon: <AlertIcon size={16} aria-hidden />,
          tone: 'warn',
          active: showToolbar && effectiveStatus === 'attention',
          onClick: showToolbar
            ? () =>
                setUI((prev) => ({
                  ...prev,
                  status: prev.status === 'attention' ? 'all' : 'attention',
                }))
            : undefined,
          sub: showToolbar
            ? t('settingsConn.kpiAttentionSub', { count: attentionItems.length })
            : t('settingsConn.kpiAttentionSingleSub', { count: attentionItems.length }),
        },
  ]

  const pills: FilterPill<StatusFilter>[] = [
    { value: 'all', label: t('settingsConn.filterAll'), count: accounts.length },
    { value: 'configured', label: t('settingsConn.filterConfigured'), count: configuredAccounts.length },
    ...(attentionAccounts.length > 0
      ? [
          {
            value: 'attention' as const,
            label: t('settingsConn.filterAttention'),
            count: attentionAccounts.length,
            tone: 'warn' as const,
          },
        ]
      : []),
    { value: 'unconfigured', label: t('settingsConn.filterUnconfigured'), count: unconfiguredAccounts.length },
  ]

  return (
    <SettingsLayout section={data.Section}>
      <Subhead description={t('settingsConn.description')}>{t('settingsNav.conn')}</Subhead>

      {accounts.length > 0 ? (
        <div className={css.stack}>
          <KpiDeck items={kpis} columns={3} label={t('settingsConn.kpiLabel')} />

          <AttentionBox title={t('settingsConn.attentionTitle')} items={attentionItems} />

          {accounts.length >= 2 && (
            <FilterToolbar
              search={{
                value: ui.query,
                onChange: (query) => setUI((prev) => ({ ...prev, query })),
                placeholder: t('settingsConn.searchPlaceholder'),
                label: t('settingsConn.searchPlaceholder'),
              }}
              pills={pills}
              pillsLabel={t('settingsConn.filterLabel')}
              activePill={effectiveStatus}
              onPillChange={(status) => setUI((prev) => ({ ...prev, status }))}
              hasActiveFilters={q !== '' || effectiveStatus !== 'all'}
              onClear={resetFilters}
            />
          )}

          {foldUnconfigured ? (
            <>
              <div className={css.cards}>
                {configuredAccounts.map((conn) => (
                  <AccountConnCard key={conn.account} conn={conn} />
                ))}
              </div>
              <CollapsibleGroup
                title={t('settingsConn.unconfiguredGroup')}
                count={unconfiguredAccounts.length}
                summary={t('settingsConn.unconfiguredGroupSummary')}
                open={ui.showUnconfigured}
                onToggle={() => setUI((prev) => ({ ...prev, showUnconfigured: !prev.showUnconfigured }))}
              >
                <div className={css.foldedCards}>
                  {unconfiguredAccounts.map((conn) => (
                    <AccountConnCard key={conn.account} conn={conn} />
                  ))}
                </div>
              </CollapsibleGroup>
            </>
          ) : filtered.length > 0 ? (
            <div className={css.cards}>
              {filtered.map((conn) => (
                <AccountConnCard key={conn.account} conn={conn} />
              ))}
            </div>
          ) : (
            <Box>
              <EmptyState
                icon={SearchIcon}
                title={t('settingsConn.noMatch')}
                secondary={{ label: t('ui.clearFilters'), onClick: resetFilters }}
              >
                {t('settingsConn.noMatchHint')}
              </EmptyState>
            </Box>
          )}
        </div>
      ) : (
        <Box>
          <EmptyState icon={OrganizationIcon} title={t('settingsConn.emptyTitle')}>
            <Trans id="settingsConn.emptyText" tags={withLink('/settings/repos')} />
          </EmptyState>
        </Box>
      )}

      <Box as="section" aria-labelledby="related-config-title" className={css.related}>
        <BoxHeader id="related-config-title" title={t('settingsConn.relatedTitle')} />
        <BoxRow hoverable className={css.relatedRow}>
          <div className={css.relatedMain}>
            <div className={css.relatedHead}>
              <CloudIcon className={css.serviceIcon} aria-hidden />
              <span className={css.serviceName}>{t('settingsNav.autoscaling')}</span>
            </div>
            <p className={css.relatedDesc}>{t('settingsConn.autoscalingShort')}</p>
          </div>
          <LinkButton href="/settings/autoscaling" size="small">
            {t('settingsConn.manageAutoscaling')}
          </LinkButton>
        </BoxRow>
        <BoxRow hoverable className={css.relatedRow}>
          <div className={css.relatedMain}>
            <div className={css.relatedHead}>
              <KeyIcon className={css.serviceIcon} aria-hidden />
              <span className={css.serviceName}>{t('settingsNav.vars')}</span>
            </div>
            <p className={css.relatedDesc}>{t('settingsConn.varsShort')}</p>
          </div>
          <LinkButton href="/settings/variables" size="small">
            {t('settingsConn.manageVars')}
          </LinkButton>
        </BoxRow>
      </Box>
    </SettingsLayout>
  )
}

export default definePage(schema, Settings)
