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
import { Ago } from '../components/Time'
import { Trans, useT } from '../i18n/locale'
import { isMsgKey } from '../i18n/messages'
import { formStateSchema, list } from '../lib/envelope'
import { FormAlert, settingsCss, settingsTags } from './settings/common'
import table from './settings_people.module.css'
import css from './settings_autoscaling.module.css'

const providerViewSchema = z.object({
  ID: z.number(),
  Name: z.string(),
  Kind: z.string(),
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
  MaxJobs: z.number(),
  Spot: z.boolean(),
  HourlyCostUSD: z.number(),
  Priority: z.number(),
  MaxInstances: z.number(),
  QueueGraceSeconds: z.number(),
  IdleTimeoutSeconds: z.number(),
  FirstIdleTimeoutSeconds: z.number(),
  MaxLifetimeSeconds: z.number(),
  MachineType: z.string(),
  Image: z.string(),
  DiskSizeGB: z.number(),
  DiskType: z.string(),
  Zones: list(z.string()),
  ExternalIP: z.boolean(),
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
  EstimatedCostUSD: z.number(),
})

const monthSummarySchema = z.object({
  Month: z.string(),
  ActiveInstances: z.number(),
  BootingInstances: z.number(),
  Launches: z.number(),
  Preemptions: z.number(),
  RuntimeSeconds: z.number(),
  EstimatedCostUSD: z.number(),
})

const schema = z.object({
  Section: z.string().optional().default('autoscaling'),
  Configured: z.boolean(),
  GlobalEnabled: z.boolean(),
  SupportedKinds: list(z.string()),
  Providers: list(providerViewSchema),
  Templates: list(templateViewSchema),
  Instances: list(instanceViewSchema),
  MonthlyUsage: list(usageViewSchema),
  CurrentMonth: monthSummarySchema,
  Form: formStateSchema.optional().default(null),
})
type Data = z.infer<typeof schema>

const scaleModes = ['off', 'missing_only', 'auto'] as const

function providerKindLabel(kind: string, t: TFn): string {
  const key = `cloudKind.${kind}`
  return isMsgKey(key) ? t(key) : kind.toUpperCase()
}

function scaleModeLabel(mode: string, t: TFn): string {
  const key = `scaleMode.${mode}`
  return isMsgKey(key) ? t(key) : mode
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

function formatRuntime(seconds: number, t: TFn): string {
  const s = Math.max(0, Math.round(seconds))
  if (s < 60) return t('duration.seconds', { s })
  if (s < 3600) return t('duration.minutes', { m: Math.floor(s / 60), s: s % 60 })
  return t('duration.hours', { h: Math.floor(s / 3600), m: Math.floor((s % 3600) / 60) })
}

function formatUSD(amount: number): string {
  return `$${amount.toFixed(2)}`
}

function GlobalControlSection({ data }: { data: Data }) {
  const t = useT()
  const m = data.CurrentMonth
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
          <SubmitButton variant={data.GlobalEnabled ? 'default' : 'primary'} disabled={!data.Configured}>
            {t(data.GlobalEnabled ? 'autoscaling.disableGlobal' : 'autoscaling.enableGlobal')}
          </SubmitButton>
        </Form>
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
            <span className={css.kpiLabel}>{t('autoscaling.kpiCost', { month: m.Month })}</span>
            <span className={css.kpiValue}>{formatUSD(m.EstimatedCostUSD)}</span>
          </div>
        </div>
      </BoxRow>
    </Box>
  )
}

