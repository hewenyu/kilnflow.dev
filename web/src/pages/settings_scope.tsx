import { PencilIcon, PlusIcon, SearchIcon, TrashIcon } from '@primer/octicons-react'
import { Button, CounterLabel, IconButton, Label, LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { CopyButton } from '../components/CopyButton'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar, type FilterPill } from '../components/FilterToolbar'
import { ConfirmForm } from '../components/Form'
import { SettingsLayout, sectionLabel } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Ago } from '../components/Time'
import { Trans, useT } from '../i18n/locale'
import { formStateSchema } from '../lib/envelope'
import { useSessionState } from '../lib/sessionState'
import {
  Crumbs,
  DangerItem,
  DangerZone,
  HelpDetails,
  exprRef,
  scopeKindLabel,
  settingsCss,
  settingsTags,
  withLink,
} from './settings/common'
import { itemURL, scopePageSchema, type EnvView, type ItemKind, type ScopePage } from './settings/schemas'
import { ScopeRules } from './settings/scope_rules'
import css from './settings_scope.module.css'

// 作用域配置页（账号级、仓库级、environment 级）：environment 的保护规则弹窗、自适应筛选、变量表达式与值复制及 secret 版本信息。

const schema = scopePageSchema.extend({
  /** environment 保护规则表单（校验失败时带着输入和错误）。 */
  EnvForm: formStateSchema,
})
type Data = z.infer<typeof schema>

const KIND_VALUES = ['all', 'vars', 'secrets'] as const
type KindFilter = (typeof KIND_VALUES)[number]

interface ScopeUIState {
  query: string
  kind: KindFilter
  expandedVars: string[]
}

const DEFAULT_UI_STATE: ScopeUIState = {
  query: '',
  kind: 'all',
  expandedVars: [],
}

const uiStateSchema = z.object({
  query: z.string().default(''),
  kind: z.enum(KIND_VALUES).default('all'),
  expandedVars: z.array(z.string()).default([]),
})

function parseScopeUIState(raw: unknown): ScopeUIState | null {
  const res = uiStateSchema.safeParse(raw)
  return res.success ? res.data : null
}

function isLongValue(v: string): boolean {
  return v.includes('\n') || v.length > 60
}

function EnvNotes({ env }: { env: EnvView }) {
  const t = useT()
  return (
    <>
      {env.OverriddenIn.length > 0 && (
        <Callout tone="warning" title={t('scope.overriddenTitle')}>
          <Trans id="scope.overridden" params={{ env: env.name, repos: env.OverriddenIn.join(', ') }} tags={settingsTags} />
        </Callout>
      )}
      {env.Overrides && (
        <Callout tone="warning" title={t('scope.overridesTitle')}>
          <Trans id="scope.overrides" params={{ env: env.name }} tags={settingsTags} />
        </Callout>
      )}
    </>
  )
}

/** DeleteItem 是列表中的删除按钮（确认后提交）。 */
function DeleteItem({ p, kind, name }: { p: ScopePage; kind: ItemKind; name: string }) {
  const t = useT()
  const secret = kind === 'secrets'
  return (
    <ConfirmForm
      action={`/settings/${kind}/delete`}
      fields={{ account: p.Account, repo: p.Repo, env: p.Env, name, confirm: '1' }}
      icon={TrashIcon}
      button={t(secret ? 'scope.deleteSecret' : 'scope.deleteVar', { name })}
      buttonProps={{ className: settingsCss.iconDanger }}
      title={t(secret ? 'scope.deleteSecretConfirm' : 'scope.deleteVarConfirm', { name })}
      confirmLabel={t(secret ? 'scope.deleteSecretLabel' : 'scope.deleteVarLabel')}
    >
      <Trans
        id={secret ? 'scope.deleteSecretBody' : 'scope.deleteVarBody'}
        params={{ scope: p.Label, ref: `${secret ? 'secrets' : 'vars'}.${name}` }}
        tags={settingsTags}
      />
    </ConfirmForm>
  )
}

