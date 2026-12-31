import { RepoIcon, SearchIcon } from '@primer/octicons-react'
import { Button, FormControl, Label, LinkButton, Radio, RadioGroup, TextInput } from '@primer/react'
import { useState, type MouseEvent } from 'react'
import { definePage, type PageProps } from '../app/definePage'
import { useRefreshLock } from '../app/live'
import { useRouter } from '../app/router'
import { Box, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { CollapsibleGroup } from '../components/CollapsibleGroup'
import { Form, formBody, SubmitButton } from '../components/Form'
import { Msg, Trans, useT } from '../i18n/locale'
import { fieldError, fieldValue } from '../lib/envelope'
import { short } from '../lib/format'
import {
  findWorkflow,
  hasUnparseableInputs,
  initialWorkflowSelection,
  initTypedValues,
  parseRawInputs,
  runNewDataSchema,
  type DispatchWorkflow,
  type RepoPicker,
  type RunNewData,
} from './run_new/inputs'
import { WorkflowInputs } from './run_new/WorkflowInputs'
import css from './run_new.module.css'

const codeTags = { code: (c: string) => <code>{c}</code> }

function FormAlert({ data }: { data: RunNewData }) {
  const t = useT()
  if (!data.Form?.Failed) return null
  const general = fieldError(data.Form, '_')
  return (
    <Callout tone="critical" title={data.Attempted ? t('runNew.notStarted') : t('runNew.fixTitle')} hideTitle={!data.Attempted}>
      {general ? <Msg text={general} /> : t('runNew.fixHint')}
    </Callout>
  )
}

function RepoPickerSection({ data, picker: s }: { data: RunNewData; picker: RepoPicker }) {
  const t = useT()
  const repoErr = fieldError(data.Form, 'repo')
  return (
    <section className={css.step} aria-labelledby="pick-h">
      <h2 className={css.stepTitle} id="pick-h">
        {t('runNew.pickRepo')}
      </h2>
      <Form action="/runs/new" method="get" className={css.search} aria-label={t('runNew.searchRepos')}>
        <FormControl>
          <FormControl.Label visuallyHidden>{t('runNew.searchRepos')}</FormControl.Label>
          <TextInput
            type="search"
            name="q"
            defaultValue={s.Query}
            placeholder={t('runNew.searchPlaceholder')}
            spellCheck={false}
            autoCapitalize="off"
            leadingVisual={SearchIcon}
            block
            validationStatus={repoErr ? 'error' : undefined}
            aria-invalid={repoErr ? true : undefined}
          />
          {repoErr && (
            <FormControl.Validation variant="error">
              <Msg text={repoErr} />
            </FormControl.Validation>
          )}
        </FormControl>
        <Button type="submit">{t('runNew.search')}</Button>
        {s.Query && (
          <LinkButton href="/runs/new" variant="invisible">
            {t('runNew.clear')}
          </LinkButton>
        )}
      </Form>
      <Box>
        <div className={css.boxHead} role="status">
          {s.Query ? t('runNew.matchCount', { query: s.Query, count: s.Total }) : t('runNew.repoCount', { count: s.Total })}
          {s.Pages > 1 && t('runNew.pageOf', { page: s.Page, pages: s.Pages })}
        </div>
        {s.Repos.length > 0 ? (
          <ul className={css.repos} aria-label={t('runNew.repos')}>
            {s.Repos.map((r) => (
              <BoxRow as="li" key={r.FullName} hoverable>
                <RepoIcon className={css.repoIcon} aria-hidden />
                <span className={css.repoText}>
                  <span className={css.repoName}>{r.FullName}</span>
                  <span className={css.muted}>
                    {r.DefaultBranch && t('runNew.defaultBranch', { branch: r.DefaultBranch })}
                    {t(r.Private ? 'repoVisibility.private' : 'repoVisibility.public')}
                  </span>
                </span>
                <LinkButton
                  href={`/runs/new?${new URLSearchParams({ repo: r.FullName }).toString()}`}
                  size="small"
                  aria-label={t('runNew.chooseRepo', { repo: r.FullName })}
                >
                  {t('runNew.choose')}
                </LinkButton>
              </BoxRow>
            ))}
          </ul>
        ) : (
          <p className={css.none}>{s.Query ? t('runNew.noMatch') : t('runNew.noRepos')}</p>
        )}
      </Box>
      {s.Pages > 1 && (
        <nav className={css.pager} aria-label={t('pager.label')}>
          {s.PrevURL && (
            <LinkButton href={s.PrevURL} rel="prev" size="small">
              {t('pager.prev')}
            </LinkButton>
          )}
          <span className={css.muted}>{t('pager.page', { page: s.Page, pages: s.Pages })}</span>
          {s.NextURL && (
            <LinkButton href={s.NextURL} rel="next" size="small">
              {t('pager.next')}
            </LinkButton>
          )}
        </nav>
      )}
    </section>
  )
}

function LoadButton() {
  const t = useT()
  const { submit } = useRouter()
  const [busy, setBusy] = useState(false)
  useRefreshLock(busy)
  const load = (e: MouseEvent<HTMLButtonElement>) => {
    const form = e.currentTarget.form
    if (!form || busy) return
    setBusy(true)
    void submit({ action: '/runs/new', body: formBody(form, null) }).finally(() => setBusy(false))
  }
  return (
    <Button type="button" onClick={load} loading={busy}>
      {t('runNew.load')}
    </Button>
  )
}

function WorkflowPicker({
  data,
  selectedFile,
  onSelect,
}: {
  data: RunNewData
  selectedFile: string
  onSelect: (file: string) => void
}) {
  const t = useT()
  const [nonDispatchOpen, setNonDispatchOpen] = useState(false)
  const f = data.Form
  const tg = data.Target
  const wfErr = fieldError(f, 'workflow')

  if (!tg) {
    return (
      <>
        {data.TargetErr && (
          <Callout tone="warning" title={t('runNew.targetErrTitle')}>
            <Msg text={data.TargetErr} /> {t('runNew.targetErrHint')}
          </Callout>
        )}
        <FormControl>
          <FormControl.Label>{t('runNew.workflowFile')}</FormControl.Label>
          <TextInput
            name="workflow"
            defaultValue={fieldValue(f, 'workflow')}
            placeholder="ci.yml"
            spellCheck={false}
            autoCapitalize="off"
            className={css.mono}
            validationStatus={wfErr ? 'error' : undefined}
            aria-invalid={wfErr ? true : undefined}
          />
          <FormControl.Caption>
            {t('runNew.workflowFileHint')}
            {fieldError(f, 'ref') && t('runNew.workflowFileRefHint')}
          </FormControl.Caption>
          {wfErr && (
            <FormControl.Validation variant="error">
              <Msg text={wfErr} />
            </FormControl.Validation>
          )}
        </FormControl>
      </>
    )
  }

  const dispatchable = tg.Workflows.filter((w) => w.Dispatchable)
  const nonDispatchable = tg.Workflows.filter((w) => !w.Dispatchable)

  return (
    <div className={css.workflowSection}>
      {tg.Workflows.length === 0 ? (
        <Callout title={t('runNew.noWorkflowsTitle')} hideTitle>
          <Trans id="runNew.noWorkflows" params={{ ref: tg.Ref }} tags={codeTags} />
        </Callout>
      ) : dispatchable.length > 0 ? (
        <RadioGroup name="workflow" aria-invalid={wfErr ? true : undefined} onChange={(val) => val && onSelect(val)}>
          <RadioGroup.Label>{t('runNew.pickWorkflow')}</RadioGroup.Label>
          {dispatchable.map((w) => (
            <FormControl key={w.File}>
              <Radio value={w.File} checked={selectedFile === w.File} aria-invalid={wfErr ? true : undefined} />
              <FormControl.Label>
                <span>{w.Name || w.File}</span>
                {w.Name && w.Name !== w.File && <span className={css.file}>{w.File}</span>}
                {w.Inputs.length > 0 && (
                  <Label variant="secondary" className={css.wfMetaLabel}>
                    {t('runNew.inputCountBadge', { count: w.Inputs.length })}
                  </Label>
                )}
              </FormControl.Label>
              <FormControl.Caption>
                {w.Inputs.length === 0 && !w.ConfigError && t('runNew.noInputs')}
                {w.ConfigError && (
                  <span className={css.configErrorBlock}>
                    <span className={css.warn}>{t('runNew.workflowConfigError')}</span>{' '}
                    <code className={css.configErrorDetail}>{w.ConfigError}</code>
                  </span>
                )}
              </FormControl.Caption>
            </FormControl>
          ))}
          {wfErr && (
            <RadioGroup.Validation variant="error">
              <Msg text={wfErr} />
            </RadioGroup.Validation>
          )}
        </RadioGroup>
      ) : null}

      {data.Dispatchable === 0 && (
        <Callout tone="warning" title={t('runNew.noDispatchableTitle')}>
          <Trans id="runNew.noDispatchable" tags={codeTags} />
        </Callout>
      )}

      {nonDispatchable.length > 0 && (
        <CollapsibleGroup
          title={t('runNew.nonDispatchableGroup')}
          count={nonDispatchable.length}
          open={nonDispatchOpen}
          onToggle={() => setNonDispatchOpen((v) => !v)}
        >
          <ul className={css.nonDispatchList} aria-label={t('runNew.nonDispatchableGroup')}>
            {nonDispatchable.map((w) => (
              <BoxRow as="li" key={w.File} className={css.nonDispatchRow}>
                <div className={css.nonDispatchMain}>
                  <span className={css.nonDispatchTitle}>
                    <strong>{w.Name || w.File}</strong>
                    {w.Name && w.Name !== w.File && <span className={css.file}>{w.File}</span>}
                  </span>
                  <span className={css.muted}>{t('runNew.notDispatchable')}</span>
                  {w.ConfigError && <code className={css.configErrorDetail}>{w.ConfigError}</code>}
                </div>
              </BoxRow>
            ))}
          </ul>
        </CollapsibleGroup>
      )}
    </div>
  )
}

function DispatchForm({ data }: { data: RunNewData }) {
  const t = useT()
  const f = data.Form
  const refErr = fieldError(f, 'ref')
  const inErr = fieldError(f, 'inputs')
  const canSubmit = !data.Target || data.Dispatchable > 0

  const initialRaw = fieldValue(f, 'inputs')
  const [selectedFile, setSelectedFile] = useState<string>(() => initialWorkflowSelection(data))
  const [rawText, setRawText] = useState<string>(initialRaw)
  const [valuesByWorkflow, setValuesByWorkflow] = useState<Record<string, Record<string, string>>>(() => {
    if (!data.Target) return {}
    const parsed = parseRawInputs(initialRaw).values
    const map: Record<string, Record<string, string>> = {}
    for (const w of data.Target.Workflows) {
      if (w.Dispatchable) map[w.File] = initTypedValues(w, parsed)
    }
    return map
  })

  const activeWorkflow: DispatchWorkflow | null = data.Target
    ? findWorkflow(
        data.Target.Workflows.filter((w) => w.Dispatchable),
        selectedFile,
      )
    : null

  const [rawModeForced, setRawModeForced] = useState<boolean>(() =>
    activeWorkflow ? hasUnparseableInputs(activeWorkflow, initialRaw) : false,
  )

  const handleSelectWorkflow = (file: string) => {
    setSelectedFile(file)
    setRawModeForced(false)
  }

  const handleChangeField = (name: string, next: string) => {
    if (!activeWorkflow) return
    setValuesByWorkflow((prev) => ({
      ...prev,
      [activeWorkflow.File]: {
        ...(prev[activeWorkflow.File] ?? initTypedValues(activeWorkflow, {})),
        [name]: next,
      },
    }))
  }

  const handleSwitchToStructured = () => {
    if (activeWorkflow) {
      const parsed = parseRawInputs(rawText).values
      setValuesByWorkflow((prev) => ({
        ...prev,
        [activeWorkflow.File]: initTypedValues(activeWorkflow, parsed),
      }))
    }
    setRawModeForced(false)
  }

  const activeValues = activeWorkflow
    ? (valuesByWorkflow[activeWorkflow.File] ?? initTypedValues(activeWorkflow, {}))
    : {}

  return (
    <Form action="/dispatch" className={css.form} aria-label={t('runNew.pageTitle')}>
      <input type="hidden" name="request_id" value={data.RequestID} />
      <input type="hidden" name="repo" value={data.Repo} />
      <FormAlert data={data} />

      <div className={css.repoBar} role="region" aria-label={t('runNew.stepRepo')}>
        <div className={css.repoBarMain}>
          <RepoIcon className={css.repoIcon} aria-hidden />
          <span className={css.repoName}>{data.Repo}</span>
          {data.DefaultBranch && <Label variant="secondary">{data.DefaultBranch}</Label>}
          {data.FromFilter && <span className={css.fromFilterNote}>{t('runNew.fromFilter')}</span>}
        </div>
        <LinkButton href="/runs/new" size="small">
          {t('runNew.changeRepo')}
        </LinkButton>
      </div>

      <section className={css.step} aria-labelledby="step-ref">
        <h2 className={css.stepTitle} id="step-ref">
          {t('runNew.stepRef')}
        </h2>
        <div className={css.refRow}>
          <FormControl className={css.refField}>
            <FormControl.Label>{t('runNew.refLabel')}</FormControl.Label>
            <TextInput
              name="ref"
              defaultValue={fieldValue(f, 'ref')}
              placeholder={data.DefaultBranch}
              spellCheck={false}
              autoCapitalize="off"
              className={css.mono}
              block
              validationStatus={refErr ? 'error' : undefined}
              aria-invalid={refErr ? true : undefined}
            />
            <FormControl.Caption>{t('runNew.refHint', { branch: data.DefaultBranch })}</FormControl.Caption>
            {refErr && (
              <FormControl.Validation variant="error">
                <Msg text={refErr} />
              </FormControl.Validation>
            )}
          </FormControl>
          <div className={css.refLoadAction}>
            <LoadButton />
          </div>
        </div>
        {data.Target && (
          <p className={css.muted} role="status">
            <Trans id="runNew.loaded" params={{ ref: data.Target.Ref, sha: short(data.Target.SHA) }} tags={codeTags} />
          </p>
        )}
      </section>

      <section className={css.step} aria-labelledby="step-wf">
        <h2 className={css.stepTitle} id="step-wf">
          {t('runNew.stepWorkflow')}
        </h2>
        <WorkflowPicker data={data} selectedFile={selectedFile} onSelect={handleSelectWorkflow} />
        {canSubmit && (
          <WorkflowInputs
            workflow={activeWorkflow}
            hasTarget={data.Target !== null}
            values={activeValues}
            rawText={rawText}
            useRawMode={rawModeForced}
            errorSummary={inErr}
            problems={data.InputProblems}
            onChangeField={handleChangeField}
            onChangeRaw={setRawText}
            onSwitchToStructured={handleSwitchToStructured}
          />
        )}
      </section>

      <p className={css.muted}>{t('runNew.publishNote')}</p>
      <div className={css.actions}>
        {canSubmit && <SubmitButton variant="primary">{t('runNew.pageTitle')}</SubmitButton>}
        <LinkButton href={data.ListURL}>{t('form.cancel')}</LinkButton>
      </div>
    </Form>
  )
}

function RunNew({ data }: PageProps<RunNewData>) {
  const t = useT()
  return (
    <div className={css.page}>
      <nav className={css.crumbs} aria-label={t('nav.breadcrumb')}>
        <a href={data.ListURL}>{t('nav.runs')}</a>
        <span aria-hidden>/</span>
        <span>{t('runNew.pageTitle')}</span>
      </nav>
      <div className={css.head}>
        <h1 className={css.title}>{t('runNew.pageTitle')}</h1>
        <p className={css.lead}>
          <Trans id="runNew.lead" tags={codeTags} />
        </p>
      </div>
      {data.Picker ? (
        <>
          <FormAlert data={data} />
          <RepoPickerSection data={data} picker={data.Picker} />
        </>
      ) : (
        <DispatchForm key={`${data.Repo}:${data.Target?.SHA ?? ''}:${data.RequestID}`} data={data} />
      )}
    </div>
  )
}

export default definePage(runNewDataSchema, RunNew)
