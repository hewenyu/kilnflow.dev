import { AlertIcon, OrganizationIcon, PlusIcon, SearchIcon, StackIcon } from '@primer/octicons-react'
import { Button, CounterLabel, Label, Link, LinkButton, Select } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Box, BoxRow } from '../components/Box'
import { CollapsibleGroup } from '../components/CollapsibleGroup'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../components/FilterToolbar'
import { KpiDeck, type KpiItem } from '../components/KpiDeck'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Trans, useT } from '../i18n/locale'
import { list } from '../lib/envelope'
import { useSessionState } from '../lib/sessionState'
import { HelpDetails, settingsTags } from './settings/common'
import { envViewSchema, type EnvView } from './settings/schemas'
import css from './settings_envs.module.css'

// 设置 · 环境：概览指标、多维筛选与按账号分组折叠，清晰呈现 ref 保护规则、覆盖关系与变量/secret 计数。

const schema = z.object({
  Section: z.string(),
  Envs: list(envViewSchema),
})
type Data = z.infer<typeof schema>

const SCOPE_VALUES = ['all', 'account', 'repo'] as const
type ScopeFilter = (typeof SCOPE_VALUES)[number]
const GROUP_VALUES = ['account', 'flat'] as const
type GroupMode = (typeof GROUP_VALUES)[number]

interface EnvsUIState {
  query: string
  scope: ScopeFilter
  account: string
  overridesOnly: boolean
  groupBy: GroupMode
  collapsed: string[]
}

const DEFAULT_UI_STATE: EnvsUIState = {
  query: '',
  scope: 'all',
  account: 'all',
  overridesOnly: false,
  groupBy: 'account',
  collapsed: [],
}

const uiStateSchema = z.object({
  query: z.string().default(''),
  scope: z.enum(SCOPE_VALUES).default('all'),
  account: z.string().default('all'),
  overridesOnly: z.boolean().default(false),
  groupBy: z.enum(GROUP_VALUES).default('account'),
  collapsed: z.array(z.string()).default([]),
})

function parseEnvsUIState(raw: unknown): EnvsUIState | null {
  const res = uiStateSchema.safeParse(raw)
  return res.success ? res.data : null
}

function isOverrideEnv(e: EnvView): boolean {
  return e.Overrides || e.OverriddenIn.length > 0
}

function sortEnvs(items: readonly EnvView[]): EnvView[] {
  return [...items].sort((a, b) => {
    const aRepo = a.repo !== '' ? 1 : 0
    const bRepo = b.repo !== '' ? 1 : 0
    if (aRepo !== bRepo) return aRepo - bRepo
    const byName = a.name.localeCompare(b.name)
    if (byName !== 0) return byName
    return (a.repo || a.account).localeCompare(b.repo || b.account)
  })
}

function EnvRow({ e }: { e: EnvView }) {
  const t = useT()
  const scopeTarget = e.repo ? `${e.repo} / ${e.name}` : `${e.account} / ${e.name}`
  return (
    <BoxRow hoverable className={css.row}>
      <StackIcon className={css.icon} aria-hidden />
      <div className={css.main}>
        <div className={css.title}>
          <Link href={e.URL}>{e.name}</Link>
          <Label variant="secondary">{e.repo ? t('settingsCommon.repoLevel') : t('settingsCommon.accountLevel')}</Label>
          {e.Docker && <Label variant="accent">{t('settingsConn.dockerService')}</Label>}
          {e.Overrides && <Label variant="attention">{t('envs.badgeOverrides')}</Label>}
          {e.OverriddenIn.length > 0 && <Label variant="attention">{t('envs.badgeOverridden')}</Label>}
        </div>
        <div className={css.meta}>
          <span className={css.target}>{e.repo || e.account}</span>
          {e.ref_policy.length > 0 ? (
            e.ref_policy.map((ref) => (
              <code key={ref} className={css.chip}>
                {ref}
              </code>
            ))
          ) : (
            <span className={css.unrestricted}>{t('settingsCommon.refPolicyAny')}</span>
          )}
          {e.allowed_publish_repos.length > 0 && (
            <span className={css.metaChip}>{t('envs.publishTo', { repos: e.allowed_publish_repos.join(', ') })}</span>
          )}
          <span className={css.counts}>
            {t('vars.varCount', { count: e.Vars })} · {t('vars.secretCount', { count: e.Secrets })}
          </span>
        </div>
        {e.OverriddenIn.length > 0 && (
          <p className={css.warn}>
            <AlertIcon size={12} aria-hidden />
            <span>{t('envs.overridden', { repos: e.OverriddenIn.join(', ') })}</span>
          </p>
        )}
        {e.Overrides && (
          <p className={css.warn}>
            <AlertIcon size={12} aria-hidden />
            <span>{t('envs.overrides')}</span>
          </p>
        )}
      </div>
      <div className={css.action}>
        <LinkButton href={e.URL} size="small" aria-label={t('envs.configureLabel', { name: scopeTarget })}>
          {t('envs.configure')}
        </LinkButton>
      </div>
    </BoxRow>
  )
}

