import { AlertFillIcon, CheckCircleFillIcon, CheckCircleIcon, SearchIcon } from '@primer/octicons-react'
import { CounterLabel, Label } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { CodeSnippet } from '../components/CodeSnippet'
import { DisclosurePanel } from '../components/CollapsibleGroup'
import { CopyButton } from '../components/CopyButton'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar } from '../components/FilterToolbar'
import { Form, SubmitButton } from '../components/Form'
import { KpiDeck } from '../components/KpiDeck'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Ago } from '../components/Time'
import { useLocale, useT } from '../i18n/locale'
import { list } from '../lib/envelope'
import { clock, labelVariant, outboxState, shortVersion, stateTone, toDate } from '../lib/format'
import { useSessionState } from '../lib/sessionState'
import { settingsCss } from './settings/common'
import css from './settings_ops.module.css'

// 运维：Server 态势概览 + 死信优先的 Outbox 投递控制面（支持按状态/关键词筛选与完整错误披露）。

const OPS_STORAGE_KEY = 'kiln.settings.ops.ui.v1'

type OpsStateFilter = 'all' | 'dead' | 'pending'

interface OpsUIState {
  query: string
  state: OpsStateFilter
}

const defaultOpsUIState = (): OpsUIState => ({ query: '', state: 'all' })

function isOpsStateFilter(v: unknown): v is OpsStateFilter {
  return v === 'all' || v === 'dead' || v === 'pending'
}

function parseOpsUIState(raw: unknown): OpsUIState | null {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return null
  const rec: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(raw)) rec[k] = v
  const query = typeof rec.query === 'string' ? rec.query : ''
  const state = isOpsStateFilter(rec.state) ? rec.state : 'all'
  return { query, state }
}

const itemSchema = z.object({
  ID: z.number(),
  DedupeKey: z.string(),
  Kind: z.string(),
  /** pending、done、dead */
  State: z.string(),
  Attempts: z.number(),
  LastError: z.string(),
  UpdatedAt: z.string(),
})
type OutboxItem = z.infer<typeof itemSchema>

const schema = z.object({
  Section: z.string(),
  /** GitHub App 的 slug，没有连接时为空。 */
  App: z.string(),
  PublicURL: z.string(),
  Version: z.string(),
  Outbox: list(itemSchema),
})
type Data = z.infer<typeof schema>

function outboxKindLabel(kind: string, t: ReturnType<typeof useT>): string {
  switch (kind) {
    case 'checkrun.job':
      return t('opsPage.kindJobCheck')
    case 'checkrun.run':
      return t('opsPage.kindRunCheck')
    case 'pr.verified':
      return t('opsPage.kindPRVerified')
    case 'mergequeue.repo':
      return t('opsPage.kindMergeQueue')
    case 'autotag.repo':
      return t('opsPage.kindAutoTag')
    default:
      return kind
  }
}

function statePriority(state: string): number {
  if (state === 'dead') return 0
  if (state === 'pending') return 1
  return 2
}

function sortOutbox(items: readonly OutboxItem[]): OutboxItem[] {
  return [...items].sort((a, b) => {
    const pDiff = statePriority(a.State) - statePriority(b.State)
    if (pDiff !== 0) return pDiff
    const ta = toDate(a.UpdatedAt)?.getTime() ?? 0
    const tb = toDate(b.UpdatedAt)?.getTime() ?? 0
    if (tb !== ta) return tb - ta
    return b.ID - a.ID
  })
}

