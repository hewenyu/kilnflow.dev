import { Label } from '@primer/react'
import { useState } from 'react'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Callout } from '../components/Callout'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { useNow } from '../components/Time'
import { Trans, useT } from '../i18n/locale'
import { toDate } from '../lib/format'
import { AutoscalingFormAlert } from './autoscaling/FormAlert'
import { OverviewTab } from './autoscaling/OverviewTab'
import { ProviderFormDialog } from './autoscaling/ProviderFormDialog'
import { ProvidersTab } from './autoscaling/ProvidersTab'
import { RuntimeTab } from './autoscaling/RuntimeTab'
import { ScopeAndTabs } from './autoscaling/ScopeAndTabs'
import { TemplateFormDialog } from './autoscaling/TemplateFormDialog'
import { TemplateInspectorDialog } from './autoscaling/TemplateInspectorDialog'
import { TemplatesTab } from './autoscaling/TemplatesTab'
import { UsageTab } from './autoscaling/UsageTab'
import css from './autoscaling/autoscaling.module.css'
import { collectHealthIssues, extractCloudKinds, scopeAutoscalingData } from './autoscaling/metrics'
import {
  autoscalingSchema,
  cooldownTickMs,
  detectFailedForm,
  type AutoscalingData,
  type CloudProvider,
  type CloudTemplate,
} from './autoscaling/schema'
import { useAutoscalingUIState } from './autoscaling/state'
import { settingsTags } from './settings/common'

type ProviderDialogState = { mode: 'create' } | { mode: 'edit'; providerID: number } | null
type TemplateDialogState = { mode: 'create' } | { mode: 'edit'; templateID: number } | null

