import { CloudIcon, PencilIcon, PlusIcon, ServerIcon, SyncIcon } from '@primer/octicons-react'
import { Button, Checkbox, CounterLabel, FormControl, Label, Select, Textarea, TextInput } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Box, BoxBody, BoxHeader, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { EmptyState } from '../components/EmptyState'
import { ConfirmForm, Form, SubmitButton } from '../components/Form'
import { elasticStateText, type TFn } from '../components/RunnerSchema'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Ago, useNow } from '../components/Time'
import { Msg, Trans, useLocale, useT } from '../i18n/locale'
import { isEmpty, isMsgKey } from '../i18n/messages'
import { fieldError, formStateSchema, list, type FormState } from '../lib/envelope'
import { clock, toDate } from '../lib/format'
import { settingsCss, settingsTags } from './settings/common'
import table from './settings_people.module.css'
import css from './settings_autoscaling.module.css'

const providerViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  Kind: z.string(),
  AuthMode: z.string().optional(),
  Enabled: z.boolean(),
  MaxInstances: z.number(),
  ProjectID: z.string(),
  Network: z.string(),
  Subnetwork: z.string(),
  ClusterTag: z.string(),
  CredentialsHint: z.string(),
  HasCredentials: z.boolean(),
  LastError: z.string(),
  LastCheckedAt: z.string().nullable().optional(),
})
type CloudProvider = z.infer<typeof providerViewSchema>

const templateViewSchema = z.object({
  ID: z.number(),
  ProviderID: z.number(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  Name: z.string(),
  Pool: z.string(),
  ScaleMode: z.string(),
  Platforms: list(z.string()),
  Executors: list(z.string()),
  CPU: z.number(),
  MemoryGiB: z.number(),
  SchedulableMemoryGiB: z.number().optional(),
  MaxJobs: z.number(),
  NominalCapacity: z.boolean().optional().default(false),
  Spot: z.boolean(),
  HourlyCostUSD: z.number(),
  OSLicensePerVCPUHourlyUSD: z.number().optional().default(0),
  DiskGBMonthlyUSD: z.number().optional().default(0),
  EphemeralIPHourlyUSD: z.number().optional().default(0),
  MinBillingSeconds: z.number().optional().default(60),
  Priority: z.number(),
  MaxInstances: z.number(),
  QueueGraceSeconds: z.number(),
  IdleTimeoutSeconds: z.number(),
  FirstIdleTimeoutSeconds: z.number(),
  FastIdleTimeoutSeconds: z.number().optional().default(60),
  MaxLifetimeSeconds: z.number(),
  MachineType: z.string(),
  Image: z.string(),
  DiskSizeGB: z.number(),
  DiskType: z.string(),
  CacheDiskEnabled: z.boolean().optional().default(false),
  CacheDiskSizeGB: z.number().optional().default(0),
  CacheDiskType: z.string().optional().default(''),
  Zones: list(z.string()),
  ExternalIP: z.boolean(),
  NetworkTier: z.string().optional().default('STANDARD'),
  RunnerDownloadURL: z.string(),
  CooldownUntil: z.string().nullable().optional(),
  LastError: z.string(),
})
type CloudTemplate = z.infer<typeof templateViewSchema>

const instanceViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  TemplateName: z.string(),
  Zone: z.string(),
  CacheDiskName: z.string().optional().default(''),
  State: z.string(),
  Spot: z.boolean(),
  TriggerReason: z.string(),
  TerminationReason: z.string(),
  JobsExecuted: z.number(),
  CreatedAt: z.string(),
  BootedAt: z.string().nullable().optional(),
  LastError: z.string(),
})
type CloudInstance = z.infer<typeof instanceViewSchema>

const cacheDiskViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  ProviderName: z.string(),
  ProviderKind: z.string(),
  TemplateName: z.string(),
  Zone: z.string(),
  SizeGB: z.number(),
  DiskType: z.string(),
  State: z.string(),
  AttachedInstanceName: z.string(),
  BootFailures: z.number(),
  CooldownUntil: z.string().nullable().optional(),
  LastUsedAt: z.string(),
  CreatedAt: z.string(),
  DeletedAt: z.string().nullable().optional(),
  LastError: z.string(),
})
type CloudCacheDisk = z.infer<typeof cacheDiskViewSchema>

const usageViewSchema = z.object({
  Month: z.string(),
  ProviderKind: z.string(),
  ProviderName: z.string(),
  TemplateName: z.string(),
  Spot: z.boolean(),
  Launches: z.number(),
  Failures: z.number(),
  Preemptions: z.number(),
  JobsExecuted: z.number(),
  RuntimeSeconds: z.number(),
  ExecSeconds: z.number().optional().default(0),
  ComputeCostUSD: z.number().optional().default(0),
  LicenseCostUSD: z.number().optional().default(0),
  DiskCostUSD: z.number().optional().default(0),
  IPCostUSD: z.number().optional().default(0),
  EstimatedCostUSD: z.number(),
})

const monthSummarySchema = z.object({
  Month: z.string(),
  ActiveInstances: z.number(),
  BootingInstances: z.number(),
  Launches: z.number(),
  Preemptions: z.number(),
  RuntimeSeconds: z.number(),
  ExecSeconds: z.number().optional().default(0),
  ComputeCostUSD: z.number().optional().default(0),
  LicenseCostUSD: z.number().optional().default(0),
  DiskCostUSD: z.number().optional().default(0),
  IPCostUSD: z.number().optional().default(0),
  EstimatedCostUSD: z.number(),
})

const schema = z.object({
  Section: z.string().optional().default('autoscaling'),
  Configured: z.boolean(),
  GlobalEnabled: z.boolean(),
  Policy: z.string().optional().default('balanced'),
  SupportedKinds: list(z.string()),
  Providers: list(providerViewSchema),
  Templates: list(templateViewSchema),
  Instances: list(instanceViewSchema),
  CacheDisks: list(cacheDiskViewSchema).optional().default([]),
  MonthlyUsage: list(usageViewSchema),
  CurrentMonth: monthSummarySchema,
  Form: formStateSchema.optional().default(null),
})
type Data = z.infer<typeof schema>

const scaleModes = ['off', 'missing_only', 'auto'] as const
const scalePolicies = ['frugal', 'balanced', 'fast'] as const
const networkTiers = ['STANDARD', 'PREMIUM'] as const
const cooldownTickMs = 30_000

interface FailedTarget {
  kind: 'provider' | 'template'
  editID: number | null
}

function detectFailedForm(form: FormState): FailedTarget | null {
  if (!form?.Failed) return null
  const vals = form.Values
  const errs = form.Errors
  const rawID = vals?.id?.trim() ?? ''
  const editID = /^\d+$/.test(rawID) ? Number(rawID) : null
  const explicit = vals?.form_kind
  if (explicit === 'provider') return { kind: 'provider', editID }
  if (explicit === 'template') return { kind: 'template', editID }
  const keys = new Set([...Object.keys(vals ?? {}), ...Object.keys(errs ?? {})])
  if (
    keys.has('provider_id') ||
    keys.has('machine_type') ||
    keys.has('scale_mode') ||
    keys.has('platforms') ||
    keys.has('executors') ||
    keys.has('cpu') ||
    keys.has('memory_gib') ||
    keys.has('nominal_capacity') ||
    keys.has('cache_disk_enabled') ||
    keys.has('cache_disk_size_gb') ||
    keys.has('cache_disk_type') ||
    keys.has('fast_idle_timeout_seconds') ||
    keys.has('network_tier') ||
    keys.has('os_license_per_vcpu_hourly_usd') ||
    keys.has('disk_gb_monthly_usd') ||
    keys.has('ephemeral_ip_hourly_usd') ||
    keys.has('min_billing_seconds') ||
    keys.has('zones') ||
    keys.has('image')
  ) {
    return { kind: 'template', editID }
  }
  if (
    keys.has('project_id') ||
    keys.has('kind') ||
    keys.has('cluster_tag') ||
    keys.has('credentials_json') ||
    keys.has('network') ||
    keys.has('subnetwork')
  ) {
    return { kind: 'provider', editID }
  }
  return null
}

function estimatedSchedulableMemoryGiB(memGiB: number, nominal: boolean, maxJobs: number): number {
  if (!nominal || maxJobs !== 1 || !Number.isFinite(memGiB) || memGiB <= 0) return memGiB
  const bytesPerGiB = 1024 ** 3
  const memBytes = Math.round(memGiB * bytesPerGiB)
  const deduct = Math.min(512 * 1024 ** 2, Math.floor(memBytes / 16))
  return Math.max(memBytes - deduct, 0) / bytesPerGiB
}

function formatGiB(v: number): string {
  if (!Number.isFinite(v)) return '0'
  return String(Number(v.toFixed(2)))
}

function formVal(form: FormState, name: string, fallback: string): string {
  if (form?.Values && Object.hasOwn(form.Values, name)) return form.Values[name] ?? ''
  return fallback
}

function formBool(form: FormState, name: string, fallback: boolean): boolean {
  if (form?.Values && Object.hasOwn(form.Values, name)) return form.Values[name] === 'true'
  return fallback
}

