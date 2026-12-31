import { CheckCircleFillIcon } from '@primer/octicons-react'
import { Breadcrumbs, Button, FormControl, Link, TextInput } from '@primer/react'
import { useState, type ReactNode } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { CodeSnippet } from '../components/CodeSnippet'
import { CollapsibleGroup } from '../components/CollapsibleGroup'
import { Form, SubmitButton } from '../components/Form'
import { connLabel, runnerViewSchema, type RunnerView, type TFn } from '../components/RunnerSchema'
import { RunnerLabels } from '../components/RunnerStatus'
import { Ago, secondMs, useNow } from '../components/Time'
import { Msg, Trans, useLocale, useT, type Tags } from '../i18n/locale'
import { fieldError, fieldValue, formStateSchema, list, type FormState } from '../lib/envelope'
import { clock, shortVersion, toDate } from '../lib/format'
import css from './runner_new.module.css'

const enrollSchema = z.object({
  ID: z.string(),
  Token: z.string(),
  Pool: z.string(),
  Name: z.string(),
  Created: z.string(),
  Expires: z.string(),
  Status: z.string(),
  UsedAt: z.string().nullable(),
  Runner: runnerViewSchema.nullable(),
  Existing: runnerViewSchema.nullable(),
})
type Enroll = z.infer<typeof enrollSchema>

const schema = z.object({
  Form: formStateSchema,
  RequestID: z.string(),
  PublicURL: z.string(),
  ServerVersion: z.string(),
  Pools: list(z.string()),
  Reveal: enrollSchema.nullable(),
  Missing: z.boolean(),
  RegenID: z.string(),
  Command: z.string(),
})
type Data = z.infer<typeof schema>

export interface TokenLeft {
  expired: boolean
  minutes: number
}

export function tokenLeft(expires: string, now: number): TokenLeft | null {
  const d = toDate(expires)
  if (!d) return null
  const left = (d.getTime() - now) / 1000
  return { expired: left <= 0, minutes: left <= 0 ? 0 : Math.floor(left / 60) }
}

export function expiresText(left: TokenLeft, t: TFn): string {
  if (left.expired) return t('runnerNew.expired')
  if (left.minutes < 1) return t('runnerNew.leftUnderMinute')
  return t('runnerNew.leftMinutes', { count: left.minutes })
}

function Countdown({ expires }: { expires: string }) {
  const t = useT()
  const now = useNow(10 * secondMs)
  const left = tokenLeft(expires, now)
  if (!left) return null
  return <span className={left.expired ? css.expired : css.left}>{expiresText(left, t)}</span>
}

function Step({ n, title, done, todo, children }: { n: number; title: string; done?: boolean; todo?: boolean; children: ReactNode }) {
  return (
    <section className={`${css.step ?? ''} ${todo ? (css.todo ?? '') : ''}`} aria-labelledby={`s${n}`}>
      <span className={`${css.num ?? ''} ${done ? (css.numDone ?? '') : ''}`} aria-hidden>
        {done ? <CheckCircleFillIcon size={24} /> : n}
      </span>
      <div className={css.stepBody}>
        <h2 id={`s${n}`} className={css.stepTitle}>
          {title}
        </h2>
        {children}
      </div>
    </section>
  )
}

const rich: Tags = { b: (c) => <b>{c}</b>, code: (c) => <code>{c}</code> }
const defaultPool = 'default'

function PrepareChecklist({ data }: { data: Data }) {
  const t = useT()
  const ver = shortVersion(data.ServerVersion)
  return (
    <ul className={css.list}>
      <li>
        <Trans
          id="runnerNew.prepInstall"
          params={{ binary: 'kiln-runner-<os>-<arch>', winBinary: 'kiln-runner-windows-amd64.exe' }}
          tags={{
            ...rich,
            ver: () => (
              <span className="mono" title={data.ServerVersion}>
                {ver}
              </span>
            ),
          }}
        />
      </li>
      <li>
        <Trans id="runnerNew.prepHealth" tags={rich} />
        <CodeSnippet code={`curl -fsS ${data.PublicURL}/healthz`} copyLabel={t('runnerNew.copyCheck')} className={css.codeGap} />
      </li>
      <li>
        <Trans id="runnerNew.prepUser" tags={rich} />
      </li>
      <li>
        <Trans id="runnerNew.prepDocker" tags={rich} />
      </li>
      <li>{t('runnerNew.prepSecrets')}</li>
    </ul>
  )
}

