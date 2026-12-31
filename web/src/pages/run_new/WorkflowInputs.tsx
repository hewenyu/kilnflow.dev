import { Button, Checkbox, FormControl, Label, Select, Textarea, TextInput } from '@primer/react'
import { Fragment } from 'react'
import { Callout } from '../../components/Callout'
import { Msg, Trans, useT } from '../../i18n/locale'
import type { Text } from '../../i18n/messages'
import { serializeTypedInputs, type DispatchWorkflow, type WorkflowInput } from './inputs'
import css from '../run_new.module.css'

const codeTags = { code: (c: string) => <code>{c}</code> }

function InputProblemsText({ summary, problems }: { summary: Text; problems: readonly Text[] }) {
  return (
    <span className={css.lines}>
      <Msg text={summary} />
      {problems.map((p, i) => (
        <Fragment key={i}>
          {'\n'}
          <Msg text={p} />
        </Fragment>
      ))}
    </span>
  )
}

function InputProblemsList({ summary, problems }: { summary: Text | undefined; problems: readonly Text[] }) {
  if (!summary) return null
  return (
    <FormControl.Validation variant="error">
      <InputProblemsText summary={summary} problems={problems} />
    </FormControl.Validation>
  )
}

function TypedInputField({
  input,
  value,
  onChange,
}: {
  input: WorkflowInput
  value: string
  onChange: (next: string) => void
}) {
  const t = useT()

  if (input.Type === 'boolean') {
    const checked = value.toLowerCase() === 'true'
    return (
      <FormControl className={css.inputRow}>
        <Checkbox checked={checked} onChange={(e) => onChange(e.target.checked ? 'true' : 'false')} />
        <FormControl.Label>
          <span className={css.inputName}>{input.Name}</span>
          <Label variant="secondary" className={css.inputType}>
            {input.Type}
          </Label>
        </FormControl.Label>
        {(input.Description || input.Default) && (
          <FormControl.Caption>
            {input.Description}
            {input.Description && input.Default ? ' · ' : ''}
            {input.Default && t('runNew.inputDefault', { value: input.Default })}
          </FormControl.Caption>
        )}
      </FormControl>
    )
  }

  if (input.Type === 'choice') {
    const hasCustomValue = value !== '' && !input.Options.includes(value)
    return (
      <FormControl required={input.Required} className={css.inputRow}>
        <FormControl.Label>
          <span className={css.inputName}>{input.Name}</span>
          <Label variant="secondary" className={css.inputType}>
            {input.Type}
          </Label>
        </FormControl.Label>
        <Select value={value} onChange={(e) => onChange(e.target.value)} block>
          {((!input.Required && !input.Default) || value === '') && (
            <Select.Option value="">{t('runNew.inputChoiceEmpty')}</Select.Option>
          )}
          {hasCustomValue && <Select.Option value={value}>{value}</Select.Option>}
          {input.Options.map((opt) => (
            <Select.Option key={opt} value={opt}>
              {opt}
            </Select.Option>
          ))}
        </Select>
        {(input.Description || input.Default) && (
          <FormControl.Caption>
            {input.Description}
            {input.Description && input.Default ? ' · ' : ''}
            {input.Default && t('runNew.inputDefault', { value: input.Default })}
          </FormControl.Caption>
        )}
      </FormControl>
    )
  }

  return (
    <FormControl required={input.Required} className={css.inputRow}>
      <FormControl.Label>
        <span className={css.inputName}>{input.Name}</span>
        <Label variant="secondary" className={css.inputType}>
          {input.Type}
        </Label>
      </FormControl.Label>
      <TextInput
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder={input.Default ? t('runNew.inputDefault', { value: input.Default }) : undefined}
        spellCheck={false}
        autoCapitalize="off"
        className={css.mono}
        block
      />
      {input.Description && <FormControl.Caption>{input.Description}</FormControl.Caption>}
    </FormControl>
  )
}

export function WorkflowInputs({
  workflow,
  hasTarget,
  values,
  rawText,
  useRawMode,
  errorSummary,
  problems,
  onChangeField,
  onChangeRaw,
  onSwitchToStructured,
}: {
  workflow: DispatchWorkflow | null
  hasTarget: boolean
  values: Readonly<Record<string, string>>
  rawText: string
  useRawMode: boolean
  errorSummary: Text | undefined
  problems: readonly Text[]
  onChangeField: (name: string, next: string) => void
  onChangeRaw: (next: string) => void
  onSwitchToStructured: () => void
}) {
  const t = useT()

  if (!hasTarget || useRawMode) {
    return (
      <div className={css.inputsBlock}>
        {hasTarget && workflow && workflow.Inputs.length > 0 && (
          <div className={css.rawBanner}>
            <span className={css.muted}>{t('runNew.rawFallbackNote')}</span>
            <Button type="button" size="small" variant="invisible" onClick={onSwitchToStructured}>
              {t('runNew.switchToForm')}
            </Button>
          </div>
        )}
        <FormControl>
          <FormControl.Label>{t('runNew.inputsLabel')}</FormControl.Label>
          <Textarea
            name="inputs"
            rows={4}
            value={rawText}
            onChange={(e) => onChangeRaw(e.target.value)}
            spellCheck={false}
            autoCapitalize="off"
            placeholder={'version=1.2.3\ndry_run=true'}
            className={css.mono}
            block
            validationStatus={errorSummary ? 'error' : undefined}
            aria-invalid={errorSummary ? true : undefined}
          />
          <FormControl.Caption>
            <Trans id="runNew.inputsHint" tags={codeTags} />
          </FormControl.Caption>
          <InputProblemsList summary={errorSummary} problems={problems} />
        </FormControl>
      </div>
    )
  }

  if (!workflow) {
    return (
      <div className={css.inputsBlock}>
        <input type="hidden" name="inputs" value="" />
        <p className={css.muted}>{t('runNew.pickWorkflowForInputs')}</p>
      </div>
    )
  }

  if (workflow.Inputs.length === 0) {
    return (
      <div className={css.inputsBlock}>
        <input type="hidden" name="inputs" value="" />
        <p className={css.muted}>{t('runNew.noInputsForWorkflow')}</p>
        {errorSummary && (
          <Callout tone="critical" title={t('runNew.fixTitle')} hideTitle>
            <InputProblemsText summary={errorSummary} problems={problems} />
          </Callout>
        )}
      </div>
    )
  }

  const serialized = serializeTypedInputs(workflow, values)

  return (
    <fieldset className={css.inputsFieldset}>
      <legend className={css.inputsLegend}>{t('runNew.inputsSectionTitle')}</legend>
      <input type="hidden" name="inputs" value={serialized} />
      <div className={css.inputsGrid}>
        {workflow.Inputs.map((inp) => (
          <TypedInputField
            key={inp.Name}
            input={inp}
            value={values[inp.Name] ?? ''}
            onChange={(next) => onChangeField(inp.Name, next)}
          />
        ))}
      </div>
      <p className={css.inputsFooter}>{t('runNew.inputsVisibilityNote')}</p>
      {errorSummary && (
        <Callout tone="critical" title={t('runNew.fixTitle')} hideTitle>
          <InputProblemsText summary={errorSummary} problems={problems} />
        </Callout>
      )}
    </fieldset>
  )
}