function Ops({ data }: PageProps<Data>) {
  const t = useT()
  const { locale } = useLocale()
  const [ui, setUI] = useSessionState(OPS_STORAGE_KEY, defaultOpsUIState(), parseOpsUIState)

  const sorted = sortOutbox(data.Outbox)
  const deadCount = sorted.filter((o) => o.State === 'dead').length
  const pendingCount = sorted.filter((o) => o.State === 'pending').length
  const hasPending = pendingCount > 0

  useLive(hasPending)

  const normalizedQuery = ui.query.trim().toLowerCase()
  const filtered = sorted.filter((o) => {
    if (ui.state !== 'all' && o.State !== ui.state) return false
    if (!normalizedQuery) return true
    const kindText = outboxKindLabel(o.Kind, t)
    return [o.DedupeKey, o.Kind, kindText, o.LastError, `#${o.ID}`, String(o.ID)].some((part) =>
      part.toLowerCase().includes(normalizedQuery),
    )
  })
  const hasFilters = normalizedQuery !== '' || ui.state !== 'all'

  const toggleState = (target: OpsStateFilter) => {
    setUI((prev) => ({ ...prev, state: prev.state === target ? 'all' : target }))
  }
  const clearFilters = () => setUI(defaultOpsUIState())

  const healthVariant = deadCount > 0 ? 'danger' : pendingCount > 0 ? 'attention' : 'success'
  const healthLabel = deadCount > 0 ? t('opsPage.healthDead') : pendingCount > 0 ? t('opsPage.healthPending') : t('opsPage.healthOk')

  return (
    <SettingsLayout section={data.Section}>
      <Subhead actions={<Label variant={healthVariant}>{healthLabel}</Label>}>{t('settingsNav.ops')}</Subhead>

      <div className={css.stack}>
        <KpiDeck
          label={t('opsPage.kpiLabel')}
          columns={3}
          items={[
            {
              key: 'server',
              label: t('opsPage.kpiServer'),
              value: data.Version ? shortVersion(data.Version) : '—',
              tone: data.App ? 'ok' : 'warn',
              sub: data.App ? t('opsPage.kpiAppConnected', { app: data.App }) : t('ops.notConnected'),
            },
            {
              key: 'dead',
              label: t('opsPage.kpiDead'),
              value: deadCount,
              icon: deadCount > 0 ? <AlertFillIcon size={16} aria-hidden /> : <CheckCircleFillIcon size={16} aria-hidden />,
              tone: deadCount > 0 ? 'danger' : 'ok',
              active: ui.state === 'dead',
              onClick: sorted.length > 0 ? () => toggleState('dead') : undefined,
              sub: deadCount > 0 ? t('opsPage.kpiDeadAction') : t('opsPage.kpiDeadNone'),
            },
            {
              key: 'pending',
              label: t('opsPage.kpiPending'),
              value: pendingCount,
              tone: pendingCount > 0 ? 'warn' : 'default',
              active: ui.state === 'pending',
              onClick: sorted.length > 0 ? () => toggleState('pending') : undefined,
              sub: pendingCount > 0 ? t('opsPage.kpiPendingLive') : t('opsPage.kpiPendingNone'),
            },
          ]}
        />

        <Box as="section" aria-labelledby="ops-server-info">
          <BoxHeader id="ops-server-info" title={t('opsPage.serverInfo')} />
          <dl className={`${settingsCss.kv ?? ''} ${settingsCss.kvPadded ?? ''}`}>
            <dt>{t('ops.version')}</dt>
            <dd>
              <span className={css.copyRow}>
                <code className="mono">{data.Version}</code>
                {data.Version && <CopyButton value={data.Version} label={t('opsPage.copyVersion')} />}
              </span>
            </dd>
            <dt>GitHub App</dt>
            <dd>
              {data.App ? (
                <span className={css.appRow}>
                  <Label variant="success">{t('opsPage.connected')}</Label>
                  <span className="mono">{data.App}</span>
                </span>
              ) : (
                <Label variant="attention">{t('ops.notConnected')}</Label>
              )}
            </dd>
            <dt>{t('ops.publicURL')}</dt>
            <dd>
              <span className={css.copyRow}>
                <code className="mono">{data.PublicURL}</code>
                {data.PublicURL && <CopyButton value={data.PublicURL} label={t('opsPage.copyPublicURL')} />}
              </span>
            </dd>
          </dl>
        </Box>

        {sorted.length > 0 && (
          <FilterToolbar
            label={t('opsPage.toolbarLabel')}
            search={{
              value: ui.query,
              onChange: (value) => setUI((prev) => ({ ...prev, query: value })),
              placeholder: t('opsPage.searchPlaceholder'),
            }}
            pills={[
              { value: 'all', label: t('opsPage.filterAll'), count: sorted.length },
              { value: 'dead', label: t('opsPage.filterDead'), count: deadCount, tone: 'danger' },
              { value: 'pending', label: t('opsPage.filterPending'), count: pendingCount, tone: 'warn' },
            ]}
            pillsLabel={t('opsPage.filterStateLabel')}
            activePill={ui.state}
            onPillChange={(state) => setUI((prev) => ({ ...prev, state }))}
            liveSeconds={hasPending ? liveSeconds : undefined}
            hasActiveFilters={hasFilters}
            onClear={clearFilters}
          />
        )}

        <Box as="section" aria-labelledby="outbox-title">
          <BoxHeader
            id="outbox-title"
            title={
              <span className={css.headerTitle}>
                <span>{t('ops.outbox')}</span>
                <CounterLabel>{filtered.length}</CounterLabel>
              </span>
            }
          />

          {sorted.length === 0 ? (
            <EmptyState icon={CheckCircleIcon} title={t('ops.allDelivered')}>
              {t('opsPage.emptySub')}
            </EmptyState>
          ) : filtered.length === 0 ? (
            <EmptyState
              icon={SearchIcon}
              title={t('opsPage.noMatchTitle')}
              secondary={{ label: t('ui.clearFilters'), onClick: clearFilters }}
            >
              {t('opsPage.noMatchText')}
            </EmptyState>
          ) : (
            <ul className={css.list} aria-labelledby="outbox-title">
              {filtered.map((o) => {
                const kindLabel = outboxKindLabel(o.Kind, t)
                return (
                  <BoxRow as="li" key={o.ID} className={css.row}>
                    <div className={css.rowMain}>
                      <div className={css.rowTop}>
                        <Label variant={labelVariant(stateTone(o.State))} title={o.State}>
                          {outboxState(o.State, locale)}
                        </Label>
                        <Label variant="secondary" title={o.Kind}>
                          {kindLabel}
                        </Label>
                        <span className={css.dedupeKey}>{o.DedupeKey}</span>
                        <span className={`${css.itemId ?? ''} mono`}>{`#${o.ID}`}</span>
                      </div>

                      <div className={css.rowMeta}>
                        <span className="num">{t('opsPage.attemptsCount', { count: o.Attempts })}</span>
                        <Ago t={o.UpdatedAt} />
                      </div>

                      {o.LastError && (
                        <p className={css.errorPreview} title={o.LastError}>
                          {o.LastError}
                        </p>
                      )}

                      <DisclosurePanel
                        className={css.disclosure}
                        label={o.LastError ? t('opsPage.expandError') : t('ui.showDetails')}
                        openLabel={o.LastError ? t('opsPage.collapseError') : t('ui.hideDetails')}
                        items={[
                          { label: 'ID', value: `#${o.ID}`, mono: true },
                          { label: t('opsPage.detailKind'), value: o.Kind, mono: true },
                          { label: t('ops.key'), value: o.DedupeKey, mono: true },
                          { label: t('ops.state'), value: outboxState(o.State, locale) },
                          { label: t('ops.attempts'), value: String(o.Attempts), mono: true },
                          { label: t('ops.updated'), value: clock(o.UpdatedAt, locale) || '—' },
                        ]}
                      >
                        {o.LastError && (
                          <div className={css.errorBlock}>
                            <span className={css.errorLabel}>{t('ops.error')}</span>
                            <CodeSnippet code={o.LastError} copyLabel={t('opsPage.copyError')} />
                          </div>
                        )}
                      </DisclosurePanel>
                    </div>

                    {o.State === 'dead' && (
                      <div className={css.rowActions}>
                        <Form action={`/outbox/${o.ID}/retry`} aria-label={t('ops.retryLabel', { id: o.ID })}>
                          <SubmitButton size="small">{t('ops.retry')}</SubmitButton>
                        </Form>
                      </div>
                    )}
                  </BoxRow>
                )
              })}
            </ul>
          )}
        </Box>
      </div>
    </SettingsLayout>
  )
}

export default definePage(schema, Ops)