function Prepare({ data, collapsed }: { data: Data; collapsed: boolean }) {
  const t = useT()
  const [open, setOpen] = useState(false)
  const ver = shortVersion(data.ServerVersion)

  if (collapsed) {
    return (
      <CollapsibleGroup
        className={css.prepCollapsed}
        title={
          <span className={css.prepDoneTitle}>
            <CheckCircleFillIcon size={16} className={css.okIcon} aria-hidden />
            <span>{t('runnerNew.step1DoneTitle')}</span>
          </span>
        }
        summary={t('runnerNew.step1Summary', { ver })}
        open={open}
        onToggle={() => setOpen((v) => !v)}
        label={t('runnerNew.step1')}
      >
        <BoxRow className={css.prepCollapsedBody}>
          <PrepareChecklist data={data} />
        </BoxRow>
      </CollapsibleGroup>
    )
  }

  return (
    <Step n={1} title={t('runnerNew.step1')}>
      <PrepareChecklist data={data} />
    </Step>
  )
}

function Field({
  form,
  name,
  label,
  caption,
  children,
}: {
  form: FormState
  name: string
  label: string
  caption: ReactNode
  children: (p: { value: string; invalid: boolean }) => ReactNode
}) {
  const err = fieldError(form, name)
  return (
    <FormControl>
      <FormControl.Label>{label}</FormControl.Label>
      {children({ value: fieldValue(form, name), invalid: Boolean(err) })}
      <FormControl.Caption>{caption}</FormControl.Caption>
      {err && (
        <FormControl.Validation variant="error">
          <Msg text={err} />
        </FormControl.Validation>
      )}
    </FormControl>
  )
}

function TokenForm({ data }: { data: Data }) {
  const t = useT()
  const f = data.Form
  const general = fieldError(f, '_')
  const [poolValue, setPoolValue] = useState(() => fieldValue(f, 'pool'))

  return (
    <Form action="/runners/token" aria-labelledby="s2">
      <input type="hidden" name="request_id" value={data.RequestID} />
      <Step n={2} title={t('runnerNew.step2')}>
        {f?.Failed && (
          <Callout tone="critical" title={t('runnerNew.failedTitle')} className={css.gap}>
            {general ? <Msg text={general} /> : t('runnerNew.failedFields')}
          </Callout>
        )}
        <div className={css.fields}>
          <div className={css.poolField}>
            <Field
              form={f}
              name="pool"
              label="pool"
              caption={
                <>
                  <Trans id="runnerNew.poolCaption" tags={rich} />
                  {data.Pools.length > 0 && t('runnerNew.poolExisting', { pools: data.Pools.join(t('runner.enumSeparator')) })}
                </>
              }
            >
              {({ invalid }) => (
                <TextInput
                  name="pool"
                  value={poolValue}
                  onChange={(e) => setPoolValue(e.target.value)}
                  list="e-pools"
                  placeholder={defaultPool}
                  spellCheck={false}
                  autoCapitalize="off"
                  validationStatus={invalid ? 'error' : undefined}
                  aria-invalid={invalid || undefined}
                />
              )}
            </Field>
            {data.Pools.length > 0 && (
              <div className={css.poolChips} role="group" aria-label={t('runnerNew.poolQuickFill')}>
                {data.Pools.map((p) => (
                  <Button
                    key={p}
                    type="button"
                    size="small"
                    variant="default"
                    className={poolValue === p ? css.poolChipActive : undefined}
                    aria-pressed={poolValue === p}
                    onClick={() => setPoolValue(p)}
                  >
                    {p}
                  </Button>
                ))}
              </div>
            )}
          </div>
          <datalist id="e-pools">
            {data.Pools.map((p) => (
              <option key={p} value={p} />
            ))}
          </datalist>
          <Field form={f} name="name" label={t('runnerNew.name')} caption={t('runnerNew.nameCaption')}>
            {({ value, invalid }) => (
              <TextInput
                name="name"
                defaultValue={value}
                placeholder={t('runnerNew.namePlaceholder')}
                spellCheck={false}
                autoCapitalize="off"
                validationStatus={invalid ? 'error' : undefined}
                aria-invalid={invalid || undefined}
              />
            )}
          </Field>
        </div>
        <div className={css.actions}>
          <SubmitButton variant="primary">{t('runnerNew.generate')}</SubmitButton>
        </div>
        <p className={css.hint}>{t('runnerNew.tokenHint')}</p>
      </Step>
    </Form>
  )
}