function VariablesBox({
  p,
  items,
  filtered,
  expandedVars,
  onToggleExpand,
}: {
  p: ScopePage
  items: ScopePage['Vars']
  filtered: boolean
  expandedVars: readonly string[]
  onToggleExpand: (name: string) => void
}) {
  const t = useT()
  return (
    <Box as="section" aria-label={t('scope.vars')}>
      <BoxHeader
        id="vars-title"
        title={
          <span className={css.boxTitle}>
            <span>{t('scope.vars')}</span>
            <CounterLabel>{items.length}</CounterLabel>
          </span>
        }
      >
        <LinkButton href={itemURL({ query: p.Query, kind: 'variables' })} size="small" leadingVisual={PlusIcon}>
          {t('scope.newVar')}
        </LinkButton>
      </BoxHeader>
      <div className={css.boxDesc}>
        <Trans id="scope.varsDesc" params={{ ref: exprRef('vars', t('settingsCommon.namePlaceholder')) }} tags={settingsTags} />
      </div>
      {items.map((v) => {
        const expr = exprRef('vars', v.Name)
        const long = isLongValue(v.Value)
        const expanded = long && expandedVars.includes(v.Name)
        return (
          <BoxRow key={v.Name} className={css.item}>
            <div className={css.nameCell}>
              <code className={css.itemName}>{v.Name}</code>
              <CopyButton value={expr} label={t('scope.copyExpr', { expr })} />
            </div>
            <div className={css.valueCell}>
              {expanded ? (
                <pre className={css.expandedValue}>{v.Value}</pre>
              ) : (
                <span className={css.itemValue} title={v.Value}>
                  {v.Value}
                </span>
              )}
              <div className={css.valueControls}>
                <CopyButton value={v.Value} label={t('scope.copyValue', { name: v.Name })} />
                {long && (
                  <Button
                    type="button"
                    size="small"
                    variant="invisible"
                    aria-expanded={expanded}
                    onClick={() => onToggleExpand(v.Name)}
                  >
                    {t(expanded ? 'scope.collapseValue' : 'scope.expandValue')}
                  </Button>
                )}
              </div>
            </div>
            <span className={css.itemActions}>
              <IconButton
                as="a"
                href={itemURL({ query: p.Query, kind: 'variables', name: v.Name })}
                icon={PencilIcon}
                variant="invisible"
                size="small"
                aria-label={t('scope.editVar', { name: v.Name })}
              />
              <DeleteItem p={p} kind="variables" name={v.Name} />
            </span>
          </BoxRow>
        )
      })}
      {items.length === 0 && (
        <BoxRow className={css.empty}>{filtered ? t('scope.noMatchVars') : t('scope.noVars')}</BoxRow>
      )}
    </Box>
  )
}

function SecretsBox({
  p,
  items,
  filtered,
}: {
  p: ScopePage
  items: ScopePage['Secrets']
  filtered: boolean
}) {
  const t = useT()
  return (
    <Box as="section" aria-label={t('scope.secrets')}>
      <BoxHeader
        id="secrets-title"
        title={
          <span className={css.boxTitle}>
            <span>{t('scope.secrets')}</span>
            <CounterLabel>{items.length}</CounterLabel>
          </span>
        }
      >
        <LinkButton href={itemURL({ query: p.Query, kind: 'secrets' })} size="small" leadingVisual={PlusIcon}>
          {t('scope.newSecret')}
        </LinkButton>
      </BoxHeader>
      <div className={css.boxDesc}>
        <Trans id="scope.secretsDesc" params={{ ref: exprRef('secrets', t('settingsCommon.namePlaceholder')) }} tags={settingsTags} />
      </div>
      {items.map((s) => {
        const expr = exprRef('secrets', s.Name)
        return (
          <BoxRow key={s.Name} className={css.item}>
            <div className={css.nameCell}>
              <code className={css.itemName}>{s.Name}</code>
              <CopyButton value={expr} label={t('scope.copyExpr', { expr })} />
            </div>
            <div className={css.itemMeta}>
              <Label variant="secondary" className={css.version}>
                {t('scope.secretVersion', { version: s.Version })}
              </Label>
              <span>
                <Ago t={s.UpdatedAt} />
                {s.UpdatedBy && t('settingsCommon.updatedBy', { login: s.UpdatedBy })}
              </span>
            </div>
            <span className={css.itemActions}>
              <IconButton
                as="a"
                href={itemURL({ query: p.Query, kind: 'secrets', name: s.Name })}
                icon={PencilIcon}
                variant="invisible"
                size="small"
                aria-label={t('scope.replaceSecret', { name: s.Name })}
              />
              <DeleteItem p={p} kind="secrets" name={s.Name} />
            </span>
          </BoxRow>
        )
      })}
      {items.length === 0 && (
        <BoxRow className={css.empty}>{filtered ? t('scope.noMatchSecrets') : t('scope.noSecrets')}</BoxRow>
      )}
    </Box>
  )
}