function fieldErrProps(form: FormState, name: string) {
  const err = fieldError(form, name)
  return {
    err,
    validationStatus: err ? ('error' as const) : undefined,
    'aria-invalid': err ? true : undefined,
  }
}

function AutoscalingFormAlert({ form }: { form: FormState }) {
  const t = useT()
  if (!form?.Failed) return null
  const general = fieldError(form, '_')
  const details = Object.entries(form.Errors ?? {}).filter(([k, v]) => k !== '_' && !isEmpty(v))
  return (
    <Callout tone="critical" title={t('settingsForm.notSaved')}>
      {general ? <Msg text={general} /> : t('settingsForm.fixFields')}
      {details.length > 0 && (
        <ul className={css.alertErrors}>
          {details.map(([k, err]) => (
            <li key={k}>
              <Msg text={err} />
            </li>
          ))}
        </ul>
      )}
    </Callout>
  )
}

function providerKindLabel(kind: string, t: TFn): string {
  const key = `cloudKind.${kind}`
  return isMsgKey(key) ? t(key) : kind.toUpperCase()
}

function scaleModeLabel(mode: string, t: TFn): string {
  const key = `scaleMode.${mode}`
  return isMsgKey(key) ? t(key) : mode
}

function scalePolicyLabel(policy: string, t: TFn): string {
  const key = `scalePolicy.${policy}`
  return isMsgKey(key) ? t(key) : policy
}

function scalePolicyDesc(policy: string, t: TFn): string {
  const key = `scalePolicyDesc.${policy}`
  return isMsgKey(key) ? t(key) : ''
}

function networkTierOptionLabel(tier: string, t: TFn): string {
  return tier === 'PREMIUM' ? t('autoscaling.networkTierPremium') : t('autoscaling.networkTierStandard')
}

function terminationReasonText(reason: string, t: TFn): string {
  const key = `terminationReason.${reason}`
  return isMsgKey(key) ? t(key) : reason
}

function elasticStateVariant(state: string): 'success' | 'attention' | 'danger' | 'secondary' {
  switch (state) {
    case 'online':
      return 'success'
    case 'creating':
    case 'booting':
    case 'draining':
      return 'attention'
    case 'failed':
      return 'danger'
    default:
      return 'secondary'
  }
}

function cacheDiskStateText(state: string, t: TFn): string {
  const key = `cacheDiskState.${state}`
  return isMsgKey(key) ? t(key) : state
}

function cacheDiskStateVariant(state: string): 'success' | 'attention' | 'danger' | 'secondary' {
  switch (state) {
    case 'attached':
      return 'success'
    case 'creating':
    case 'deleting':
      return 'attention'
    case 'failed':
      return 'danger'
    default:
      return 'secondary'
  }
}

function formatRuntime(seconds: number, t: TFn): string {
  const s = Math.max(0, Math.round(seconds))
  if (s < 60) return t('duration.seconds', { s })
  if (s < 3600) return t('duration.minutes', { m: Math.floor(s / 60), s: s % 60 })
  return t('duration.hours', { h: Math.floor(s / 3600), m: Math.floor((s % 3600) / 60) })
}

function formatUSD(amount: number): string {
  return `$${amount.toFixed(2)}`
}

function formatEfficiency(execSeconds: number, runtimeSeconds: number): string {
  if (runtimeSeconds <= 0) return '—'
  return `${((Math.max(0, execSeconds) / runtimeSeconds) * 100).toFixed(1)}%`
}

function GlobalControlSection({ data }: { data: Data }) {
  const t = useT()
  const m = data.CurrentMonth
  const activePolicy = scalePolicies.find((p) => p === data.Policy) ?? 'balanced'
  return (
    <Box as="section" aria-labelledby="global-control-title">
      <BoxHeader title={t('autoscaling.globalTitle')} id="global-control-title">
        <Label variant={data.GlobalEnabled ? 'success' : 'secondary'}>
          {t(data.GlobalEnabled ? 'autoscaling.globalOn' : 'autoscaling.globalOff')}
        </Label>
      </BoxHeader>
      <BoxRow className={css.globalRow}>
        <div className={css.globalText}>
          <p>{t('autoscaling.globalDesc')}</p>
        </div>
        <Form action="/settings/autoscaling/global" aria-label={t('autoscaling.globalFormLabel')}>
          <input type="hidden" name="enabled" value={data.GlobalEnabled ? 'false' : 'true'} />
          <SubmitButton variant={data.GlobalEnabled ? 'default' : 'primary'} disabled={!data.Configured && !data.GlobalEnabled}>
            {t(data.GlobalEnabled ? 'autoscaling.disableGlobal' : 'autoscaling.enableGlobal')}
          </SubmitButton>
        </Form>
      </BoxRow>
      <BoxRow className={css.globalRow}>
        <div className={css.globalText}>
          <div className={css.policyHead}>
            <strong>{t('autoscaling.policyLabel')}</strong>
            <Label variant="accent">{scalePolicyLabel(activePolicy, t)}</Label>
          </div>
          <p>{scalePolicyDesc(activePolicy, t) || t('autoscaling.policyDesc')}</p>
          <p className={css.note}>{t('autoscaling.policyDesc')}</p>
        </div>
        <div className={css.modeGroup} role="group" aria-label={t('autoscaling.policyGroupLabel')}>
          {scalePolicies.map((policy) => (
            <Form
              key={policy}
              action="/settings/autoscaling/policy"
              aria-label={t('autoscaling.switchPolicyLabel', { policy: scalePolicyLabel(policy, t) })}
            >
              <input type="hidden" name="policy" value={policy} />
              <SubmitButton
                size="small"
                variant={activePolicy === policy ? 'primary' : 'default'}
                aria-pressed={activePolicy === policy}
              >
                {scalePolicyLabel(policy, t)}
              </SubmitButton>
            </Form>
          ))}
        </div>
      </BoxRow>
      <BoxRow className={css.itemBody}>
        <div className={css.kpiGrid} aria-label={t('autoscaling.kpiLabel', { month: m.Month })}>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiActive')}</span>
            <span className={css.kpiValue}>{m.ActiveInstances}</span>
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiBooting')}</span>
            <span className={css.kpiValue}>{m.BootingInstances}</span>
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiLaunches')}</span>
            <span className={css.kpiValue}>{m.Launches}</span>
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiPreemptions')}</span>
            <span className={css.kpiValue}>{m.Preemptions}</span>
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiRuntime')}</span>
            <span className={css.kpiValue}>{formatRuntime(m.RuntimeSeconds, t)}</span>
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiExecEfficiency')}</span>
            <span className={css.kpiValue}>{formatEfficiency(m.ExecSeconds, m.RuntimeSeconds)}</span>
            {m.RuntimeSeconds > 0 && (
              <span className={css.kpiSub}>{t('autoscaling.kpiExecSub', { exec: formatRuntime(m.ExecSeconds, t) })}</span>
            )}
          </div>
          <div className={css.kpiCard}>
            <span className={css.kpiLabel}>{t('autoscaling.kpiCost', { month: m.Month })}</span>
            <span className={css.kpiValue}>{formatUSD(m.EstimatedCostUSD)}</span>
          </div>
        </div>
        <p className={css.kpiBreakdown}>
          {t('autoscaling.costBreakdown', {
            compute: formatUSD(m.ComputeCostUSD),
            license: formatUSD(m.LicenseCostUSD),
            disk: formatUSD(m.DiskCostUSD),
            ip: formatUSD(m.IPCostUSD),
          })}
        </p>
      </BoxRow>
    </Box>
  )
}

