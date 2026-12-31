import { GitMergeQueueIcon } from '@primer/octicons-react'
import { Button, Dialog, FormControl, Select, TextInput } from '@primer/react'
import { useRefreshLock } from '../../app/live'
import { Callout } from '../../components/Callout'
import { Form, SubmitButton } from '../../components/Form'
import { Msg, Trans, useT } from '../../i18n/locale'
import { isEmpty } from '../../i18n/messages'
import { fieldError, fieldValue, type FormState } from '../../lib/envelope'
import type { MergeQueueData } from './schema'
import css from './merge_queue.module.css'

const codeTags = { code: (c: string) => <code>{c}</code> }

function FormErrorBanner({ form }: { form: FormState }) {
  const t = useT()
  if (!form?.Failed) return null
  const general = fieldError(form, '_')
  const details = Object.entries(form.Errors ?? {}).filter(([k, v]) => k !== '_' && !isEmpty(v))

  return (
    <Callout tone="critical" title={t('mergeQueue.addFormFailed')}>
      {general ? <Msg text={general} /> : t('settingsForm.fixFields')}
      {details.length > 0 && (
        <ul className={css.alertList}>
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

export function AddPRDialog({
  data,
  defaultRepo,
  onClose,
}: {
  data: MergeQueueData
  defaultRepo: string
  onClose: () => void
}) {
  const t = useT()
  useRefreshLock(true)

  const form = data.Form
  const repoErr = fieldError(form, 'repo')
  const prErr = fieldError(form, 'pr')
  const initialRepo = fieldValue(form, 'repo') || defaultRepo || data.Repos[0] || ''
  const initialPR = fieldValue(form, 'pr')

  return (
    <Dialog title={t('mergeQueue.addDialogTitle')} onClose={onClose} width="medium">
      <div className={css.dialogBody}>
        <FormErrorBanner form={form} />
        <Form action="/merge-queue/add" className={css.dialogForm} aria-label={t('mergeQueue.add')}>
          <FormControl required>
            <FormControl.Label>{t('mergeQueue.repo')}</FormControl.Label>
            <Select
              name="repo"
              block
              defaultValue={initialRepo}
              validationStatus={repoErr ? 'error' : undefined}
              aria-invalid={repoErr ? true : undefined}
            >
              {data.Repos.map((r) => (
                <Select.Option key={r} value={r}>
                  {r}
                </Select.Option>
              ))}
            </Select>
            {repoErr && (
              <FormControl.Validation variant="error">
                <Msg text={repoErr} />
              </FormControl.Validation>
            )}
          </FormControl>

          <FormControl required>
            <FormControl.Label>{t('mergeQueue.prNumber')}</FormControl.Label>
            <TextInput
              name="pr"
              block
              inputMode="numeric"
              pattern="#?[0-9]+"
              placeholder={t('mergeQueue.prPlaceholder')}
              defaultValue={initialPR}
              validationStatus={prErr ? 'error' : undefined}
              aria-invalid={prErr ? true : undefined}
            />
            {prErr && (
              <FormControl.Validation variant="error">
                <Msg text={prErr} />
              </FormControl.Validation>
            )}
          </FormControl>

          <p className={css.dialogHint}>
            <Trans id="mergeQueue.addFormHint" params={{ label: data.Label }} tags={codeTags} />
          </p>

          <div className={css.dialogActions}>
            <Button type="button" onClick={onClose}>
              {t('form.cancel')}
            </Button>
            <SubmitButton variant="primary" leadingVisual={GitMergeQueueIcon}>
              {t('mergeQueue.add')}
            </SubmitButton>
          </div>
        </Form>
      </div>
    </Dialog>
  )
}