function ProviderForm({
  provider,
  supportedKinds,
  onCancel,
}: {
  provider: CloudProvider | null
  supportedKinds: readonly string[]
  onCancel: () => void
}) {
  const t = useT()
  const [enabled, setEnabled] = useState(provider ? provider.Enabled : true)
  const kinds = supportedKinds.length > 0 ? supportedKinds : ['gcp']
  const editing = provider !== null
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
        <TextInput name="name" block defaultValue={provider?.Name ?? ''} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.providerKind')}</FormControl.Label>
        <Select name="kind" block defaultValue={provider?.Kind ?? kinds[0] ?? 'gcp'}>
          {kinds.map((k) => (
            <Select.Option key={k} value={k}>
              {providerKindLabel(k, t)}
            </Select.Option>
          ))}
        </Select>
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.projectID')}</FormControl.Label>
        <TextInput name="project_id" block monospace defaultValue={provider?.ProjectID ?? ''} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxInstances')}</FormControl.Label>
        <TextInput name="max_instances" type="number" min={1} block defaultValue={String(provider?.MaxInstances ?? 8)} />
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.clusterTag')}</FormControl.Label>
        <TextInput
          name="cluster_tag"
          block
          monospace
          defaultValue={provider?.ClusterTag ?? ''}
          placeholder={t('autoscaling.clusterTagPlaceholder')}
          autoComplete="off"
        />
        <FormControl.Caption>{t('autoscaling.clusterTagCaption')}</FormControl.Caption>
      </FormControl>

      <FormControl>
        <FormControl.Label>{t('autoscaling.network')}</FormControl.Label>
        <TextInput name="network" block monospace defaultValue={provider?.Network ?? ''} autoComplete="off" />
      </FormControl>

      <FormControl className={css.formFull}>
        <FormControl.Label>{t('autoscaling.subnetwork')}</FormControl.Label>
        <TextInput name="subnetwork" block monospace defaultValue={provider?.Subnetwork ?? ''} autoComplete="off" />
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
          className={settingsCss.mono}
          resize="vertical"
          spellCheck={false}
          autoCapitalize="off"
        />
        <FormControl.Caption>
          {editing ? t('autoscaling.credentialsRotateCaption') : t('autoscaling.credentialsNewCaption')}
        </FormControl.Caption>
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
  adding,
  setAdding,
  editingID,
  setEditingID,
}: {
  data: Data
  adding: boolean
  setAdding: (v: boolean) => void
  editingID: number | null
  setEditingID: (id: number | null) => void
}) {
  const t = useT()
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
            <ProviderForm provider={null} supportedKinds={data.SupportedKinds} onCancel={() => setAdding(false)} />
          </BoxBody>
        </Box>
      )}

      {data.Providers.length > 0 ? (
        <Box className={adding ? css.formBox : undefined}>
          {data.Providers.map((p) => (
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
                    {p.HasCredentials ? (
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
                  <ProviderForm provider={p} supportedKinds={data.SupportedKinds} onCancel={() => setEditingID(null)} />
                </div>
              )}
            </BoxRow>
          ))}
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
  onCancel,
}: {
  template: CloudTemplate | null
  providers: readonly CloudProvider[]
  onCancel: () => void
}) {
  const t = useT()
  const [spot, setSpot] = useState(template ? template.Spot : true)
  const [externalIP, setExternalIP] = useState(template ? template.ExternalIP : true)
  const editing = template !== null
  const defaultProviderID = template ? String(template.ProviderID) : String(providers[0]?.ID ?? '')
  return (
    <Form
      action="/settings/autoscaling/templates"
      className={css.formGrid}
      aria-label={editing ? t('autoscaling.editTemplateForm', { name: template.Name }) : t('autoscaling.addTemplateForm')}
    >
      <input type="hidden" name="id" value={editing ? String(template.ID) : ''} />
      <input type="hidden" name="spot" value={spot ? 'true' : 'false'} />
      <input type="hidden" name="external_ip" value={externalIP ? 'true' : 'false'} />

      <FormControl required>
        <FormControl.Label>{t('autoscaling.templateName')}</FormControl.Label>
        <TextInput name="name" block defaultValue={template?.Name ?? ''} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.provider')}</FormControl.Label>
        <Select name="provider_id" block defaultValue={defaultProviderID}>
          {providers.map((p) => (
            <Select.Option key={p.ID} value={String(p.ID)}>
              {p.Name} ({providerKindLabel(p.Kind, t)})
            </Select.Option>
          ))}
        </Select>
      </FormControl>

      <FormControl required>
        <FormControl.Label>pool</FormControl.Label>
        <TextInput name="pool" block monospace defaultValue={template?.Pool ?? 'default'} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.scaleMode')}</FormControl.Label>
        <Select name="scale_mode" block defaultValue={template?.ScaleMode ?? 'auto'}>
          {scaleModes.map((m) => (
            <Select.Option key={m} value={m}>
              {scaleModeLabel(m, t)}
            </Select.Option>
          ))}
        </Select>
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.platforms')}</FormControl.Label>
        <TextInput
          name="platforms"
          block
          monospace
          defaultValue={template ? template.Platforms.join(', ') : 'linux/amd64'}
          autoComplete="off"
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.executors')}</FormControl.Label>
        <TextInput
          name="executors"
          block
          monospace
          defaultValue={template ? template.Executors.join(', ') : 'host, oci'}
          autoComplete="off"
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.cpu')}</FormControl.Label>
        <TextInput name="cpu" type="number" step="0.5" min={1} block defaultValue={String(template?.CPU ?? 4)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.memoryGiB')}</FormControl.Label>
        <TextInput name="memory_gib" type="number" step="0.5" min={1} block defaultValue={String(template?.MemoryGiB ?? 16)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxJobs')}</FormControl.Label>
        <TextInput name="max_jobs" type="number" min={1} block defaultValue={String(template?.MaxJobs ?? 2)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxInstances')}</FormControl.Label>
        <TextInput name="max_instances" type="number" min={1} block defaultValue={String(template?.MaxInstances ?? 4)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.hourlyCostUSD')}</FormControl.Label>
        <TextInput name="hourly_cost_usd" type="number" step="0.0001" min={0} block defaultValue={String(template?.HourlyCostUSD ?? 0.05)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.priority')}</FormControl.Label>
        <TextInput name="priority" type="number" block defaultValue={String(template?.Priority ?? 100)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.machineType')}</FormControl.Label>
        <TextInput
          name="machine_type"
          block
          monospace
          defaultValue={template?.MachineType ?? ''}
          placeholder={t('autoscaling.machineTypePlaceholder')}
          autoComplete="off"
        />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.zones')}</FormControl.Label>
        <TextInput
          name="zones"
          block
          monospace
          defaultValue={template ? template.Zones.join(', ') : ''}
          placeholder={t('autoscaling.zonesPlaceholder')}
          autoComplete="off"
        />
        <FormControl.Caption>{t('autoscaling.csvHint')}</FormControl.Caption>
      </FormControl>

      <FormControl className={css.formFull} required>
        <FormControl.Label>{t('autoscaling.image')}</FormControl.Label>
        <TextInput name="image" block monospace defaultValue={template?.Image ?? ''} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.diskSizeGB')}</FormControl.Label>
        <TextInput name="disk_size_gb" type="number" min={10} block defaultValue={String(template?.DiskSizeGB ?? 50)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.diskType')}</FormControl.Label>
        <TextInput name="disk_type" block monospace defaultValue={template?.DiskType ?? 'pd-balanced'} autoComplete="off" />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.queueGraceSeconds')}</FormControl.Label>
        <TextInput name="queue_grace_seconds" type="number" min={0} block defaultValue={String(template?.QueueGraceSeconds ?? 60)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.idleTimeoutSeconds')}</FormControl.Label>
        <TextInput name="idle_timeout_seconds" type="number" min={60} block defaultValue={String(template?.IdleTimeoutSeconds ?? 600)} />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.firstIdleTimeoutSeconds')}</FormControl.Label>
        <TextInput
          name="first_idle_timeout_seconds"
          type="number"
          min={60}
          block
          defaultValue={String(template?.FirstIdleTimeoutSeconds ?? 300)}
        />
      </FormControl>

      <FormControl required>
        <FormControl.Label>{t('autoscaling.maxLifetimeSeconds')}</FormControl.Label>
        <TextInput
          name="max_lifetime_seconds"
          type="number"
          min={300}
          block
          defaultValue={String(template?.MaxLifetimeSeconds ?? 21600)}
        />
      </FormControl>

      <FormControl className={css.formFull}>
        <FormControl.Label>{t('autoscaling.runnerDownloadURL')}</FormControl.Label>
        <TextInput name="runner_download_url" block monospace defaultValue={template?.RunnerDownloadURL ?? ''} autoComplete="off" />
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
  adding,
  setAdding,
  editingID,
  setEditingID,
}: {
  data: Data
  adding: boolean
  setAdding: (v: boolean) => void
  editingID: number | null
  setEditingID: (id: number | null) => void
}) {
  const t = useT()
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
            <TemplateForm template={null} providers={data.Providers} onCancel={() => setAdding(false)} />
          </BoxBody>
        </Box>
      )}

      {data.Templates.length > 0 ? (
        <Box className={adding ? css.formBox : undefined}>
          {data.Templates.map((tpl) => (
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
                <div>
                  <dt>{t('autoscaling.spec')}</dt>
                  <dd className="num">
                    {t('autoscaling.specValue', { cpu: tpl.CPU, mem: tpl.MemoryGiB, jobs: tpl.MaxJobs })}
                  </dd>
                </div>
                <div>
                  <dt>{t('autoscaling.machineType')}</dt>
                  <dd className="mono">{tpl.MachineType}</dd>
                </div>
                <div>
                  <dt>{t('autoscaling.disk')}</dt>
                  <dd className="mono">{t('autoscaling.diskValue', { size: tpl.DiskSizeGB, type: tpl.DiskType })}</dd>
                </div>
                <div>
                  <dt>{t('autoscaling.zones')}</dt>
                  <dd className="mono">{tpl.Zones.join(', ') || '—'}</dd>
                </div>
                <div>
                  <dt>{t('autoscaling.hourlyCostUSD')}</dt>
                  <dd className="num">{t('autoscaling.hourlyRate', { cost: tpl.HourlyCostUSD.toFixed(4) })}</dd>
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
              </dl>

              {tpl.CooldownUntil && (
                <p className={css.warn}>
                  <Trans id="autoscaling.cooldownUntil" tags={{ ago: () => <Ago t={tpl.CooldownUntil} /> }} />
                </p>
              )}
              {tpl.LastError && <p className={css.err}>{tpl.LastError}</p>}

              {editingID === tpl.ID && (
                <div className={css.formInline}>
                  <TemplateForm template={tpl} providers={data.Providers} onCancel={() => setEditingID(null)} />
                </div>
              )}
            </BoxRow>
          ))}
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
                      {inst.Zone}
                    </td>
                    <td data-label={t('autoscaling.colState')}>
                      <div className={css.cellStack}>
                        <span className={css.labels}>
                          <Label variant={elasticStateVariant(inst.State)}>{elasticStateText(inst.State, t)}</Label>
                          {inst.Spot && <Label variant="accent">{t('runnerType.spot')}</Label>}
                        </span>
                        {inst.TerminationReason && <span className={settingsCss.muted}>{inst.TerminationReason}</span>}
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
                      {inst.State !== 'deleting' && inst.State !== 'terminated' && inst.State !== 'failed' && (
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
  const [addingProvider, setAddingProvider] = useState(false)
  const [editingProviderID, setEditingProviderID] = useState<number | null>(null)
  const [addingTemplate, setAddingTemplate] = useState(false)
  const [editingTemplateID, setEditingTemplateID] = useState<number | null>(null)

  const formOpen = addingProvider || editingProviderID !== null || addingTemplate || editingTemplateID !== null
  useLive((data.Instances.length > 0 || data.CurrentMonth.ActiveInstances > 0 || data.CurrentMonth.BootingInstances > 0) && !formOpen)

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

        <FormAlert form={data.Form} />

        <GlobalControlSection data={data} />

        <ProvidersSection
          data={data}
          adding={addingProvider}
          setAdding={setAddingProvider}
          editingID={editingProviderID}
          setEditingID={setEditingProviderID}
        />

        <TemplatesSection
          data={data}
          adding={addingTemplate}
          setAdding={setAddingTemplate}
          editingID={editingTemplateID}
          setEditingID={setEditingTemplateID}
        />

        <InstancesSection instances={data.Instances} />

        <UsageSection usage={data.MonthlyUsage} />
      </div>
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsAutoscaling)