function ProviderForm({
  provider,
  supportedKinds,
  form,
  onCancel,
}: {
  provider: CloudProvider | null
  supportedKinds: readonly string[]
  form: FormState
  onCancel: () => void
}) {
  const t = useT()
  const [enabled, setEnabled] = useState(() => formBool(form, 'enabled', provider ? provider.Enabled : true))
  const kinds = supportedKinds.length > 0 ? supportedKinds : ['gcp']
  const editing = provider !== null
  const nameErr = fieldErrProps(form, 'name')
  const kindErr = fieldErrProps(form, 'kind')
  const projectErr = fieldErrProps(form, 'project_id')
  const maxErr = fieldErrProps(form, 'max_instances')
  const clusterErr = fieldErrProps(form, 'cluster_tag')
  const networkErr = fieldErrProps(form, 'network')
  const subnetErr = fieldErrProps(form, 'subnetwork')
  const credErr = fieldErrProps(form, 'credentials_json')
  return (
    <Form
      action="/settings/autoscaling/providers"
      className={css.formGrid}
      aria-label={editing ? t('autoscaling.editProviderForm', { name: provider.Name }) : t('autoscaling.addProviderForm')}
    >
      <input type="hidden" name="id" value={editing ? String(provider.ID) : ''} />
      <input type="hidden" name="enabled" value={enabled ? 'true' : 'false'} />

      <FormControl required>
        <FormControl.Label>{t('autoscaling.providerName')}</FormControl.Label>
        <TextInput
          name="name"
          block
          defaultValue={formVal(form, 'name', provider?.Name ?? '')}
          autoComplete="off"
          validationStatus={nameErr.validationStatus}
          aria-invalid={nameErr['aria-invalid']}
        />
        {nameErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={nameErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.providerKind')}</FormControl.Label>
        <Select
          name="kind"
          block
          defaultValue={formVal(form, 'kind', provider?.Kind ?? kinds[0] ?? 'gcp')}
          validationStatus={kindErr.validationStatus}
          aria-invalid={kindErr['aria-invalid']}
        >
          {kinds.map((k) => (
            <Select.Option key={k} value={k}>
              {providerKindLabel(k, t)}
            </Select.Option>
          ))}
        </Select>
        {kindErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={kindErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.projectID')}</FormControl.Label>
        <TextInput
          name="project_id"
          block
          monospace
          defaultValue={formVal(form, 'project_id', provider?.ProjectID ?? '')}
          autoComplete="off"
          validationStatus={projectErr.validationStatus}
          aria-invalid={projectErr['aria-invalid']}
        />
        {projectErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={projectErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxInstances')}</FormControl.Label>
        <TextInput
          name="max_instances"
          type="number"
          min={1}
          block
          defaultValue={formVal(form, 'max_instances', String(provider?.MaxInstances ?? 8))}
          validationStatus={maxErr.validationStatus}
          aria-invalid={maxErr['aria-invalid']}
        />
        {maxErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={maxErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.clusterTag')}</FormControl.Label>
        <TextInput
          name="cluster_tag"
          block
          monospace
          defaultValue={formVal(form, 'cluster_tag', provider?.ClusterTag ?? '')}
          placeholder={t('autoscaling.clusterTagPlaceholder')}
          autoComplete="off"
          validationStatus={clusterErr.validationStatus}
          aria-invalid={clusterErr['aria-invalid']}
        />
        <FormControl.Caption>{t('autoscaling.clusterTagCaption')}</FormControl.Caption>
        {clusterErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={clusterErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.network')}</FormControl.Label>
        <TextInput
          name="network"
          block
          monospace
          defaultValue={formVal(form, 'network', provider?.Network ?? '')}
          autoComplete="off"
          validationStatus={networkErr.validationStatus}
          aria-invalid={networkErr['aria-invalid']}
        />
        {networkErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={networkErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull}>
        <FormControl.Label>{t('autoscaling.subnetwork')}</FormControl.Label>
        <TextInput
          name="subnetwork"
          block
          monospace
          defaultValue={formVal(form, 'subnetwork', provider?.Subnetwork ?? '')}
          autoComplete="off"
          validationStatus={subnetErr.validationStatus}
          aria-invalid={subnetErr['aria-invalid']}
        />
        {subnetErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={subnetErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull}>
        <Checkbox checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
        <FormControl.Label>{t('autoscaling.providerEnabled')}</FormControl.Label>
        <FormControl.Caption>{t('autoscaling.providerEnabledCaption')}</FormControl.Caption>
      </FormControl>

      <FormControl className={css.formFull} required={!editing}>
        <FormControl.Label>{t('autoscaling.credentialsJSON')}</FormControl.Label>
        <Textarea
          name="credentials_json"
          block
          rows={5}
          defaultValue=""
          className={settingsCss.mono}
          resize="vertical"
          spellCheck={false}
          autoCapitalize="off"
          validationStatus={credErr.validationStatus}
          aria-invalid={credErr['aria-invalid']}
        />
        <FormControl.Caption>
          {editing ? t('autoscaling.credentialsRotateCaption') : t('autoscaling.credentialsNewCaption')}
        </FormControl.Caption>
        {credErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={credErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <div className={`${settingsCss.actions ?? ''} ${css.formFull ?? ''}`}>
        <SubmitButton variant="primary">{t('settingsForm.save')}</SubmitButton>
        <Button type="button" onClick={onCancel}>
          {t('form.cancel')}
        </Button>
      </div>
    </Form>
  )
}

function ProvidersSection({
  data,
  failed,
  adding,
  setAdding,
  editingID,
  setEditingID,
}: {
  data: Data
  failed: FailedTarget | null
  adding: boolean
  setAdding: (v: boolean) => void
  editingID: number | null
  setEditingID: (id: number | null) => void
}) {
  const t = useT()
  const addForm = failed?.kind === 'provider' && failed.editID === null ? data.Form : null
  return (
    <section aria-labelledby="providers-title" className={settingsCss.section}>
      <Subhead
        level={2}
        id="providers-title"
        description={t('autoscaling.providersDesc')}
        actions={
          <Button
            size="small"
            variant={data.Providers.length === 0 ? 'primary' : 'default'}
            leadingVisual={PlusIcon}
            disabled={!data.Configured}
            onClick={() => {
              setEditingID(null)
              setAdding(!adding)
            }}
          >
            {t('autoscaling.addProvider')}
          </Button>
        }
      >
        {t('autoscaling.providersTitle')}
      </Subhead>

      {adding && (
        <Box className={css.formBox}>
          <BoxHeader title={t('autoscaling.addProvider')} level={3} />
          <BoxBody>
            <ProviderForm provider={null} supportedKinds={data.SupportedKinds} form={addForm} onCancel={() => setAdding(false)} />
          </BoxBody>
        </Box>
      )}

      {data.Providers.length > 0 ? (
        <Box className={adding ? css.formBox : undefined}>
          {data.Providers.map((p) => {
            const editForm = failed?.kind === 'provider' && failed.editID === p.ID ? data.Form : null
            return (
              <BoxRow key={p.ID} className={css.itemBody}>
                <div className={css.itemHead}>
                  <div className={css.itemTitle}>
                    <h3>{p.Name}</h3>
                    <Label variant="accent">{providerKindLabel(p.Kind, t)}</Label>
                    <Label variant={p.Enabled ? 'success' : 'secondary'}>
                      {t(p.Enabled ? 'autoscaling.enabled' : 'autoscaling.disabled')}
                    </Label>
                  </div>
                  <div className={css.itemOps}>
                    <Form action={`/settings/autoscaling/providers/${p.ID}/toggle`} aria-label={t('autoscaling.toggleProviderLabel', { name: p.Name })}>
                      <input type="hidden" name="enabled" value={p.Enabled ? 'false' : 'true'} />
                      <SubmitButton size="small">{t(p.Enabled ? 'autoscaling.disable' : 'autoscaling.enable')}</SubmitButton>
                    </Form>
                    <Form action={`/settings/autoscaling/providers/${p.ID}/test`} aria-label={t('autoscaling.testProviderLabel', { name: p.Name })}>
                      <SubmitButton size="small" leadingVisual={SyncIcon}>
                        {t('autoscaling.testConnection')}
                      </SubmitButton>
                    </Form>
                    <Button
                      size="small"
                      leadingVisual={PencilIcon}
                      onClick={() => {
                        setAdding(false)
                        setEditingID(editingID === p.ID ? null : p.ID)
                      }}
                    >
                      {t('autoscaling.editRotate')}
                    </Button>
                    <ConfirmForm
                      action={`/settings/autoscaling/providers/${p.ID}/delete`}
                      button={t('autoscaling.delete')}
                      buttonProps={{ size: 'small' }}
                      title={t('autoscaling.deleteProviderTitle', { name: p.Name })}
                      confirmLabel={t('autoscaling.deleteProviderConfirm', { name: p.Name })}
                    >
                      {t('autoscaling.deleteProviderBody', { name: p.Name })}
                    </ConfirmForm>
                  </div>
                </div>

                <dl className={css.facts}>
                  <div>
                    <dt>{t('autoscaling.projectID')}</dt>
                    <dd className="mono">{p.ProjectID || '—'}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.maxInstances')}</dt>
                    <dd className="num">{p.MaxInstances}</dd>
                  </div>
                  {p.ClusterTag && (
                    <div>
                      <dt>{t('autoscaling.clusterTag')}</dt>
                      <dd className="mono">{p.ClusterTag}</dd>
                    </div>
                  )}
                  {p.Network && (
                    <div>
                      <dt>{t('autoscaling.network')}</dt>
                      <dd className="mono">{p.Network}</dd>
                    </div>
                  )}
                  {p.Subnetwork && (
                    <div>
                      <dt>{t('autoscaling.subnetwork')}</dt>
                      <dd className="mono">{p.Subnetwork}</dd>
                    </div>
                  )}
                  <div>
                    <dt>{t('autoscaling.credentials')}</dt>
                    <dd>
                      {p.CredentialsHint || p.HasCredentials ? (
                        <span className="mono">{p.CredentialsHint || t('settingsCommon.set')}</span>
                      ) : (
                        <span className={settingsCss.muted}>{t('settingsCommon.notSet')}</span>
                      )}
                    </dd>
                  </div>
                  {p.LastCheckedAt && (
                    <div>
                      <dt>{t('autoscaling.lastChecked')}</dt>
                      <dd>
                        <Ago t={p.LastCheckedAt} />
                      </dd>
                    </div>
                  )}
                </dl>

                {p.HasCredentials && <p className={css.note}>{t('autoscaling.revokeKeyNote')}</p>}
                {p.LastError && <p className={css.err}>{p.LastError}</p>}

                {editingID === p.ID && (
                  <div className={css.formInline}>
                    <ProviderForm provider={p} supportedKinds={data.SupportedKinds} form={editForm} onCancel={() => setEditingID(null)} />
                  </div>
                )}
              </BoxRow>
            )
          })}
        </Box>
      ) : (
        !adding && (
          <Box>
            <EmptyState icon={CloudIcon} title={t('autoscaling.providersEmptyTitle')}>
              {t('autoscaling.providersEmptyText')}
            </EmptyState>
          </Box>
        )
      )}
    </section>
  )
}

function TemplateForm({
  template,
  providers,
  form,
  onCancel,
}: {
  template: CloudTemplate | null
  providers: readonly CloudProvider[]
  form: FormState
  onCancel: () => void
}) {
  const t = useT()
  const [spot, setSpot] = useState(() => formBool(form, 'spot', template ? template.Spot : true))
  const [externalIP, setExternalIP] = useState(() => formBool(form, 'external_ip', template ? template.ExternalIP : true))
  const [memoryGiB, setMemoryGiB] = useState(() => formVal(form, 'memory_gib', String(template?.MemoryGiB ?? 16)))
  const [maxJobs, setMaxJobs] = useState(() => formVal(form, 'max_jobs', String(template?.MaxJobs ?? 2)))
  const [nominalCapacity, setNominalCapacity] = useState(() =>
    formBool(form, 'nominal_capacity', template ? template.NominalCapacity : false),
  )
  const [cacheDiskEnabled, setCacheDiskEnabled] = useState(() => formBool(form, 'cache_disk_enabled', template ? template.CacheDiskEnabled : false))
  const [cacheDiskSizeGB, setCacheDiskSizeGB] = useState(() =>
    formVal(form, 'cache_disk_size_gb', template && template.CacheDiskSizeGB > 0 ? String(template.CacheDiskSizeGB) : '60'),
  )
  const [cacheDiskType, setCacheDiskType] = useState(() => formVal(form, 'cache_disk_type', template?.CacheDiskType ?? ''))
  const editing = template !== null
  const maxJobsNum = Number(maxJobs)
  const isExclusive = maxJobsNum === 1
  const nominalEffective = nominalCapacity && isExclusive
  const previewSchedGiB = estimatedSchedulableMemoryGiB(Number(memoryGiB), nominalEffective, maxJobsNum)
  const defaultProviderID = formVal(form, 'provider_id', template ? String(template.ProviderID) : String(providers[0]?.ID ?? ''))
  const nameErr = fieldErrProps(form, 'name')
  const providerErr = fieldErrProps(form, 'provider_id')
  const poolErr = fieldErrProps(form, 'pool')
  const modeErr = fieldErrProps(form, 'scale_mode')
  const platformsErr = fieldErrProps(form, 'platforms')
  const executorsErr = fieldErrProps(form, 'executors')
  const cpuErr = fieldErrProps(form, 'cpu')
  const memErr = fieldErrProps(form, 'memory_gib')
  const maxJobsErr = fieldErrProps(form, 'max_jobs')
  const nominalErr = fieldErrProps(form, 'nominal_capacity')
  const maxInstErr = fieldErrProps(form, 'max_instances')
  const costErr = fieldErrProps(form, 'hourly_cost_usd')
  const osLicenseErr = fieldErrProps(form, 'os_license_per_vcpu_hourly_usd')
  const diskCostErr = fieldErrProps(form, 'disk_gb_monthly_usd')
  const ipCostErr = fieldErrProps(form, 'ephemeral_ip_hourly_usd')
  const minBillingErr = fieldErrProps(form, 'min_billing_seconds')
  const priorityErr = fieldErrProps(form, 'priority')
  const machineErr = fieldErrProps(form, 'machine_type')
  const zonesErr = fieldErrProps(form, 'zones')
  const imageErr = fieldErrProps(form, 'image')
  const diskSizeErr = fieldErrProps(form, 'disk_size_gb')
  const diskTypeErr = fieldErrProps(form, 'disk_type')
  const cacheDiskSizeErr = fieldErrProps(form, 'cache_disk_size_gb')
  const cacheDiskTypeErr = fieldErrProps(form, 'cache_disk_type')
  const graceErr = fieldErrProps(form, 'queue_grace_seconds')
  const idleErr = fieldErrProps(form, 'idle_timeout_seconds')
  const firstIdleErr = fieldErrProps(form, 'first_idle_timeout_seconds')
  const fastIdleErr = fieldErrProps(form, 'fast_idle_timeout_seconds')
  const lifetimeErr = fieldErrProps(form, 'max_lifetime_seconds')
  const networkTierErr = fieldErrProps(form, 'network_tier')
  const dlErr = fieldErrProps(form, 'runner_download_url')
  return (
    <Form
      action="/settings/autoscaling/templates"
      className={css.formGrid}
      aria-label={editing ? t('autoscaling.editTemplateForm', { name: template.Name }) : t('autoscaling.addTemplateForm')}
    >
      <input type="hidden" name="id" value={editing ? String(template.ID) : ''} />
      <input type="hidden" name="spot" value={spot ? 'true' : 'false'} />
      <input type="hidden" name="external_ip" value={externalIP ? 'true' : 'false'} />
      <input type="hidden" name="nominal_capacity" value={nominalEffective ? 'true' : 'false'} />
      <input type="hidden" name="cache_disk_enabled" value={cacheDiskEnabled ? 'true' : 'false'} />

      <FormControl required>
        <FormControl.Label>{t('autoscaling.templateName')}</FormControl.Label>
        <TextInput
          name="name"
          block
          defaultValue={formVal(form, 'name', template?.Name ?? '')}
          autoComplete="off"
          validationStatus={nameErr.validationStatus}
          aria-invalid={nameErr['aria-invalid']}
        />
        {nameErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={nameErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.provider')}</FormControl.Label>
        <Select
          name="provider_id"
          block
          defaultValue={defaultProviderID}
          validationStatus={providerErr.validationStatus}
          aria-invalid={providerErr['aria-invalid']}
        >
          {providers.map((p) => (
            <Select.Option key={p.ID} value={String(p.ID)}>
              {p.Name} ({providerKindLabel(p.Kind, t)})
            </Select.Option>
          ))}
        </Select>
        {providerErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={providerErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>pool</FormControl.Label>
        <TextInput
          name="pool"
          block
          monospace
          defaultValue={formVal(form, 'pool', template?.Pool ?? 'default')}
          autoComplete="off"
          validationStatus={poolErr.validationStatus}
          aria-invalid={poolErr['aria-invalid']}
        />
        {poolErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={poolErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.scaleMode')}</FormControl.Label>
        <Select
          name="scale_mode"
          block
          defaultValue={formVal(form, 'scale_mode', template?.ScaleMode ?? 'auto')}
          validationStatus={modeErr.validationStatus}
          aria-invalid={modeErr['aria-invalid']}
        >
          {scaleModes.map((m) => (
            <Select.Option key={m} value={m}>
              {scaleModeLabel(m, t)}
            </Select.Option>
          ))}
        </Select>
        {modeErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={modeErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.platforms')}</FormControl.Label>
        <TextInput
          name="platforms"
          block
          monospace
          defaultValue={formVal(form, 'platforms', template ? template.Platforms.join(', ') : 'linux/amd64')}
          autoComplete="off"
          validationStatus={platformsErr.validationStatus}
          aria-invalid={platformsErr['aria-invalid']}
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
        {platformsErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={platformsErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.executors')}</FormControl.Label>
        <TextInput
          name="executors"
          block
          monospace
          defaultValue={formVal(form, 'executors', template ? template.Executors.join(', ') : 'host, oci')}
          autoComplete="off"
          validationStatus={executorsErr.validationStatus}
          aria-invalid={executorsErr['aria-invalid']}
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
        {executorsErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={executorsErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.cpu')}</FormControl.Label>
        <TextInput
          name="cpu"
          type="number"
          step="0.5"
          min={1}
          block
          defaultValue={formVal(form, 'cpu', String(template?.CPU ?? 4))}
          validationStatus={cpuErr.validationStatus}
          aria-invalid={cpuErr['aria-invalid']}
        />
        {cpuErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={cpuErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{nominalEffective ? t('autoscaling.memoryGiBNominal') : t('autoscaling.memoryGiB')}</FormControl.Label>
        <TextInput
          name="memory_gib"
          type="number"
          step="0.5"
          min={1}
          block
          value={memoryGiB}
          onChange={(e) => setMemoryGiB(e.target.value)}
          validationStatus={memErr.validationStatus}
          aria-invalid={memErr['aria-invalid']}
        />
        {nominalEffective && Number(memoryGiB) > 0 && (
          <FormControl.Caption>{t('autoscaling.memoryGiBNominalCaption', { mem: formatGiB(previewSchedGiB) })}</FormControl.Caption>
        )}
        {memErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={memErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxJobs')}</FormControl.Label>
        <TextInput
          name="max_jobs"
          type="number"
          min={1}
          block
          value={maxJobs}
          onChange={(e) => setMaxJobs(e.target.value)}
          validationStatus={maxJobsErr.validationStatus}
          aria-invalid={maxJobsErr['aria-invalid']}
        />
        {maxJobsErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={maxJobsErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull} disabled={!isExclusive}>
        <Checkbox checked={nominalEffective} onChange={(e) => setNominalCapacity(e.target.checked)} />
        <FormControl.Label>{t('autoscaling.nominalCapacityLabel')}</FormControl.Label>
        <FormControl.Caption>
          {!isExclusive
            ? t('autoscaling.nominalCapacityOnlyExclusive')
            : nominalEffective && Number(memoryGiB) > 0
              ? t('autoscaling.nominalCapacityCaptionActive', { mem: formatGiB(previewSchedGiB) })
              : t('autoscaling.nominalCapacityCaption')}
        </FormControl.Caption>
        {nominalErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={nominalErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxInstances')}</FormControl.Label>
        <TextInput
          name="max_instances"
          type="number"
          min={1}
          block
          defaultValue={formVal(form, 'max_instances', String(template?.MaxInstances ?? 4))}
          validationStatus={maxInstErr.validationStatus}
          aria-invalid={maxInstErr['aria-invalid']}
        />
        {maxInstErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={maxInstErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.hourlyCostUSD')}</FormControl.Label>
        <TextInput
          name="hourly_cost_usd"
          type="number"
          step="0.0001"
          min={0}
          block
          defaultValue={formVal(form, 'hourly_cost_usd', String(template?.HourlyCostUSD ?? 0.05))}
          validationStatus={costErr.validationStatus}
          aria-invalid={costErr['aria-invalid']}
        />
        {costErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={costErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.osLicenseCost')}</FormControl.Label>
        <TextInput
          name="os_license_per_vcpu_hourly_usd"
          type="number"
          step="0.0001"
          min={0}
          block
          defaultValue={formVal(form, 'os_license_per_vcpu_hourly_usd', String(template?.OSLicensePerVCPUHourlyUSD ?? 0))}
          validationStatus={osLicenseErr.validationStatus}
          aria-invalid={osLicenseErr['aria-invalid']}
        />
        {osLicenseErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={osLicenseErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.diskMonthlyCost')}</FormControl.Label>
        <TextInput
          name="disk_gb_monthly_usd"
          type="number"
          step="0.0001"
          min={0}
          block
          defaultValue={formVal(form, 'disk_gb_monthly_usd', String(template?.DiskGBMonthlyUSD ?? 0))}
          validationStatus={diskCostErr.validationStatus}
          aria-invalid={diskCostErr['aria-invalid']}
        />
        {diskCostErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={diskCostErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.ephemeralIPCost')}</FormControl.Label>
        <TextInput
          name="ephemeral_ip_hourly_usd"
          type="number"
          step="0.0001"
          min={0}
          block
          defaultValue={formVal(form, 'ephemeral_ip_hourly_usd', String(template?.EphemeralIPHourlyUSD ?? 0))}
          validationStatus={ipCostErr.validationStatus}
          aria-invalid={ipCostErr['aria-invalid']}
        />
        {ipCostErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={ipCostErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.minBillingSeconds')}</FormControl.Label>
        <TextInput
          name="min_billing_seconds"
          type="number"
          min={0}
          block
          defaultValue={formVal(form, 'min_billing_seconds', String(template?.MinBillingSeconds ?? 60))}
          validationStatus={minBillingErr.validationStatus}
          aria-invalid={minBillingErr['aria-invalid']}
        />
        {minBillingErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={minBillingErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.priority')}</FormControl.Label>
        <TextInput
          name="priority"
          type="number"
          block
          defaultValue={formVal(form, 'priority', String(template?.Priority ?? 100))}
          validationStatus={priorityErr.validationStatus}
          aria-invalid={priorityErr['aria-invalid']}
        />
        {priorityErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={priorityErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.machineType')}</FormControl.Label>
        <TextInput
          name="machine_type"
          block
          monospace
          defaultValue={formVal(form, 'machine_type', template?.MachineType ?? '')}
          placeholder={t('autoscaling.machineTypePlaceholder')}
          autoComplete="off"
          validationStatus={machineErr.validationStatus}
          aria-invalid={machineErr['aria-invalid']}
        />
        {machineErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={machineErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.zones')}</FormControl.Label>
        <TextInput
          name="zones"
          block
          monospace
          defaultValue={formVal(form, 'zones', template ? template.Zones.join(', ') : '')}
          placeholder={t('autoscaling.zonesPlaceholder')}
          autoComplete="off"
          validationStatus={zonesErr.validationStatus}
          aria-invalid={zonesErr['aria-invalid']}
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
        {zonesErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={zonesErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull} required>
        <FormControl.Label>{t('autoscaling.image')}</FormControl.Label>
        <TextInput
          name="image"
          block
          monospace
          defaultValue={formVal(form, 'image', template?.Image ?? '')}
          autoComplete="off"
          validationStatus={imageErr.validationStatus}
          aria-invalid={imageErr['aria-invalid']}
        />
        {imageErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={imageErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.diskSizeGB')}</FormControl.Label>
        <TextInput
          name="disk_size_gb"
          type="number"
          min={10}
          block
          defaultValue={formVal(form, 'disk_size_gb', String(template?.DiskSizeGB ?? 50))}
          validationStatus={diskSizeErr.validationStatus}
          aria-invalid={diskSizeErr['aria-invalid']}
        />
        {diskSizeErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={diskSizeErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.diskType')}</FormControl.Label>
        <TextInput
          name="disk_type"
          block
          monospace
          defaultValue={formVal(form, 'disk_type', template?.DiskType ?? 'pd-balanced')}
          autoComplete="off"
          validationStatus={diskTypeErr.validationStatus}
          aria-invalid={diskTypeErr['aria-invalid']}
        />
        {diskTypeErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={diskTypeErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull}>
        <Checkbox checked={cacheDiskEnabled} onChange={(e) => setCacheDiskEnabled(e.target.checked)} />
        <FormControl.Label>{t('autoscaling.cacheDiskEnabledLabel')}</FormControl.Label>
        <FormControl.Caption>{t('autoscaling.cacheDiskEnabledCaption')}</FormControl.Caption>
      </FormControl>

      {(cacheDiskEnabled || Boolean(cacheDiskSizeErr.err || cacheDiskTypeErr.err)) && (
        <>
          <FormControl required={cacheDiskEnabled}>
            <FormControl.Label>{t('autoscaling.cacheDiskSizeGB')}</FormControl.Label>
            <TextInput
              name="cache_disk_size_gb"
              type="number"
              min={10}
              max={65536}
              block
              value={cacheDiskSizeGB}
              onChange={(e) => setCacheDiskSizeGB(e.target.value)}
              validationStatus={cacheDiskSizeErr.validationStatus}
              aria-invalid={cacheDiskSizeErr['aria-invalid']}
            />
            {cacheDiskSizeErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={cacheDiskSizeErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl>
            <FormControl.Label>{t('autoscaling.cacheDiskType')}</FormControl.Label>
            <TextInput
              name="cache_disk_type"
              block
              monospace
              value={cacheDiskType}
              onChange={(e) => setCacheDiskType(e.target.value)}
              placeholder={t('autoscaling.cacheDiskTypePlaceholder')}
              autoComplete="off"
              validationStatus={cacheDiskTypeErr.validationStatus}
              aria-invalid={cacheDiskTypeErr['aria-invalid']}
            />
            <FormControl.Caption>{t('autoscaling.cacheDiskTypeCaption')}</FormControl.Caption>
            {cacheDiskTypeErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={cacheDiskTypeErr.err} />
              </FormControl.Validation>
            )}
          </FormControl>
        </>
      )}

      <FormControl required>
        <FormControl.Label>{t('autoscaling.queueGraceSeconds')}</FormControl.Label>
        <TextInput
          name="queue_grace_seconds"
          type="number"
          min={0}
          block
          defaultValue={formVal(form, 'queue_grace_seconds', String(template?.QueueGraceSeconds ?? 60))}
          validationStatus={graceErr.validationStatus}
          aria-invalid={graceErr['aria-invalid']}
        />
        {graceErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={graceErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.idleTimeoutSeconds')}</FormControl.Label>
        <TextInput
          name="idle_timeout_seconds"
          type="number"
          min={60}
          block
          defaultValue={formVal(form, 'idle_timeout_seconds', String(template?.IdleTimeoutSeconds ?? 600))}
          validationStatus={idleErr.validationStatus}
          aria-invalid={idleErr['aria-invalid']}
        />
        {idleErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={idleErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.firstIdleTimeoutSeconds')}</FormControl.Label>
        <TextInput
          name="first_idle_timeout_seconds"
          type="number"
          min={60}
          block
          defaultValue={formVal(form, 'first_idle_timeout_seconds', String(template?.FirstIdleTimeoutSeconds ?? 300))}
          validationStatus={firstIdleErr.validationStatus}
          aria-invalid={firstIdleErr['aria-invalid']}
        />
        {firstIdleErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={firstIdleErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.fastIdleTimeoutSeconds')}</FormControl.Label>
        <TextInput
          name="fast_idle_timeout_seconds"
          type="number"
          min={0}
          block
          defaultValue={formVal(form, 'fast_idle_timeout_seconds', template ? String(template.FastIdleTimeoutSeconds) : '')}
          placeholder="60"
          validationStatus={fastIdleErr.validationStatus}
          aria-invalid={fastIdleErr['aria-invalid']}
        />
        <FormControl.Caption>{t('autoscaling.fastIdleTimeoutCaption')}</FormControl.Caption>
        {fastIdleErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={fastIdleErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxLifetimeSeconds')}</FormControl.Label>
        <TextInput
          name="max_lifetime_seconds"
          type="number"
          min={300}
          block
          defaultValue={formVal(form, 'max_lifetime_seconds', String(template?.MaxLifetimeSeconds ?? 21600))}
          validationStatus={lifetimeErr.validationStatus}
          aria-invalid={lifetimeErr['aria-invalid']}
        />
        {lifetimeErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={lifetimeErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.networkTier')}</FormControl.Label>
        <Select
          name="network_tier"
          block
          defaultValue={formVal(form, 'network_tier', template?.NetworkTier || 'STANDARD')}
          validationStatus={networkTierErr.validationStatus}
          aria-invalid={networkTierErr['aria-invalid']}
        >
          {networkTiers.map((tier) => (
            <Select.Option key={tier} value={tier}>
              {networkTierOptionLabel(tier, t)}
            </Select.Option>
          ))}
        </Select>
        <FormControl.Caption>{t('autoscaling.networkTierCaption')}</FormControl.Caption>
        {networkTierErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={networkTierErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl className={css.formFull}>
        <FormControl.Label>{t('autoscaling.runnerDownloadURL')}</FormControl.Label>
        <TextInput
          name="runner_download_url"
          block
          monospace
          defaultValue={formVal(form, 'runner_download_url', template?.RunnerDownloadURL ?? '')}
          autoComplete="off"
          validationStatus={dlErr.validationStatus}
          aria-invalid={dlErr['aria-invalid']}
        />
        {dlErr.err && (
          <FormControl.Validation variant="error">
            <Msg text={dlErr.err} />
          </FormControl.Validation>
        )}
      </FormControl>

      <FormControl>
        <Checkbox checked={spot} onChange={(e) => setSpot(e.target.checked)} />
        <FormControl.Label>{t('autoscaling.spotLabel')}</FormControl.Label>
        <FormControl.Caption>{t('autoscaling.spotCaption')}</FormControl.Caption>
      </FormControl>

      <FormControl>
        <Checkbox checked={externalIP} onChange={(e) => setExternalIP(e.target.checked)} />
        <FormControl.Label>{t('autoscaling.externalIPLabel')}</FormControl.Label>
        <FormControl.Caption>{t('autoscaling.externalIPCaption')}</FormControl.Caption>
      </FormControl>

      <div className={`${settingsCss.actions ?? ''} ${css.formFull ?? ''}`}>
        <SubmitButton variant="primary">{t('settingsForm.save')}</SubmitButton>
        <Button type="button" onClick={onCancel}>
          {t('form.cancel')}
        </Button>
      </div>
    </Form>
  )
}

function TemplatesSection({
  data,
  failed,
  adding,
  setAdding,
  editingID,
  setEditingID,
}: {
  data: Data
  failed: FailedTarget | null
  adding: boolean
  setAdding: (v: boolean) => void
  editingID: number | null
  setEditingID: (id: number | null) => void
}) {
  const t = useT()
  const { locale } = useLocale()
  const now = useNow(cooldownTickMs, data.Templates.some((tpl) => toDate(tpl.CooldownUntil) !== null))
  const addForm = failed?.kind === 'template' && failed.editID === null ? data.Form : null
  return (
    <section aria-labelledby="templates-title" className={settingsCss.section}>
      <Subhead
        level={2}
        id="templates-title"
        description={t('autoscaling.templatesDesc')}
        actions={
          <Button
            size="small"
            variant={data.Providers.length > 0 && data.Templates.length === 0 ? 'primary' : 'default'}
            leadingVisual={PlusIcon}
            disabled={data.Providers.length === 0}
            onClick={() => {
              setEditingID(null)
              setAdding(!adding)
            }}
          >
            {t('autoscaling.addTemplate')}
          </Button>
        }
      >
        {t('autoscaling.templatesTitle')}
      </Subhead>

      {adding && data.Providers.length > 0 && (
        <Box className={css.formBox}>
          <BoxHeader title={t('autoscaling.addTemplate')} level={3} />
          <BoxBody>
            <TemplateForm template={null} providers={data.Providers} form={addForm} onCancel={() => setAdding(false)} />
          </BoxBody>
        </Box>
      )}

      {data.Templates.length > 0 ? (
        <Box className={adding ? css.formBox : undefined}>
          {data.Templates.map((tpl) => {
            const editForm = failed?.kind === 'template' && failed.editID === tpl.ID ? data.Form : null
            const cooldownDate = toDate(tpl.CooldownUntil)
            const inCooldown = cooldownDate !== null && cooldownDate.getTime() > now
            return (
              <BoxRow key={tpl.ID} className={css.itemBody}>
                <div className={css.itemHead}>
                  <div className={css.itemTitle}>
                    <h3>{tpl.Name}</h3>
                    <Label>{tpl.Pool}</Label>
                    <Label variant={tpl.Spot ? 'accent' : 'secondary'}>
                      {t(tpl.Spot ? 'runnerType.spot' : 'autoscaling.onDemand')}
                    </Label>
                    <Label variant="secondary">
                      {tpl.ProviderName} · {providerKindLabel(tpl.ProviderKind, t)}
                    </Label>
                  </div>
                  <div className={css.itemOps}>
                    <div className={css.modeGroup} role="group" aria-label={t('autoscaling.modeGroupLabel', { name: tpl.Name })}>
                      {scaleModes.map((mode) => (
                        <Form
                          key={mode}
                          action={`/settings/autoscaling/templates/${tpl.ID}/mode`}
                          aria-label={t('autoscaling.switchModeLabel', { name: tpl.Name, mode: scaleModeLabel(mode, t) })}
                        >
                          <input type="hidden" name="scale_mode" value={mode} />
                          <SubmitButton
                            size="small"
                            variant={tpl.ScaleMode === mode ? 'primary' : 'default'}
                            aria-pressed={tpl.ScaleMode === mode}
                          >
                            {scaleModeLabel(mode, t)}
                          </SubmitButton>
                        </Form>
                      ))}
                    </div>
                    <Button
                      size="small"
                      leadingVisual={PencilIcon}
                      onClick={() => {
                        setAdding(false)
                        setEditingID(editingID === tpl.ID ? null : tpl.ID)
                      }}
                    >
                      {t('autoscaling.edit')}
                    </Button>
                    <ConfirmForm
                      action={`/settings/autoscaling/templates/${tpl.ID}/delete`}
                      button={t('autoscaling.delete')}
                      buttonProps={{ size: 'small' }}
                      title={t('autoscaling.deleteTemplateTitle', { name: tpl.Name })}
                      confirmLabel={t('autoscaling.deleteTemplateConfirm', { name: tpl.Name })}
                    >
                      {t('autoscaling.deleteTemplateBody', { name: tpl.Name })}
                    </ConfirmForm>
                  </div>
                </div>

                <dl className={css.facts}>
                  <div>
                    <dt>{t('autoscaling.platforms')}</dt>
                    <dd className="mono">{tpl.Platforms.join(', ') || '—'}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.executors')}</dt>
                    <dd>{tpl.Executors.join(', ') || '—'}</dd>
                  </div>
                  {tpl.NominalCapacity ? (
                    <>
                      <div>
                        <dt>{t('autoscaling.tierSpec')}</dt>
                        <dd className="num">
                          {t('autoscaling.tierSpecValue', {
                            cpu: tpl.CPU,
                            mem: formatGiB(tpl.MemoryGiB),
                            tier: `${tpl.CPU}C${formatGiB(tpl.MemoryGiB)}G`,
                            jobs: tpl.MaxJobs,
                          })}
                        </dd>
                      </div>
                      <div>
                        <dt>{t('autoscaling.schedulableMemory')}</dt>
                        <dd className="num">
                          {t('autoscaling.schedulableMemoryStrict', {
                            mem: formatGiB(
                              tpl.SchedulableMemoryGiB ?? estimatedSchedulableMemoryGiB(tpl.MemoryGiB, tpl.NominalCapacity, tpl.MaxJobs),
                            ),
                          })}
                        </dd>
                      </div>
                    </>
                  ) : (
                    <>
                      <div>
                        <dt>{t('autoscaling.spec')}</dt>
                        <dd className="num">
                          {t('autoscaling.specValue', { cpu: tpl.CPU, mem: formatGiB(tpl.MemoryGiB), jobs: tpl.MaxJobs })}
                        </dd>
                      </div>
                      <div>
                        <dt>{t('autoscaling.schedulableMemory')}</dt>
                        <dd className="num">{t('autoscaling.schedulableMemoryExact', { mem: formatGiB(tpl.MemoryGiB) })}</dd>
                      </div>
                    </>
                  )}
                  <div>
                    <dt>{t('autoscaling.machineType')}</dt>
                    <dd className="mono">{tpl.MachineType}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.disk')}</dt>
                    <dd className="mono">{t('autoscaling.diskValue', { size: tpl.DiskSizeGB, type: tpl.DiskType })}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.cacheDisk')}</dt>
                    <dd className={tpl.CacheDiskEnabled ? 'mono' : settingsCss.muted}>
                      {tpl.CacheDiskEnabled
                        ? tpl.CacheDiskType
                          ? t('autoscaling.cacheDiskValue', { size: tpl.CacheDiskSizeGB, type: tpl.CacheDiskType })
                          : t('autoscaling.cacheDiskValueInherit', { size: tpl.CacheDiskSizeGB, type: tpl.DiskType })
                        : t('autoscaling.cacheDiskDisabled')}
                    </dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.zones')}</dt>
                    <dd className="mono">{tpl.Zones.join(', ') || '—'}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.hourlyCostUSD')}</dt>
                    <dd className="num">{t('autoscaling.hourlyRate', { cost: tpl.HourlyCostUSD.toFixed(4) })}</dd>
                  </div>
                  {tpl.OSLicensePerVCPUHourlyUSD > 0 && (
                    <div>
                      <dt>{t('autoscaling.osLicenseCost')}</dt>
                      <dd className="num">{t('autoscaling.osLicenseRate', { cost: tpl.OSLicensePerVCPUHourlyUSD.toFixed(4) })}</dd>
                    </div>
                  )}
                  {tpl.DiskGBMonthlyUSD > 0 && (
                    <div>
                      <dt>{t('autoscaling.diskMonthlyCost')}</dt>
                      <dd className="num">{t('autoscaling.diskMonthlyRate', { cost: tpl.DiskGBMonthlyUSD.toFixed(4) })}</dd>
                    </div>
                  )}
                  {tpl.EphemeralIPHourlyUSD > 0 && (
                    <div>
                      <dt>{t('autoscaling.ephemeralIPCost')}</dt>
                      <dd className="num">{t('autoscaling.hourlyRate', { cost: tpl.EphemeralIPHourlyUSD.toFixed(4) })}</dd>
                    </div>
                  )}
                  <div>
                    <dt>{t('autoscaling.minBillingSeconds')}</dt>
                    <dd className="num">{tpl.MinBillingSeconds}s</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.maxInstances')}</dt>
                    <dd className="num">{tpl.MaxInstances}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.priority')}</dt>
                    <dd className="num">{tpl.Priority}</dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.timeouts')}</dt>
                    <dd className="num">
                      {t('autoscaling.timeoutsValue', {
                        grace: tpl.QueueGraceSeconds,
                        idle: tpl.IdleTimeoutSeconds,
                        firstIdle: tpl.FirstIdleTimeoutSeconds,
                        lifetime: tpl.MaxLifetimeSeconds,
                      })}
                    </dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.fastIdleTimeout')}</dt>
                    <dd className={tpl.FastIdleTimeoutSeconds > 0 ? 'num' : settingsCss.muted}>
                      {tpl.FastIdleTimeoutSeconds > 0 ? `${tpl.FastIdleTimeoutSeconds}s` : t('autoscaling.fastIdleDisabled')}
                    </dd>
                  </div>
                  <div>
                    <dt>{t('autoscaling.networkTier')}</dt>
                    <dd className="mono">{tpl.NetworkTier || '—'}</dd>
                  </div>
                </dl>

                {inCooldown && <p className={css.warn}>{t('autoscaling.cooldownUntil', { until: clock(tpl.CooldownUntil, locale) })}</p>}
                {tpl.LastError && <p className={css.err}>{tpl.LastError}</p>}

                {editingID === tpl.ID && (
                  <div className={css.formInline}>
                    <TemplateForm template={tpl} providers={data.Providers} form={editForm} onCancel={() => setEditingID(null)} />
                  </div>
                )}
              </BoxRow>
            )
          })}
        </Box>
      ) : (
        !adding && (
          <Box>
            <EmptyState icon={ServerIcon} title={t('autoscaling.templatesEmptyTitle')}>
              {t(data.Providers.length === 0 ? 'autoscaling.templatesNeedProvider' : 'autoscaling.templatesEmptyText')}
            </EmptyState>
          </Box>
        )
      )}
    </section>
  )
}

function InstancesSection({ instances }: { instances: readonly CloudInstance[] }) {
  const t = useT()
  return (
    <section aria-labelledby="instances-title" className={settingsCss.section}>
      <Subhead level={2} id="instances-title" description={t('autoscaling.instancesDesc')}>
        {t('autoscaling.instancesTitle')} {instances.length > 0 && <CounterLabel>{instances.length}</CounterLabel>}
      </Subhead>
      <Box>
        {instances.length > 0 ? (
          <div className={table.scroll} role="region" aria-labelledby="instances-title" tabIndex={0}>
            <table className={table.table} aria-labelledby="instances-title">
              <thead>
                <tr>
                  <th scope="col">{t('autoscaling.colInstance')}</th>
                  <th scope="col">{t('autoscaling.colTemplate')}</th>
                  <th scope="col">{t('autoscaling.colZone')}</th>
                  <th scope="col">{t('autoscaling.colCacheDisk')}</th>
                  <th scope="col">{t('autoscaling.colState')}</th>
                  <th scope="col">{t('autoscaling.colTrigger')}</th>
                  <th scope="col">{t('autoscaling.colJobs')}</th>
                  <th scope="col">{t('autoscaling.colUptime')}</th>
                  <th scope="col">
                    <span className="visually-hidden">{t('autoscaling.colActions')}</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {instances.map((inst) => (
                  <tr key={inst.ID}>
                    <td data-label={t('autoscaling.colInstance')} className={table.mono}>
                      {inst.Name}
                    </td>
                    <td data-label={t('autoscaling.colTemplate')}>
                      <div className={css.cellStack}>
                        <span>{inst.TemplateName}</span>
                        <span className={settingsCss.muted}>
                          {inst.ProviderName} · {providerKindLabel(inst.ProviderKind, t)}
                        </span>
                      </div>
                    </td>
                    <td data-label={t('autoscaling.colZone')} className={table.mono}>
                      {inst.Zone || '—'}
                    </td>
                    <td data-label={t('autoscaling.colCacheDisk')} className={table.mono}>
                      {inst.CacheDiskName || '—'}
                    </td>
                    <td data-label={t('autoscaling.colState')}>
                      <div className={css.cellStack}>
                        <span className={css.labels}>
                          <Label variant={elasticStateVariant(inst.State)}>{elasticStateText(inst.State, t)}</Label>
                          {inst.Spot && <Label variant="accent">{t('runnerType.spot')}</Label>}
                        </span>
                        {inst.TerminationReason && <span className={settingsCss.muted}>{terminationReasonText(inst.TerminationReason, t)}</span>}
                        {inst.LastError && <span className={table.err}>{inst.LastError}</span>}
                      </div>
                    </td>
                    <td data-label={t('autoscaling.colTrigger')}>{inst.TriggerReason || '—'}</td>
                    <td data-label={t('autoscaling.colJobs')} className="num">
                      {inst.JobsExecuted}
                    </td>
                    <td data-label={t('autoscaling.colUptime')} className={table.nowrap}>
                      <Ago t={inst.BootedAt || inst.CreatedAt} />
                    </td>
                    <td>
                      {(inst.State === 'booting' || inst.State === 'online') && (
                        <ConfirmForm
                          action={`/settings/autoscaling/instances/${inst.ID}/terminate`}
                          button={t('autoscaling.terminate')}
                          buttonProps={{ size: 'small' }}
                          title={t('autoscaling.terminateTitle', { name: inst.Name })}
                          confirmLabel={t('autoscaling.terminateConfirm', { name: inst.Name })}
                        >
                          {t('autoscaling.terminateBody', { name: inst.Name })}
                        </ConfirmForm>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <BoxRow className={css.empty}>{t('autoscaling.instancesEmpty')}</BoxRow>
        )}
      </Box>
    </section>
  )
}

function CacheDisksSection({ disks }: { disks: readonly CloudCacheDisk[] }) {
  const t = useT()
  const { locale } = useLocale()
  const now = useNow(cooldownTickMs, disks.some((d) => toDate(d.CooldownUntil) !== null))
  return (
    <section aria-labelledby="cache-disks-title" className={settingsCss.section}>
      <Subhead level={2} id="cache-disks-title" description={t('autoscaling.cacheDisksDesc')}>
        {t('autoscaling.cacheDisksTitle')} {disks.length > 0 && <CounterLabel>{disks.length}</CounterLabel>}
      </Subhead>
      <Box>
        {disks.length > 0 ? (
          <div className={table.scroll} role="region" aria-labelledby="cache-disks-title" tabIndex={0}>
            <table className={table.table} aria-labelledby="cache-disks-title">
              <thead>
                <tr>
                  <th scope="col">{t('autoscaling.colCacheDisk')}</th>
                  <th scope="col">{t('autoscaling.colTemplate')}</th>
                  <th scope="col">{t('autoscaling.colZone')}</th>
                  <th scope="col">{t('autoscaling.colDiskSpec')}</th>
                  <th scope="col">{t('autoscaling.colState')}</th>
                  <th scope="col">{t('autoscaling.colAttachedInstance')}</th>
                  <th scope="col">{t('autoscaling.colBootFailures')}</th>
                  <th scope="col">{t('autoscaling.colLastUsed')}</th>
                  <th scope="col">{t('autoscaling.colLastError')}</th>
                  <th scope="col">
                    <span className="visually-hidden">{t('autoscaling.colActions')}</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {disks.map((disk) => {
                  const cooldownDate = toDate(disk.CooldownUntil)
                  const inCooldown = cooldownDate !== null && cooldownDate.getTime() > now
                  const diskSpec = disk.DiskType
                    ? t('autoscaling.cacheDiskValue', { size: disk.SizeGB, type: disk.DiskType })
                    : t('autoscaling.cacheDiskSizeOnly', { size: disk.SizeGB })
                  return (
                    <tr key={disk.ID}>
                      <td data-label={t('autoscaling.colCacheDisk')} className={table.mono}>
                        {disk.Name}
                      </td>
                      <td data-label={t('autoscaling.colTemplate')}>
                        <div className={css.cellStack}>
                          <span>{disk.TemplateName || '—'}</span>
                          {disk.ProviderName && (
                            <span className={settingsCss.muted}>
                              {disk.ProviderName} · {providerKindLabel(disk.ProviderKind, t)}
                            </span>
                          )}
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colZone')} className={table.mono}>
                        {disk.Zone || '—'}
                      </td>
                      <td data-label={t('autoscaling.colDiskSpec')} className={table.mono}>
                        {diskSpec}
                      </td>
                      <td data-label={t('autoscaling.colState')}>
                        <div className={css.cellStack}>
                          <span className={css.labels}>
                            <Label variant={cacheDiskStateVariant(disk.State)}>{cacheDiskStateText(disk.State, t)}</Label>
                          </span>
                          {inCooldown && (
                            <span className={css.warn}>{t('autoscaling.cooldownUntil', { until: clock(disk.CooldownUntil, locale) })}</span>
                          )}
                        </div>
                      </td>
                      <td data-label={t('autoscaling.colAttachedInstance')} className={table.mono}>
                        {disk.AttachedInstanceName || '—'}
                      </td>
                      <td data-label={t('autoscaling.colBootFailures')} className="num">
                        {disk.BootFailures}
                      </td>
                      <td data-label={t('autoscaling.colLastUsed')} className={table.nowrap}>
                        <Ago t={disk.LastUsedAt} fallback="—" />
                      </td>
                      <td data-label={t('autoscaling.colLastError')} className={disk.LastError ? table.err : undefined}>
                        {disk.LastError || '—'}
                      </td>
                      <td>
                        {disk.State === 'idle' ? (
                          <ConfirmForm
                            action="/settings/autoscaling/disks/delete"
                            fields={{ name: disk.Name }}
                            button={t('autoscaling.delete')}
                            buttonProps={{ size: 'small' }}
                            title={t('autoscaling.deleteCacheDiskTitle', { name: disk.Name })}
                            confirmLabel={t('autoscaling.deleteCacheDiskConfirm', { name: disk.Name })}
                          >
                            {t('autoscaling.deleteCacheDiskBody', { name: disk.Name })}
                          </ConfirmForm>
                        ) : disk.State === 'attached' || disk.State === 'creating' ? (
                          <span className={settingsCss.muted}>{t('autoscaling.deleteCacheDiskTerminateFirst')}</span>
                        ) : null}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        ) : (
          <BoxRow className={css.empty}>{t('autoscaling.cacheDisksEmpty')}</BoxRow>
        )}
      </Box>
    </section>
  )
}

function UsageSection({ usage }: { usage: Data['MonthlyUsage'] }) {
  const t = useT()
  return (
    <section aria-labelledby="usage-title" className={settingsCss.section}>
      <Subhead level={2} id="usage-title" description={t('autoscaling.usageDesc')}>
        {t('autoscaling.usageTitle')}
      </Subhead>
      <Box>
        {usage.length > 0 ? (
          <div className={table.scroll} role="region" aria-labelledby="usage-title" tabIndex={0}>
            <table className={table.table} aria-labelledby="usage-title">
              <thead>
                <tr>
                  <th scope="col">{t('autoscaling.colMonth')}</th>
                  <th scope="col">{t('autoscaling.colProvider')}</th>
                  <th scope="col">{t('autoscaling.colTemplate')}</th>
                  <th scope="col">{t('autoscaling.colLaunches')}</th>
                  <th scope="col">{t('autoscaling.colFailures')}</th>
                  <th scope="col">{t('autoscaling.colPreemptions')}</th>
                  <th scope="col">{t('autoscaling.colJobs')}</th>
                  <th scope="col">{t('autoscaling.colRuntime')}</th>
                  <th scope="col">{t('autoscaling.colExecEfficiency')}</th>
                  <th scope="col">{t('autoscaling.colComputeCost')}</th>
                  <th scope="col">{t('autoscaling.colLicenseCost')}</th>
                  <th scope="col">{t('autoscaling.colDiskCost')}</th>
                  <th scope="col">{t('autoscaling.colIPCost')}</th>
                  <th scope="col">{t('autoscaling.colCost')}</th>
                </tr>
              </thead>
              <tbody>
                {usage.map((u, idx) => (
                  <tr key={`${u.Month}-${u.ProviderName}-${u.TemplateName}-${u.Spot ? 's' : 'o'}-${idx}`}>
                    <td data-label={t('autoscaling.colMonth')} className={table.mono}>
                      {u.Month}
                    </td>
                    <td data-label={t('autoscaling.colProvider')}>
                      {u.ProviderName} · {providerKindLabel(u.ProviderKind, t)}
                    </td>
                    <td data-label={t('autoscaling.colTemplate')}>
                      <span className={css.labels}>
                        <span>{u.TemplateName}</span>
                        <Label variant={u.Spot ? 'accent' : 'secondary'}>
                          {t(u.Spot ? 'runnerType.spot' : 'autoscaling.onDemand')}
                        </Label>
                      </span>
                    </td>
                    <td data-label={t('autoscaling.colLaunches')} className="num">
                      {u.Launches}
                    </td>
                    <td data-label={t('autoscaling.colFailures')} className="num">
                      {u.Failures}
                    </td>
                    <td data-label={t('autoscaling.colPreemptions')} className="num">
                      {u.Preemptions}
                    </td>
                    <td data-label={t('autoscaling.colJobs')} className="num">
                      {u.JobsExecuted}
                    </td>
                    <td data-label={t('autoscaling.colRuntime')} className="num">
                      {formatRuntime(u.RuntimeSeconds, t)}
                    </td>
                    <td data-label={t('autoscaling.colExecEfficiency')} className="num">
                      {formatEfficiency(u.ExecSeconds, u.RuntimeSeconds)}
                    </td>
                    <td data-label={t('autoscaling.colComputeCost')} className="num">
                      {formatUSD(u.ComputeCostUSD)}
                    </td>
                    <td data-label={t('autoscaling.colLicenseCost')} className="num">
                      {formatUSD(u.LicenseCostUSD)}
                    </td>
                    <td data-label={t('autoscaling.colDiskCost')} className="num">
                      {formatUSD(u.DiskCostUSD)}
                    </td>
                    <td data-label={t('autoscaling.colIPCost')} className="num">
                      {formatUSD(u.IPCostUSD)}
                    </td>
                    <td data-label={t('autoscaling.colCost')} className="num">
                      {formatUSD(u.EstimatedCostUSD)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <BoxRow className={css.empty}>{t('autoscaling.usageEmpty')}</BoxRow>
        )}
      </Box>
    </section>
  )
}

function SettingsAutoscaling({ data }: PageProps<Data>) {
  const t = useT()
  const failed = detectFailedForm(data.Form)
  const [addingProvider, setAddingProvider] = useState(() => failed?.kind === 'provider' && failed.editID === null)
  const [editingProviderID, setEditingProviderID] = useState<number | null>(() => (failed?.kind === 'provider' ? failed.editID : null))
  const [addingTemplate, setAddingTemplate] = useState(() => failed?.kind === 'template' && failed.editID === null)
  const [editingTemplateID, setEditingTemplateID] = useState<number | null>(() => (failed?.kind === 'template' ? failed.editID : null))

  const formOpen = addingProvider || editingProviderID !== null || addingTemplate || editingTemplateID !== null
  const hasActiveCacheDisks = data.CacheDisks.some((d) => d.State === 'creating' || d.State === 'attached' || d.State === 'deleting')
  useLive(
    (data.Instances.length > 0 ||
      data.CurrentMonth.ActiveInstances > 0 ||
      data.CurrentMonth.BootingInstances > 0 ||
      hasActiveCacheDisks) &&
      !formOpen,
  )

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

        <AutoscalingFormAlert form={data.Form} />

        <GlobalControlSection data={data} />

        <ProvidersSection
          data={data}
          failed={failed}
          adding={addingProvider}
          setAdding={setAddingProvider}
          editingID={editingProviderID}
          setEditingID={setEditingProviderID}
        />

        <TemplatesSection
          data={data}
          failed={failed}
          adding={addingTemplate}
          setAdding={setAddingTemplate}
          editingID={editingTemplateID}
          setEditingID={setEditingTemplateID}
        />

        <InstancesSection instances={data.Instances} />

        <CacheDisksSection disks={data.CacheDisks} />

        <UsageSection usage={data.MonthlyUsage} />
      </div>
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsAutoscaling)