function SettingsAutoscaling({ data }: PageProps<AutoscalingData>) {
  const t = useT()
  const failed = detectFailedForm(data.Form)
  const {
    state,
    setTab,
    setCloudKind,
    setProviderScope,
    clearScope,
    setTemplateGroupBy,
    setGroupExpanded,
    setManyGroupsExpanded,
    setRuntimeSubTab,
    setUsageMonth,
    setUsageView,
    jumpTo,
  } = useAutoscalingUIState(data, failed)

  const [providerDialog, setProviderDialog] = useState<ProviderDialogState>(() => {
    if (failed?.kind !== 'provider') return null
    return failed.editID === null ? { mode: 'create' } : { mode: 'edit', providerID: failed.editID }
  })
  const [templateDialog, setTemplateDialog] = useState<TemplateDialogState>(() => {
    if (failed?.kind !== 'template') return null
    return failed.editID === null ? { mode: 'create' } : { mode: 'edit', templateID: failed.editID }
  })
  const [inspectingTemplateID, setInspectingTemplateID] = useState<number | null>(null)

  const hasCooldown =
    data.Templates.some((tpl) => toDate(tpl.CooldownUntil) !== null) ||
    data.CacheDisks.some((d) => toDate(d.CooldownUntil) !== null)
  const now = useNow(cooldownTickMs, hasCooldown)

  const cloudKinds = extractCloudKinds(data)
  const scoped = scopeAutoscalingData(data, { cloudKind: state.cloudKind, providerID: state.providerID })
  const health = collectHealthIssues(scoped, data.Providers, now)

  const dialogOpen = providerDialog !== null || templateDialog !== null || inspectingTemplateID !== null
  const hasActiveCacheDisks = data.CacheDisks.some(
    (d) => d.State === 'creating' || d.State === 'attached' || d.State === 'deleting',
  )
  const liveActive =
    (data.Instances.length > 0 ||
      data.CurrentMonth.ActiveInstances > 0 ||
      data.CurrentMonth.BootingInstances > 0 ||
      hasActiveCacheDisks) &&
    !dialogOpen
  useLive(liveActive)

  const activeProviderForEdit: CloudProvider | null =
    providerDialog?.mode === 'edit' ? (data.Providers.find((p) => p.ID === providerDialog.providerID) ?? null) : null
  const activeTemplateForEdit: CloudTemplate | null =
    templateDialog?.mode === 'edit' ? (data.Templates.find((tpl) => tpl.ID === templateDialog.templateID) ?? null) : null
  const inspectedTemplate: CloudTemplate | null =
    inspectingTemplateID !== null ? (data.Templates.find((tpl) => tpl.ID === inspectingTemplateID) ?? null) : null

  const providerFormState =
    failed?.kind === 'provider' &&
    ((providerDialog?.mode === 'create' && failed.editID === null) ||
      (providerDialog?.mode === 'edit' && failed.editID === providerDialog.providerID))
      ? data.Form
      : null

  const templateFormState =
    failed?.kind === 'template' &&
    ((templateDialog?.mode === 'create' && failed.editID === null) ||
      (templateDialog?.mode === 'edit' && failed.editID === templateDialog.templateID))
      ? data.Form
      : null

  const showTopFormAlert = Boolean(data.Form?.Failed) && !providerFormState && !templateFormState

  return (
    <SettingsLayout section={data.Section}>
      <div className={css.page}>
        <Subhead
          description={t('autoscaling.description')}
          actions={
            <Label variant={data.GlobalEnabled ? 'success' : 'secondary'}>
              {t(data.GlobalEnabled ? 'autoscaling.globalOn' : 'autoscaling.globalOff')}
            </Label>
          }
        >
          {t('settingsNav.autoscaling')}
        </Subhead>

        {!data.Configured && (
          <Callout tone="warning" title={t('autoscaling.notConfiguredTitle')}>
            <Trans id="autoscaling.notConfiguredBody" tags={settingsTags} />
          </Callout>
        )}

        {showTopFormAlert && <AutoscalingFormAlert form={data.Form} />}

        <ScopeAndTabs
          data={data}
          scoped={scoped}
          cloudKinds={cloudKinds}
          health={health}
          state={state}
          onSelectTab={setTab}
          onSelectCloudKind={setCloudKind}
          onSelectProvider={setProviderScope}
          onClearScope={clearScope}
        />

        {state.tab === 'overview' && (
          <OverviewTab
            data={data}
            scoped={scoped}
            health={health}
            now={now}
            onJump={jumpTo}
            onAddProvider={() => setProviderDialog({ mode: 'create' })}
          />
        )}

        {state.tab === 'templates' && (
          <TemplatesTab
            data={data}
            scoped={scoped}
            groupBy={state.templateGroupBy}
            expandedGroups={state.expandedGroups}
            now={now}
            onChangeGroupBy={setTemplateGroupBy}
            onToggleGroup={setGroupExpanded}
            onSetManyGroups={setManyGroupsExpanded}
            onAddTemplate={() => setTemplateDialog({ mode: 'create' })}
            onInspectTemplate={(tpl) => setInspectingTemplateID(tpl.ID)}
            onEditTemplate={(tpl) => setTemplateDialog({ mode: 'edit', templateID: tpl.ID })}
          />
        )}

        {state.tab === 'providers' && (
          <ProvidersTab
            data={data}
            scoped={scoped}
            onAddProvider={() => setProviderDialog({ mode: 'create' })}
            onEditProvider={(p) => setProviderDialog({ mode: 'edit', providerID: p.ID })}
          />
        )}

        {state.tab === 'runtime' && (
          <RuntimeTab
            scoped={scoped}
            subTab={state.runtimeSubTab}
            liveActive={liveActive}
            now={now}
            onChangeSubTab={setRuntimeSubTab}
          />
        )}

        {state.tab === 'usage' && (
          <UsageTab
            scoped={scoped}
            currentMonth={data.CurrentMonth.Month}
            selectedMonth={state.usageMonth}
            viewMode={state.usageView}
            onSelectMonth={setUsageMonth}
            onChangeViewMode={setUsageView}
          />
        )}

        {inspectedTemplate && (
          <TemplateInspectorDialog
            template={inspectedTemplate}
            now={now}
            onClose={() => setInspectingTemplateID(null)}
            onEdit={(tpl) => {
              setInspectingTemplateID(null)
              setTemplateDialog({ mode: 'edit', templateID: tpl.ID })
            }}
          />
        )}

        {providerDialog && (
          <ProviderFormDialog
            key={providerDialog.mode === 'edit' ? `edit-${providerDialog.providerID}` : 'create'}
            provider={activeProviderForEdit}
            supportedKinds={data.SupportedKinds}
            form={providerFormState}
            onClose={() => setProviderDialog(null)}
          />
        )}

        {templateDialog && (
          <TemplateFormDialog
            key={templateDialog.mode === 'edit' ? `edit-${templateDialog.templateID}` : 'create'}
            template={activeTemplateForEdit}
            providers={data.Providers}
            preferredProviderID={scoped.selectedProvider?.ID ?? scoped.providers[0]?.ID ?? null}
            form={templateFormState}
            onClose={() => setTemplateDialog(null)}
          />
        )}
      </div>
    </SettingsLayout>
  )
}

export default definePage(autoscalingSchema, SettingsAutoscaling)