function SettingsScope({ data }: PageProps<Data>) {
  const t = useT()
  const env = data.Environment
  const crumb = sectionLabel(data.Section)
  const [ui, setUI] = useSessionState(`kiln.settings.scope.ui.v1:${data.URL}`, DEFAULT_UI_STATE, parseScopeUIState)

  const totalItems = data.Vars.length + data.Secrets.length
  const showToolbar = totalItems >= 6
  const effectiveKind: KindFilter = showToolbar ? ui.kind : 'all'
  const q = showToolbar ? ui.query.trim().toLowerCase() : ''

  const filteredVars = data.Vars.filter(
    (v) => q === '' || v.Name.toLowerCase().includes(q) || v.Value.toLowerCase().includes(q),
  )
  const filteredSecrets = data.Secrets.filter((s) => q === '' || s.Name.toLowerCase().includes(q))

  const hasNotes = data.Docker || Boolean(env && (env.OverriddenIn.length > 0 || env.Overrides))
  const resetFilters = () => setUI((prev) => ({ ...prev, query: '', kind: 'all' }))
  const toggleExpandVar = (name: string) =>
    setUI((prev) => ({
      ...prev,
      expandedVars: prev.expandedVars.includes(name)
        ? prev.expandedVars.filter((n) => n !== name)
        : [...prev.expandedVars, name],
    }))

  const pills: FilterPill<KindFilter>[] = [
    { value: 'all', label: t('scope.filterAll'), count: totalItems },
    { value: 'vars', label: t('scope.vars'), count: data.Vars.length },
    { value: 'secrets', label: t('scope.secrets'), count: data.Secrets.length },
  ]

  return (
    <SettingsLayout section={data.Section}>
      <Subhead
        description={
          <span className={css.subMeta}>
            <Label variant="secondary">{t(scopeKindLabel(data.Kind, data.Repo))}</Label>
            <span className={css.counts}>
              {t('vars.varCount', { count: data.Vars.length })} · {t('vars.secretCount', { count: data.Secrets.length })}
            </span>
          </span>
        }
      >
        <Crumbs items={crumb ? [{ label: t(crumb), href: data.CrumbURL }] : []} current={data.Label} />
      </Subhead>

      <div className={css.stack}>
        {hasNotes && (
          <div className={css.notes}>
            {data.Docker && (
              <Callout title={t('scope.dockerTitle')} hideTitle>
                <Trans id="scope.dockerNote" tags={withLink(data.DockerURL)} />
              </Callout>
            )}
            {env && <EnvNotes env={env} />}
          </div>
        )}

        {env && <ScopeRules p={data} env={env} form={data.EnvForm} />}

        {showToolbar && (
          <FilterToolbar
            search={{
              value: ui.query,
              onChange: (query) => setUI((prev) => ({ ...prev, query })),
              placeholder: t('scope.searchPlaceholder'),
              label: t('scope.searchPlaceholder'),
            }}
            pills={pills}
            pillsLabel={t('scope.filterKindLabel')}
            activePill={effectiveKind}
            onPillChange={(kind) => setUI((prev) => ({ ...prev, kind }))}
            hasActiveFilters={q !== '' || effectiveKind !== 'all'}
            onClear={resetFilters}
          />
        )}

        {effectiveKind === 'all' && q !== '' && filteredVars.length === 0 && filteredSecrets.length === 0 ? (
          <Box>
            <EmptyState
              icon={SearchIcon}
              title={t('scope.noMatchAll')}
              secondary={{ label: t('ui.clearFilters'), onClick: resetFilters }}
            />
          </Box>
        ) : (
          <>
            {effectiveKind !== 'secrets' && (
              <VariablesBox
                p={data}
                items={filteredVars}
                filtered={q !== ''}
                expandedVars={ui.expandedVars}
                onToggleExpand={toggleExpandVar}
              />
            )}

            {effectiveKind !== 'vars' && (
              <SecretsBox p={data} items={filteredSecrets} filtered={q !== ''} />
            )}
          </>
        )}
      </div>

      <HelpDetails summary={t('scope.help')}>
        <p>
          <Trans id="scope.help1" params={{ name: t('settingsCommon.namePlaceholder') }} tags={settingsTags} />
        </p>
        <p>{t('scope.help2')}</p>
        <p>
          <Trans id="scope.help3" tags={settingsTags} />
        </p>
      </HelpDetails>

      {data.Env && (
        <DangerZone>
          <DangerItem
            title={t('scope.deleteEnv', { env: data.Env })}
            action="/settings/environments/delete"
            fields={{ account: data.Account, repo: data.Repo, env: data.Env, confirm: '1' }}
            button={t('scope.deleteEnvButton')}
            confirmTitle={t('scope.deleteEnvConfirm', { env: data.Env })}
            confirmLabel={t('scope.deleteEnvButton')}
            confirmBody={t('scope.deleteEnvBody', { vars: data.Vars.length, secrets: data.Secrets.length })}
          >
            {t('scope.deleteEnvText', { vars: data.Vars.length, secrets: data.Secrets.length })}
          </DangerItem>
        </DangerZone>
      )}
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsScope)
