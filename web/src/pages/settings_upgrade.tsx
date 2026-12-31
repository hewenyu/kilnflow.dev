import {
  AlertFillIcon,
  ArrowRightIcon,
  CheckCircleFillIcon,
  GearIcon,
  SearchIcon,
  SyncIcon,
  VersionsIcon,
} from '@primer/octicons-react'
import { Button, CounterLabel, LinkButton, Select } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { AttentionBox, type AttentionItem } from '../components/AttentionBox'
import { Box, BoxFooter, BoxHeader } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar } from '../components/FilterToolbar'
import { Form, SubmitButton } from '../components/Form'
import { KpiDeck } from '../components/KpiDeck'
import { runnerViewSchema, upgradeTone } from '../components/RunnerSchema'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { useT } from '../i18n/locale'
import { formStateSchema, list } from '../lib/envelope'
import { useSessionState } from '../lib/sessionState'
import {
  UPGRADE_STORAGE_KEY,
  classifyRunnerUpgrade,
  defaultUpgradeUIState,
  hasUpgradeAttention,
  matchesUpgradeSearch,
  parseUpgradeUIState,
  registryHost,
  runnerFailureMessage,
  sortRunnersByUrgency,
  type UpgradeStatusBucket,
  type UpgradeStatusFilter,
} from './settings/upgrade_model'
import { RegistryConfigDialog, UpgradeRunnerRow } from './settings/upgrade_parts'
import css from './settings_upgrade.module.css'

// 设置 · Runner 升级（PLAN #27.14）：舰队态势优先，npm registry 折叠入配置弹窗；按台升级在 Runner 详情页执行（C16）。

const schema = z.object({
  Section: z.string(),
  /** 设置的 registry；空表示官方 registry。 */
  Registry: z.string(),
  DefaultRegistry: z.string(),
  /** 没有吊销的 Runner。 */
  Runners: list(runnerViewSchema),
  /** registry 表单的值和错误。 */
  Form: formStateSchema,
})
type Data = z.infer<typeof schema>