function Regen({ data }: { data: Data }) {
  const t = useT()
  return (
    <Form action="/runners/token" className={css.gapTop}>
      <input type="hidden" name="request_id" value={data.RegenID} />
      <input type="hidden" name="pool" value={fieldValue(data.Form, 'pool')} />
      <input type="hidden" name="name" value={fieldValue(data.Form, 'name')} />
      <SubmitButton>{t('runnerNew.regenerate')}</SubmitButton>
    </Form>
  )
}

function TokenStatus({ data, v, token }: { data: Data; v: Enroll; token: string }) {
  const t = useT()
  const { locale } = useLocale()
  const mono: Tags = { m: (c) => <b className="mono">{c}</b> }
  return (
    <Step n={2} title={t('runnerNew.tokenTitle')} done={v.Status === 'used'}>
      <p className={css.facts}>
        {t('runnerKind.ci')}
        {v.Pool && (
          <>
            {' · '}
            <Trans id="runnerNew.factPool" params={{ pool: v.Pool }} tags={mono} />
          </>
        )}
        {v.Name && (
          <>
            {' · '}
            <Trans id="runnerNew.factName" params={{ name: v.Name }} tags={mono} />
          </>
        )}
        {' · '}
        {t('runnerNew.factTimes', { created: clock(v.Created, locale), expires: clock(v.Expires, locale) })}
        {v.Status === 'unused' && (
          <>
            {t('runnerNew.leftOpen')}
            <Countdown expires={v.Expires} />
            {t('runnerNew.leftClose')}
          </>
        )}
        {' · '}
        {t('runnerNew.factOnce')}
      </p>
      {token ? (
        <Callout tone="warning" title={t('runnerNew.onceTitle')}>
          {t('runnerNew.onceText')}
        </Callout>
      ) : v.Status === 'unused' ? (
        <Callout tone="info" title={t('runnerNew.shownTitle')}>
          {t('runnerNew.shownText')}
          <Regen data={data} />
        </Callout>
      ) : v.Status === 'expired' ? (
        <Callout tone="critical" title={t('runnerNew.expiredTitle')}>
          {t('runnerNew.expiredText')}
          <Regen data={data} />
        </Callout>
      ) : (
        <p className={css.muted}>{t('runnerNew.usedText')}</p>
      )}
    </Step>
  )
}

function Existing({ r }: { r: RunnerView }) {
  const t = useT()
  const params = { kind: t('runnerKind.ci'), conn: connLabel(r, t), name: r.Name }
  return (
    <Callout tone="warning" title={t('runnerNew.existingTitle', { name: r.Name })} className={css.gapTop}>
      {t(r.Pool ? 'runnerNew.existingFactsPool' : 'runnerNew.existingFacts', { ...params, pool: r.Pool })}
      {t(r.Revoked ? 'runnerNew.existingRevoked' : 'runnerNew.existingActive', params)}
    </Callout>
  )
}

function Commands({ v, command }: { v: Enroll; command: string }) {
  const t = useT()
  const tags: Tags = { ...rich, m: (c) => <span className="mono">{c}</span> }
  return (
    <Step n={3} title={t('runnerNew.step3')} todo={!command}>
      {command ? (
        <>
          <CodeSnippet code={command} copyLabel={t('runnerNew.copyCommand')} className={css.codeGap} />
          <ul className={css.list}>
            <li>
              {v.Name ? (
                <Trans id="runnerNew.cmdEnrollNamed" params={{ name: v.Name }} tags={tags} />
              ) : (
                <Trans id="runnerNew.cmdEnroll" tags={tags} />
              )}
            </li>
            <li>
              <Trans id="runnerNew.cmdDoctor" tags={tags} />
            </li>
            <li>
              <Trans id="runnerNew.cmdService" tags={tags} />
            </li>
          </ul>
          {v.Existing && <Existing r={v.Existing} />}
        </>
      ) : (
        <p className={css.muted}>
          {t(v.Status === 'used' ? 'runnerNew.noCmdUsed' : v.Status === 'expired' ? 'runnerNew.noCmdExpired' : 'runnerNew.noCmdShown')}
        </p>
      )}
    </Step>
  )
}

