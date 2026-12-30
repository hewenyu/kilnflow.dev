import { Button, Checkbox, Dialog, FormControl, Select, TextInput } from '@primer/react'
import { useState } from 'react'
import { useRefreshLock } from '../../app/live'
import { Form, SubmitButton } from '../../components/Form'
import { Msg, useT } from '../../i18n/locale'
import type { FormState } from '../../lib/envelope'
import { AutoscalingFormAlert } from './FormAlert'
import { providerKindLabel, scaleModeLabel } from './format'
import {
  estimatedSchedulableMemoryGiB,
  fieldErrProps,
  formBool,
  formVal,
  formatGiB,
  scaleModes,
  type CloudProvider,
  type CloudTemplate,
} from './schema'
import { TemplateFormAdvanced } from './TemplateFormAdvanced'
import dlg from './dialogs.module.css'

export function TemplateFormDialog({
  template,
  providers,
  preferredProviderID,
  form,
  onClose,
}: {
  template: CloudTemplate | null
  providers: readonly CloudProvider[]
  preferredProviderID: number | null
  form: FormState
  onClose: () => void
}) {
  const t = useT()
  useRefreshLock(true)

  const [spot, setSpot] = useState(() => formBool(form, 'spot', template ? template.Spot : true))
  const [externalIP, setExternalIP] = useState(() => formBool(form, 'external_ip', template ? template.ExternalIP : true))
  const [memoryGiB, setMemoryGiB] = useState(() => formVal(form, 'memory_gib', String(template?.MemoryGiB ?? 16)))
  const [maxJobs, setMaxJobs] = useState(() => formVal(form, 'max_jobs', String(template?.MaxJobs ?? 2)))
  const [nominalCapacity, setNominalCapacity] = useState(() =>
    formBool(form, 'nominal_capacity', template ? template.NominalCapacity : false),
  )
  const [cacheDiskEnabled, setCacheDiskEnabled] = useState(() =>
    formBool(form, 'cache_disk_enabled', template ? template.CacheDiskEnabled : false),
  )
  const [cacheDiskSizeGB, setCacheDiskSizeGB] = useState(() =>
    formVal(form, 'cache_disk_size_gb', template && template.CacheDiskSizeGB > 0 ? String(template.CacheDiskSizeGB) : '60'),
  )
  const [cacheDiskType, setCacheDiskType] = useState(() => formVal(form, 'cache_disk_type', template?.CacheDiskType ?? ''))

  const editing = template !== null
  const maxJobsNum = Number(maxJobs)
  const isExclusive = maxJobsNum === 1
  const nominalEffective = nominalCapacity && isExclusive
  const previewSchedGiB = estimatedSchedulableMemoryGiB(Number(memoryGiB), nominalEffective, maxJobsNum)
  const fallbackProviderID = template
    ? String(template.ProviderID)
    : String(preferredProviderID ?? providers[0]?.ID ?? '')
  const defaultProviderID = formVal(form, 'provider_id', fallbackProviderID)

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
  const machineErr = fieldErrProps(form, 'machine_type')
  const zonesErr = fieldErrProps(form, 'zones')
  const imageErr = fieldErrProps(form, 'image')
  const diskSizeErr = fieldErrProps(form, 'disk_size_gb')
  const diskTypeErr = fieldErrProps(form, 'disk_type')
  const cacheDiskSizeErr = fieldErrProps(form, 'cache_disk_size_gb')
  const cacheDiskTypeErr = fieldErrProps(form, 'cache_disk_type')

  return (
    <Dialog
      title={editing ? t('autoscaling.editTemplateForm', { name: template.Name }) : t('autoscaling.addTemplate')}
      onClose={onClose}
      width="xlarge"
    >
      <div className={dlg.dialogBody}>
        <AutoscalingFormAlert form={form} />
        <Form
          action="/settings/autoscaling/templates"
          className={dlg.formGrid}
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

          <FormControl className={dlg.formFull} disabled={!isExclusive}>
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

          <FormControl className={dlg.formFull} required>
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

          <FormControl className={dlg.formFull}>
            <Checkbox checked={spot} onChange={(e) => setSpot(e.target.checked)} />
            <FormControl.Label>{t('autoscaling.spotLabel')}</FormControl.Label>
            <FormControl.Caption>{t('autoscaling.spotCaption')}</FormControl.Caption>
          </FormControl>

          <FormControl className={dlg.formFull}>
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

          <TemplateFormAdvanced
            template={template}
            form={form}
            externalIP={externalIP}
            onExternalIPChange={setExternalIP}
          />

          <div className={`${dlg.dialogActions} ${dlg.formFull}`}>
            <Button type="button" onClick={onClose}>
              {t('form.cancel')}
            </Button>
            <SubmitButton variant="primary">{t('settingsForm.save')}</SubmitButton>
          </div>
        </Form>
      </div>
    </Dialog>
  )
}