function SettingsUpgrade({ data }: PageProps<Data>) {
  const t = useT()
  const [ui, setUI] = useSessionState(UPGRADE_STORAGE_KEY, defaultUpgradeUIState(), parseUpgradeUIState)
  const [registryOpen, setRegistryOpen] = useState(() => Boolean(data.Form?.Failed))

  const liveActive = data.Runners.some((r) => r.Upgrade && (upgradeTone(r, r.Upgrade) === 'run' || r.Upgrade.CheckPending))
  useLive(liveActive)

  const sorted = sortRunnersByUrgency(data.Runners)
  const pools = [...new Set(data.Runners.map((r) => r.Pool).filter(Boolean))].sort()
  const effectivePool = pools.includes(ui.pool) ? ui.pool : ''

  const counts: Record<UpgradeStatusBucket, number> = {
    available: 0,
    running: 0,
    failed: 0,
    upToDate: 0,
    unsupported: 0,
  }
  let checkPendingCount = 0
  for (const r of sorted) {
    counts[classifyRunnerUpgrade(r)]++
    if (r.Upgrade?.CheckPending) checkPendingCount++
  }

  const attentionItems: AttentionItem[] = sorted.filter(hasUpgradeAttention).map((r) => {
    const u = r.Upgrade
    const failMsg = runnerFailureMessage(u)
    const isCheckOnly = !failMsg && Boolean(u?.CheckError)
    const detailParts = [failMsg, u?.CheckError && `${t('upgradePage.checkErrorPrefix')} ${u.CheckError}`].filter(Boolean)
    return {
      key: String(r.ID),
      severity: isCheckOnly ? 'attention' : 'danger',
      badge: isCheckOnly ? t('upgradePage.badgeCheckError') : t('upgradePage.badgeFailed'),
      title: <span className="mono">{r.Name}</span>,
      detail: detailParts.join(' · ') || t('upgradeSettings.upgrade'),
      action: (
        <LinkButton size="small" href={r.URL} trailingAction={ArrowRightIcon}>
          {t('upgradePage.inspectRetry')}
        </LinkButton>
      ),
    }
  })

  const normalizedQuery = ui.query.trim().toLowerCase()
  const filtered = sorted.filter((r) => {
    if (ui.status !== 'all' && classifyRunnerUpgrade(r) !== ui.status) return false
    if (effectivePool && r.Pool !== effectivePool) return false
    return matchesUpgradeSearch(r, normalizedQuery)
  })
  const hasFilters = normalizedQuery !== '' || ui.status !== 'all' || effectivePool !== ''

  const toggleStatus = (target: UpgradeStatusFilter) => {
    setUI((prev) => ({ ...prev, status: prev.status === target ? 'all' : target }))
  }
  const clearFilters = () => setUI(defaultUpgradeUIState())

  const activeRegistry = data.Registry || data.DefaultRegistry

  return (
    <SettingsLayout section={data.Section}>
      <Subhead
        description={t('upgradeSettings.description')}
        actions={
          <>
            <Form action="/settings/runner-upgrade/check" aria-label={t('upgradeSettings.checkAll')}>
              <SubmitButton size="small" leadingVisual={SyncIcon} disabled={data.Runners.length === 0}>
                {t('upgradeSettings.checkAll')}
              </SubmitButton>
            </Form>
            <Button type="button" size="small" leadingVisual={GearIcon} onClick={() => setRegistryOpen(true)}>
              {t('upgradePage.configRegistry')}
            </Button>
          </>
        }
      >
        {t('settingsNav.upgrade')}
      </Subhead>

      <div className={css.stack}>
        <KpiDeck
          label={t('upgradePage.kpiLabel')}
          columns={4}
          items={[
            {
              key: 'available',
              label: t('upgradePage.kpiAvailable'),
              value: counts.available,
              tone: counts.available > 0 ? 'warn' : 'default',
              active: ui.status === 'available',
              onClick: data.Runners.length > 0 ? () => toggleStatus('available') : undefined,
              sub: t('upgradePage.kpiTotalSub', { count: data.Runners.length }),
            },
            {
              key: 'running',
              label: t('upgradePage.kpiRunning'),
              value: counts.running,
              tone: counts.running > 0 ? 'accent' : 'default',
              active: ui.status === 'running',
              onClick: data.Runners.length > 0 ? () => toggleStatus('running') : undefined,
              sub:
                checkPendingCount > 0
                  ? t('upgradePage.kpiCheckPending', { count: checkPendingCount })
                  : t('upgradePage.kpiUpToDateSub', { count: counts.upToDate }),
            },
            {
              key: 'failed',
              label: t('upgradePage.kpiFailed'),
              value: attentionItems.length > 0 ? attentionItems.length : t('upgradePage.kpiHealthy'),
              icon:
                attentionItems.length > 0 ? (
                  <AlertFillIcon size={16} aria-hidden />
                ) : (
                  <CheckCircleFillIcon size={16} aria-hidden />
                ),
              tone: attentionItems.length > 0 ? 'danger' : 'ok',
              active: ui.status === 'failed',
              onClick: attentionItems.length > 0 ? () => toggleStatus('failed') : undefined,
              sub:
                attentionItems.length > 0
                  ? t('upgradePage.kpiFailedSub', { count: attentionItems.length })
                  : t('upgradePage.kpiHealthySub'),
            },
            {
              key: 'registry',
              label: 'npm registry',
              value: registryHost(activeRegistry),
              onClick: () => setRegistryOpen(true),
              sub: data.Registry ? t('upgradePage.registryCustom') : t('upgradePage.registryOfficial'),
            },
          ]}
        />

        <AttentionBox title={t('upgradePage.attentionTitle')} items={attentionItems} />

        {data.Runners.length > 0 && (
          <FilterToolbar
            label={t('upgradePage.toolbarLabel')}
            search={{
              value: ui.query,
              onChange: (value) => setUI((prev) => ({ ...prev, query: value })),
              placeholder: t('upgradePage.searchPlaceholder'),
            }}
            pills={[
              { value: 'all', label: t('upgradePage.filterAll'), count: data.Runners.length },
              { value: 'available', label: t('upgradePage.filterAvailable'), count: counts.available, tone: 'warn' },
              { value: 'running', label: t('upgradePage.filterRunning'), count: counts.running, tone: 'accent' },
              { value: 'failed', label: t('upgradePage.filterFailed'), count: counts.failed, tone: 'danger' },
              { value: 'upToDate', label: t('upgradePage.filterUpToDate'), count: counts.upToDate, tone: 'ok' },
              { value: 'unsupported', label: t('upgradePage.filterUnsupported'), count: counts.unsupported },
            ]}
            pillsLabel={t('upgradePage.filterStatusLabel')}
            activePill={ui.status}
            onPillChange={(status) => setUI((prev) => ({ ...prev, status }))}
            liveSeconds={liveActive ? liveSeconds : undefined}
            hasActiveFilters={hasFilters}
            onClear={clearFilters}
          >
            {pools.length >= 2 && (
              <Select
                size="small"
                value={effectivePool}
                onChange={(e) => setUI((prev) => ({ ...prev, pool: e.target.value }))}
                aria-label={t('upgradePage.filterPoolLabel')}
              >
                <Select.Option value="">{t('upgradePage.filterAllPools')}</Select.Option>
                {pools.map((pool) => (
                  <Select.Option key={pool} value={pool}>
                    {pool}
                  </Select.Option>
                ))}
              </Select>
            )}
          </FilterToolbar>
        )}

        <Box as="section" aria-labelledby="up-runners">
          <BoxHeader
            id="up-runners"
            title={
              <span className={css.headerTitle}>
                <span>{t('upgradeSettings.runners')}</span>
                <CounterLabel>{filtered.length}</CounterLabel>
              </span>
            }
          />

          {data.Runners.length === 0 ? (
            <EmptyState icon={VersionsIcon} title={t('upgradeSettings.empty')} />
          ) : filtered.length === 0 ? (
            <EmptyState
              icon={SearchIcon}
              title={t('upgradePage.noMatchTitle')}
              secondary={{ label: t('ui.clearFilters'), onClick: clearFilters }}
            >
              {t('upgradePage.noMatchText')}
            </EmptyState>
          ) : (
            <ul className={css.list} aria-label={t('upgradeSettings.runners')}>
              {filtered.map((r) => (
                <UpgradeRunnerRow key={r.ID} runner={r} />
              ))}
            </ul>
          )}

          {data.Runners.length > 0 && (
            <BoxFooter className={css.footerHint}>
              {t('upgradeSettings.runnersDesc')} {t('upgradeSettings.checkAllHint')}
            </BoxFooter>
          )}
        </Box>
      </div>

      <RegistryConfigDialog
        open={registryOpen}
        onClose={() => setRegistryOpen(false)}
        registry={data.Registry}
        defaultRegistry={data.DefaultRegistry}
        form={data.Form}
      />
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsUpgrade)