function Online({ v, live }: { v: Enroll; live: boolean }) {
  const t = useT()
  const r = v.Runner
  const online = v.Status === 'used' && r?.Accepting === true
  return (
    <Step n={4} title={t('runnerNew.step4')} done={online}>
      <div aria-live="polite">
        {v.Status === 'used' ? (
          r ? (
            <>
              <p className={css.p}>
                <Trans
                  id={r.Pool ? 'runnerNew.usedByPool' : 'runnerNew.usedBy'}
                  params={{ name: r.Name, pool: r.Pool }}
                  tags={{ link: (c) => <a href={r.URL}>{c}</a>, ago: () => <Ago t={v.UsedAt} /> }}
                />
              </p>
              <p className={css.labels}>
                <RunnerLabels runner={r} />
                {r.Platforms.length > 0 && <span className="mono">{r.Platforms.join(', ')}</span>}
                {r.Executors.length > 0 && <span>executor {r.Executors.join(', ')}</span>}
              </p>
              {r.Accepting ? (
                <p className={css.ok}>
                  <b>{t('runnerNew.online')}</b>
                </p>
              ) : !r.Revoked && !r.Online ? (
                <p className={css.p}>
                  <Trans id="runnerNew.notConnected" params={{ install: 'kiln-runner service install', run: 'kiln-runner run' }} tags={rich} />
                </p>
              ) : null}
            </>
          ) : (
            <p className={css.p}>{t('runnerNew.usedGone')}</p>
          )
        ) : v.Status === 'expired' ? (
          <p className={css.p}>{t('runnerNew.expiredUnused')}</p>
        ) : (
          <p className={css.p}>{t('runnerNew.waiting')}</p>
        )}
      </div>
      <p className={css.hint}>
        <Link href="/runners">{t('runnerNew.viewList')}</Link>
        {live && t('runnerNew.autoRefresh', { seconds: liveSeconds })}
      </p>
    </Step>
  )
}

function RunnerNew({ data }: PageProps<Data>) {
  const t = useT()
  const v = data.Reveal
  // 令牌只在第一次取数据时返回：定时刷新拿到的数据中没有令牌，保留第一次的令牌和命令
  const [first] = useState(() => ({ token: v?.Token ?? '', command: data.Command }))
  const unused = v?.Status === 'unused'
  const token = unused ? first.token : ''
  const command = unused ? first.command : ''
  const live = v !== null && v.Status !== 'expired' && !(v.Status === 'used' && v.Runner?.Accepting === true)
  useLive(live)
  return (
    <div className={css.page}>
      <Breadcrumbs>
        <Breadcrumbs.Item href="/runners">{t('runners.title')}</Breadcrumbs.Item>
        <Breadcrumbs.Item href={v ? `/runners/enroll/${v.ID}` : '/runners/new'} selected>
          {t('runnerNew.title')}
        </Breadcrumbs.Item>
      </Breadcrumbs>
      <h1 className={css.title}>{t('runnerNew.title')}</h1>
      <p className={css.lead}>{t('runnerNew.lead')}</p>
      {data.Missing && (
        <Callout tone="critical" title={t('runnerNew.missingTitle')}>
          {t('runnerNew.missingText')}
        </Callout>
      )}
      <Prepare data={data} collapsed={v !== null} />
      {v ? (
        <>
          <TokenStatus data={data} v={v} token={token} />
          <Commands v={v} command={command} />
          <Online v={v} live={live} />
        </>
      ) : (
        <>
          <TokenForm data={data} />
          <Step n={3} title={t('runnerNew.step3')} todo>
            <p className={css.muted}>{t('runnerNew.step3Todo')}</p>
          </Step>
          <Step n={4} title={t('runnerNew.step4')} todo>
            <p className={css.muted}>
              <Trans id="runnerNew.step4Todo" tags={{ link: (c) => <Link href="/runners">{c}</Link> }} />
            </p>
          </Step>
        </>
      )}
    </div>
  )
}

export default definePage(schema, RunnerNew)
