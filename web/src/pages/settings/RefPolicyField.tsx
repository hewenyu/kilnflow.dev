import { Button, FormControl, Textarea } from '@primer/react'
import { useState } from 'react'
import { Msg, Trans, useT } from '../../i18n/locale'
import { fieldError, fieldValue, type FormState } from '../../lib/envelope'
import { settingsCss, settingsTags } from './common'
import css from './RefPolicyField.module.css'

export const REF_POLICY_PRESETS: readonly string[] = [
  'refs/tags/v*',
  'refs/heads/main',
  'refs/heads/release/*',
]

function parseRefTokens(raw: string): string[] {
  return raw
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter((s) => s !== '')
}

/**
 * RefPolicyField 提供带常用预设芯片的 ref_policy 多行输入框，供新建 environment 与保护规则弹窗共用。
 */
export function RefPolicyField({ form }: { form: FormState }) {
  const t = useT()
  const [value, setValue] = useState(() => fieldValue(form, 'ref_policy'))
  const err = fieldError(form, 'ref_policy')
  const tokens = parseRefTokens(value)

  const togglePreset = (preset: string) => {
    const current = parseRefTokens(value)
    const next = current.includes(preset)
      ? current.filter((item) => item !== preset)
      : [...current, preset]
    setValue(next.join('\n'))
  }

  return (
    <FormControl>
      <FormControl.Label>{t('envRules.refs')}</FormControl.Label>
      <Textarea
        name="ref_policy"
        block
        rows={3}
        spellCheck={false}
        autoCapitalize="off"
        className={settingsCss.mono}
        resize="vertical"
        value={value}
        onChange={(e) => setValue(e.target.value)}
        aria-invalid={err ? true : undefined}
        validationStatus={err ? 'error' : undefined}
      />
      <FormControl.Caption>
        <Trans id="envRules.refsCaption" tags={settingsTags} />
      </FormControl.Caption>
      <div className={css.presets} role="group" aria-label={t('envRules.presetsLabel')}>
        <span className={css.presetsLabel}>{t('envRules.presetsLabel')}</span>
        {REF_POLICY_PRESETS.map((preset) => {
          const active = tokens.includes(preset)
          return (
            <Button
              key={preset}
              type="button"
              size="small"
              variant="default"
              className={active ? css.presetActive : css.presetBtn}
              aria-pressed={active}
              onClick={() => togglePreset(preset)}
            >
              <code className={css.presetCode}>{preset}</code>
            </Button>
          )
        })}
      </div>
      {err && (
        <FormControl.Validation variant="error">
          <Msg text={err} />
        </FormControl.Validation>
      )}
    </FormControl>
  )
}
