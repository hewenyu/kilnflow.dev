import { OrganizationIcon, PlusIcon, RepoIcon, SearchIcon, StackIcon, type Icon } from '@primer/octicons-react'
import { CounterLabel, Label, Link, LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../components/FilterToolbar'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Trans, useT } from '../i18n/locale'
import type { MsgKey } from '../i18n/messages'
import { list } from '../lib/envelope'
import { useSessionState } from '../lib/sessionState'
import { HelpDetails, exprRef, settingsTags, withLink } from './settings/common'
import css from './settings_vars.module.css'

// 设置 · 变量与密钥：按账号级、仓库级、environment 级统一列出作用域并支持即时站内搜索，不跳转离开当前页。

const scopeCountSchema = z.object({
  Name: z.string(),
  URL: z.string(),
  Vars: z.number(),
  Secrets: z.number(),
  /** Docker Hub 连接使用的账号级 environment。 */
  Docker: z.boolean(),
})
type ScopeCount = z.infer<typeof scopeCountSchema>

const schema = z.object({
  Section: z.string(),
  Accounts: list(scopeCountSchema),
  Repos: list(scopeCountSchema),
  Envs: list(scopeCountSchema),
})
type Data = z.infer<typeof schema>

const SCOPE_VALUES = ['all', 'account', 'repo', 'env'] as const
type ScopeFilter = (typeof SCOPE_VALUES)[number]

interface VarsUIState {
  query: string
  scope: ScopeFilter
}

const DEFAULT_UI_STATE: VarsUIState = {
  query: '',
  scope: 'all',
}

const uiStateSchema = z.object({
  query: z.string().default(''),
  scope: z.enum(SCOPE_VALUES).default('all'),
})

function parseVarsUIState(raw: unknown): VarsUIState | null {
  const res = uiStateSchema.safeParse(raw)
  return res.success ? res.data : null
}

function sumCounts(items: readonly ScopeCount[]): { vars: number; secrets: number } {
  let vars = 0
  let secrets = 0
  for (const c of items) {
    vars += c.Vars
    secrets += c.Secrets
  }
  return { vars, secrets }
}

function ScopeRow({
  c,
  icon: I,
  manage,
}: {
  c: ScopeCount
  icon: Icon
  manage: MsgKey
}) {
  const t = useT()
  return (
    <BoxRow hoverable className={css.row}>
      <div className={css.main}>
        <span className={css.name}>
          <I className={css.icon} aria-hidden />
          <Link href={c.URL}>{c.Name}</Link>
          {c.Docker && <Label variant="accent">{t('settingsConn.dockerService')}</Label>}
        </span>
        {c.Docker && (
          <span className={css.note}>
            <Trans id="vars.dockerNote" tags={withLink('/settings')} />
          </span>
        )}
      </div>
      <div className={css.trailing}>
        <span className={css.counts}>
          {t('vars.varCount', { count: c.Vars })} · {t('vars.secretCount', { count: c.Secrets })}
        </span>
        <LinkButton href={c.URL} size="small" aria-label={t(manage, { name: c.Name })}>
          {t('vars.manage')}
        </LinkButton>
      </div>
    </BoxRow>
  )
}

function SettingsVars({ data }: PageProps<Data>) {
  const t = useT()
  const [ui, setUI] = useSessionState('kiln.settings.vars.ui.v1', DEFAULT_UI_STATE, parseVarsUIState)

  const accTotals = sumCounts(data.Accounts)
  const repoTotals = sumCounts(data.Repos)
  const envTotals = sumCounts(data.Envs)

  const totalScopes = data.Accounts.length + data.Repos.length + data.Envs.length
  const showToolbar = totalScopes > 0
  const effectiveScope: ScopeFilter = showToolbar ? ui.scope : 'all'
  const q = showToolbar ? ui.query.trim().toLowerCase() : ''
  const matches = (c: ScopeCount) => q === '' || c.Name.toLowerCase().includes(q)
  const filteredAccounts = data.Accounts.filter(matches)
  const filteredRepos = data.Repos.filter(matches)
  const filteredEnvs = data.Envs.filter(matches)

  const showAccounts = effectiveScope === 'all' || effectiveScope === 'account'
  const showRepos = effectiveScope === 'all' || effectiveScope === 'repo'
  const showEnvs = effectiveScope === 'all' || effectiveScope === 'env'

  const visibleCount =
    (showAccounts ? filteredAccounts.length : 0) +
    (showRepos ? filteredRepos.length : 0) +
    (showEnvs ? filteredEnvs.length : 0)

  const findRepoHref = q ? `/settings/repos?q=${encodeURIComponent(ui.query.trim())}` : '/settings/repos'
  const resetFilters = () => setUI(DEFAULT_UI_STATE)
  const toggleScope = (scope: Exclude<ScopeFilter, 'all'>) =>
    setUI((prev) => ({ ...prev, scope: prev.scope === scope ? 'all' : scope }))

  const kpis: KpiItem[] = [
    {
      key: 'account',
      label: t('vars.accountTitle'),
      value: data.Accounts.length,
      active: showToolbar && effectiveScope === 'account',
      onClick: showToolbar ? () => toggleScope('account') : undefined,
      sub: `${t('vars.varCount', { count: accTotals.vars })} · ${t('vars.secretCount', { count: accTotals.secrets })}`,
    },
    {
      key: 'repo',
      label: t('vars.kpiRepos'),
      value: data.Repos.length,
      active: showToolbar && effectiveScope === 'repo',
      onClick: showToolbar ? () => toggleScope('repo') : undefined,
      sub: `${t('vars.varCount', { count: repoTotals.vars })} · ${t('vars.secretCount', { count: repoTotals.secrets })}`,
    },
    {
      key: 'env',
      label: t('vars.envTitle'),
      value: data.Envs.length,
      active: showToolbar && effectiveScope === 'env',
      onClick: showToolbar ? () => toggleScope('env') : undefined,
      sub: `${t('vars.varCount', { count: envTotals.vars })} · ${t('vars.secretCount', { count: envTotals.secrets })}`,
    },
  ]

  const pills: FilterPill<ScopeFilter>[] = [
    { value: 'all', label: t('vars.filterAll'), count: totalScopes },
    { value: 'account', label: t('vars.accountTitle'), count: data.Accounts.length },
    { value: 'repo', label: t('vars.repoTitle'), count: data.Repos.length },
    { value: 'env', label: t('vars.envTitle'), count: data.Envs.length },
  ]

  return (
    <SettingsLayout section={data.Section}>
      <Subhead
        description={t('vars.description')}
        actions={
          <LinkButton href="/settings/environments/new" size="small" leadingVisual={PlusIcon}>
            {t('envs.new')}
          </LinkButton>
        }
      >
        {t('settingsNav.vars')}
      </Subhead>

      <div className={css.stack}>
        <KpiDeck items={kpis} columns={3} label={t('vars.kpiLabel')} />

        {showToolbar && (
          <FilterToolbar
            search={{
              value: ui.query,
              onChange: (query) => setUI((prev) => ({ ...prev, query })),
              placeholder: t('vars.filterPlaceholder'),
              label: t('vars.filterPlaceholder'),
            }}
            pills={pills}
            pillsLabel={t('vars.filterLabel')}
            activePill={effectiveScope}
            onPillChange={(scope) => setUI((prev) => ({ ...prev, scope }))}
            hasActiveFilters={q !== '' || effectiveScope !== 'all'}
            onClear={resetFilters}
          />
        )}

        {q !== '' && visibleCount === 0 ? (
          <Box>
            <EmptyState
              icon={SearchIcon}
              title={t('vars.noMatch', { query: ui.query.trim() })}
              action={{ label: t('ui.clearFilters'), onClick: resetFilters, variant: 'default' }}
              secondary={{ label: t('vars.searchInRepos', { query: ui.query.trim() }), href: findRepoHref }}
            >
              {t('vars.noMatchHint')}
            </EmptyState>
          </Box>
        ) : (
          <>
            {showAccounts && (q === '' || filteredAccounts.length > 0) && (
              <Box as="section" aria-label={t('vars.accountTitle')}>
                <BoxHeader
                  id="acc-title"
                  title={
                    <span className={css.boxTitle}>
                      <span>{t('vars.accountTitle')}</span>
                      <CounterLabel>{filteredAccounts.length}</CounterLabel>
                    </span>
                  }
                >
                  <span className={css.headerNote}>{t('vars.accountDesc')}</span>
                </BoxHeader>
                {filteredAccounts.map((c) => (
                  <ScopeRow key={c.URL} c={c} icon={OrganizationIcon} manage="vars.manageAccount" />
                ))}
                {filteredAccounts.length === 0 && <BoxRow className={css.empty}>{t('vars.noAccounts')}</BoxRow>}
              </Box>
            )}

            {showRepos && (q === '' || filteredRepos.length > 0) && (
              <Box as="section" aria-label={t('vars.repoTitle')}>
                <BoxHeader
                  id="repo-title"
                  title={
                    <span className={css.boxTitle}>
                      <span>{t('vars.repoTitle')}</span>
                      <CounterLabel>{filteredRepos.length}</CounterLabel>
                    </span>
                  }
                >
                  <LinkButton href={findRepoHref} size="small" variant="invisible">
                    {t('vars.findUnconfiguredRepo')}
                  </LinkButton>
                </BoxHeader>
                {filteredRepos.map((c) => (
                  <ScopeRow key={c.URL} c={c} icon={RepoIcon} manage="vars.manageRepo" />
                ))}
                {filteredRepos.length === 0 && (
                  <BoxRow className={css.empty}>
                    <Trans id="vars.noReposHint" tags={withLink('/settings/repos')} />
                  </BoxRow>
                )}
              </Box>
            )}

            {showEnvs && (q === '' || filteredEnvs.length > 0) && (
              <Box as="section" aria-label={t('vars.envTitle')}>
                <BoxHeader
                  id="env-title"
                  title={
                    <span className={css.boxTitle}>
                      <span>{t('vars.envTitle')}</span>
                      <CounterLabel>{filteredEnvs.length}</CounterLabel>
                    </span>
                  }
                >
                  <LinkButton href="/settings/environments" size="small" variant="invisible">
                    {t('vars.manageEnvs')}
                  </LinkButton>
                </BoxHeader>
                {filteredEnvs.map((c) => (
                  <ScopeRow key={c.URL} c={c} icon={StackIcon} manage="vars.manageEnv" />
                ))}
                {filteredEnvs.length === 0 && <BoxRow className={css.empty}>{t('vars.noEnvs')}</BoxRow>}
              </Box>
            )}
          </>
        )}
      </div>

      <HelpDetails summary={t('vars.helpSummary')}>
        <p>
          <Trans
            id="vars.helpPrecedence"
            params={{
              varRef: exprRef('vars', t('settingsCommon.namePlaceholder')),
              secretRef: exprRef('secrets', t('settingsCommon.namePlaceholder')),
            }}
            tags={settingsTags}
          />
        </p>
        <p>
          <Trans
            id="vars.envDesc"
            params={{ name: t('settingsCommon.namePlaceholder') }}
            tags={withLink('/settings/environments')}
          />
        </p>
      </HelpDetails>
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsVars)
