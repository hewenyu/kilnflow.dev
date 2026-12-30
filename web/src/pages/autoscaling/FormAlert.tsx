import { Callout } from '../../components/Callout'
import { Msg, useT } from '../../i18n/locale'
import { isEmpty } from '../../i18n/messages'
import { fieldError, type FormState } from '../../lib/envelope'
import css from './autoscaling.module.css'

export function AutoscalingFormAlert({ form }: { form: FormState }) {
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
