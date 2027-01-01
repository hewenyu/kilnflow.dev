import { Button, Checkbox, Dialog, FormControl, Select, Textarea, TextInput } from '@primer/react'
import { useState } from 'react'
import { useRefreshLock } from '../../app/live'
import { Form, SubmitButton } from '../../components/Form'
import { Msg, useT } from '../../i18n/locale'
import type { FormState } from '../../lib/envelope'
import { settingsCss } from '../settings/common'
import { AutoscalingFormAlert } from './FormAlert'
import { providerKindLabel } from './format'
import { fieldErrProps, formBool, formVal, type CloudProvider } from './schema'
import dlg from './dialogs.module.css'

export function ProviderFormDialog({
  provider,
  supportedKinds,
  form,
  onClose,
}: {
  provider: CloudProvider | null
  supportedKinds: readonly string[]
  form: FormState
  onClose: () => void
}) {
  const t = useT()
  useRefreshLock(true)
  const [enabled, setEnabled] = useState(() => formBool(form, 'enabled', provider ? provider.Enabled : true))
  const kinds = supportedKinds.length > 0 ? supportedKinds : ['gcp']
  const editing = provider !== null
  const nameErr = fieldErrProps(form, 'name')
  const kindErr = fieldErrProps(form, 'kind')
  const projectErr = fieldErrProps(form, 'project_id')
  const maxErr = fieldErrProps(form, 'max_instances')
  const maxIdleDisksErr = fieldErrProps(form, 'max_idle_cache_disks')
  const clusterErr = fieldErrProps(form, 'cluster_tag')
  const networkErr = fieldErrProps(form, 'network')
  const subnetErr = fieldErrProps(form, 'subnetwork')
  const credErr = fieldErrProps(form, 'credentials_json')

  return (
    <Dialog
      title={editing ? t('autoscaling.editProviderForm', { name: provider.Name }) : t('autoscaling.addProvider')}
      onClose={onClose}
      width="xlarge"
    >
      <div className={dlg.dialogBody}>
        <AutoscalingFormAlert form={form} />
        <Form
          action="/settings/autoscaling/providers"
          className={dlg.formGrid}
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
            <FormControl.Label>{t('autoscaling.maxIdleCacheDisks')}</FormControl.Label>
            <TextInput
              name="max_idle_cache_disks"
              type="number"
              min={0}
              block
              defaultValue={formVal(
                form,
                'max_idle_cache_disks',
                provider?.MaxIdleCacheDisks != null ? String(provider.MaxIdleCacheDisks) : '',
              )}
              placeholder={t('autoscaling.maxIdleCacheDisksPlaceholder')}
              validationStatus={maxIdleDisksErr.validationStatus}
              aria-invalid={maxIdleDisksErr['aria-invalid']}
            />
            <FormControl.Caption>{t('autoscaling.maxIdleCacheDisksCaption')}</FormControl.Caption>
            {maxIdleDisksErr.err && (
              <FormControl.Validation variant="error">
                <Msg text={maxIdleDisksErr.err} />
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

          <FormControl className={dlg.formFull}>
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

          <FormControl className={dlg.formFull}>
            <Checkbox checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <FormControl.Label>{t('autoscaling.providerEnabled')}</FormControl.Label>
            <FormControl.Caption>{t('autoscaling.providerEnabledCaption')}</FormControl.Caption>
          </FormControl>

          <FormControl className={dlg.formFull} required={!editing}>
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