function SettingsEnvs({ data }: PageProps<Data>) {
  const t = useT()
  const [ui, setUI] = useSessionState('kiln.settings.envs.ui.v1', DEFAULT_UI_STATE, parseEnvsUIState)

  const total = data.Envs.length
  const accountLevelCount = data.Envs.filter((e) => e.repo === '').length
  const repoLevelCount = total - accountLevelCount
  const protectedCount = data.Envs.filter((e) => e.ref_policy.length > 0).length
  const unprotectedCount = total - protectedCount
  const overrideCount = data.Envs.filter(isOverrideEnv).length

  const accounts = [...new Set(data.Envs.map((e) => e.account).filter((a) => a !== ''))].sort((a, b) =>
    a.localeCompare(b),
  )

  const showToolbar = total >= 2
  const effectiveScope: ScopeFilter = showToolbar ? ui.scope : 'all'
  const effectiveAccount = showToolbar && (ui.account === 'all' || accounts.includes(ui.account)) ? ui.account : 'all'
  const effectiveOverridesOnly = showToolbar && overrideCount > 0 && ui.overridesOnly
  const q = showToolbar ? ui.query.trim().toLowerCase() : ''

  const filtered = sortEnvs(
    data.Envs.filter((e) => {
      if (effectiveScope === 'account' && e.repo !== '') return false
      if (effectiveScope === 'repo' && e.repo === '') return false
      if (effectiveAccount !== 'all' && e.account !== effectiveAccount) return false
      if (effectiveOverridesOnly && !isOverrideEnv(e)) return false
      if (q !== '') {
        const hay = [e.name, e.account, e.repo, ...e.ref_policy, ...e.allowed_publish_repos].join(' ').toLowerCase()
        if (!hay.includes(q)) return false
      }
      return true
    }),
  )

  const grouped = new Map<string, EnvView[]>()
  for (const e of filtered) {
    const key = e.account || e.repo || '-'
    const bucket = grouped.get(key)
    if (bucket) bucket.push(e)
    else grouped.set(key, [e])
  }
  const groupEntries = [...grouped.entries()].sort(([a], [b]) => a.localeCompare(b))

  const hasActiveFilters =
    q !== '' || effectiveScope !== 'all' || effectiveAccount !== 'all' || effectiveOverridesOnly

  const resetFilters = () =>
    setUI((prev) => ({
      ...prev,
      query: '',
      scope: 'all',
      account: 'all',
      overridesOnly: false,
    }))

  const toggleGroup = (account: string) =>
    setUI((prev) => ({
      ...prev,
      collapsed: prev.collapsed.includes(account)
        ? prev.collapsed.filter((a) => a !== account)
        : [...prev.collapsed, account],
    }))

  const kpis: KpiItem[] = [
    {
      key: 'total',
      label: t('envs.kpiTotal'),
      value: total,
      sub: t('envs.kpiScopeSplit', { accounts: accountLevelCount, repos: repoLevelCount }),
    },
    {
      key: 'protected',
      label: t('envs.kpiProtected'),
      value: `${protectedCount} / ${total}`,
      tone: unprotectedCount === 0 ? 'ok' : 'default',
      sub:
        unprotectedCount > 0 ? t('envs.kpiUnprotected', { count: unprotectedCount }) : t('envs.kpiAllProtected'),
    },
    overrideCount === 0
      ? {
          key: 'overrides',
          label: t('envs.kpiOverrides'),
          value: t('envs.kpiNoOverrides'),
          tone: 'ok',
          sub: t('envs.kpiNoOverridesSub'),
        }
      : {
          key: 'overrides',
          label: t('envs.kpiOverrides'),
          value: overrideCount,
          icon: <AlertIcon size={16} aria-hidden />,
          tone: 'warn',
          active: effectiveOverridesOnly,
          onClick: () => setUI((prev) => ({ ...prev, overridesOnly: !prev.overridesOnly })),
          sub: t('envs.kpiOverridesSub'),
        },
  ]

  const pills: FilterPill<ScopeFilter>[] = [
    { value: 'all', label: t('envs.filterAll'), count: total },
    { value: 'account', label: t('settingsCommon.accountLevel'), count: accountLevelCount },
    { value: 'repo', label: t('settingsCommon.repoLevel'), count: repoLevelCount },
  ]

  return (
    <SettingsLayout section={data.Section}>
      <Subhead
        actions={
          <LinkButton href="/settings/environments/new" variant="primary" leadingVisual={PlusIcon}>
            {t('envs.new')}
          </LinkButton>
        }
        description={t('envs.description')}
      >
        <span className={css.heading}>
          <span>{t('settingsNav.envs')}</span>
          <CounterLabel>{total}</CounterLabel>
        </span>
      </Subhead>

      {total > 0 ? (
        <div className={css.stack}>
          <KpiDeck items={kpis} columns={3} label={t('envs.kpiLabel')} />

          {showToolbar && (
            <FilterToolbar
              search={{
                value: ui.query,
                onChange: (query) => setUI((prev) => ({ ...prev, query })),
                placeholder: t('envs.searchPlaceholder'),
                label: t('envs.searchPlaceholder'),
              }}
              pills={pills}
              pillsLabel={t('envs.filterScopeLabel')}
              activePill={effectiveScope}
              onPillChange={(scope) => setUI((prev) => ({ ...prev, scope }))}
              hasActiveFilters={hasActiveFilters}
              onClear={resetFilters}
            >
              <div className={css.toolbarControls}>
                {accounts.length >= 2 && (
                  <Select
                    size="small"
                    aria-label={t('envs.filterAccount')}
                    value={effectiveAccount}
                    onChange={(e) => setUI((prev) => ({ ...prev, account: e.target.value }))}
                  >
                    <Select.Option value="all">{t('envs.allAccounts')}</Select.Option>
                    {accounts.map((a) => (
                      <Select.Option key={a} value={a}>
                        {a}
                      </Select.Option>
                    ))}
                  </Select>
                )}

                {overrideCount > 0 && (
                  <Button
                    type="button"
                    size="small"
                    variant="default"
                    className={effectiveOverridesOnly ? css.toggleActive : undefined}
                    aria-pressed={effectiveOverridesOnly}
                    onClick={() => setUI((prev) => ({ ...prev, overridesOnly: !prev.overridesOnly }))}
                  >
                    {t('envs.onlyOverrides')}
                  </Button>
                )}

                <div className={css.groupToggle} role="group" aria-label={t('envs.groupByLabel')}>
                  <Button
                    type="button"
                    size="small"
                    variant="default"
                    className={ui.groupBy === 'account' ? css.toggleActive : undefined}
                    aria-pressed={ui.groupBy === 'account'}
                    onClick={() => setUI((prev) => ({ ...prev, groupBy: 'account' }))}
                  >
                    {t('envs.groupByAccount')}
                  </Button>
                  <Button
                    type="button"
                    size="small"
                    variant="default"
                    className={ui.groupBy === 'flat' ? css.toggleActive : undefined}
                    aria-pressed={ui.groupBy === 'flat'}
                    onClick={() => setUI((prev) => ({ ...prev, groupBy: 'flat' }))}
                  >
                    {t('envs.groupByFlat')}
                  </Button>
                </div>
              </div>
            </FilterToolbar>
          )}

          {filtered.length === 0 ? (
            <Box>
              <EmptyState
                icon={SearchIcon}
                title={t('envs.noMatch')}
                action={{ label: t('ui.clearFilters'), onClick: resetFilters }}
              >
                {t('envs.noMatchHint')}
              </EmptyState>
            </Box>
          ) : ui.groupBy === 'account' ? (
            <div className={css.groups}>
              {groupEntries.map(([account, items]) => {
                const accN = items.filter((i) => i.repo === '').length
                const repoN = items.length - accN
                const groupOverrides = items.filter(isOverrideEnv).length
                return (
                  <CollapsibleGroup
                    key={account}
                    title={
                      <span className={css.groupTitle}>
                        <OrganizationIcon aria-hidden />
                        <span>{account}</span>
                      </span>
                    }
                    count={items.length}
                    summary={t('envs.kpiScopeSplit', { accounts: accN, repos: repoN })}
                    chips={
                      groupOverrides > 0 ? (
                        <Label variant="attention">{t('envs.overrideChip', { count: groupOverrides })}</Label>
                      ) : undefined
                    }
                    open={!ui.collapsed.includes(account)}
                    onToggle={() => toggleGroup(account)}
                  >
                    {items.map((e) => (
                      <EnvRow key={e.URL} e={e} />
                    ))}
                  </CollapsibleGroup>
                )
              })}
            </div>
          ) : (
            <Box>
              {filtered.map((e) => (
                <EnvRow key={e.URL} e={e} />
              ))}
            </Box>
          )}
        </div>
      ) : (
        <Box>
          <EmptyState
            icon={StackIcon}
            title={t('envs.emptyTitle')}
            action={{ label: t('envs.new'), href: '/settings/environments/new' }}
          >
            <Trans id="envs.emptyText" params={{ name: t('settingsCommon.namePlaceholder') }} tags={settingsTags} />
          </EmptyState>
        </Box>
      )}

      <HelpDetails summary={t('envs.helpSummary')}>
        <p>
          <Trans id="scope.help1" params={{ name: t('settingsCommon.namePlaceholder') }} tags={settingsTags} />
        </p>
        <p>{t('scope.help2')}</p>
      </HelpDetails>
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsEnvs)
