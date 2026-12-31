import { FilterIcon, InboxIcon, PlayIcon, SearchIcon, XIcon } from '@primer/octicons-react'
import { Button, CounterLabel, FormControl, LinkButton, Select, TextInput } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { liveSeconds, useLive } from '../app/live'
import { Box, BoxHeader } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { Form } from '../components/Form'
import { PageHeader } from '../components/PageHeader'
import { RunRow } from '../components/RunRow'
import { useLocale, useT, useText } from '../i18n/locale'
import { defaultLocale, msg, translate, type Locale, type MsgKey, type Params } from '../i18n/messages'
import { list, textSchema } from '../lib/envelope'
import { runState } from '../lib/format'
import { runViewSchema } from '../lib/schemas'
import css from './runs.module.css'

const filterSchema = z.object({
  Repo: z.string(),
  State: z.string(),
  Workflow: z.string(),
  Ref: z.string(),
  Actor: z.string(),
  Active: z.boolean(),
})
type Filter = z.infer<typeof filterSchema>

const schema = z.object({
  Filter: filterSchema,
  RepoExact: z.string(),
  Runs: list(runViewSchema),
  States: list(z.object({ Value: z.string(), Label: textSchema })),
  Workflows: list(z.string()),
  Repos: list(z.string())
    .optional()
    .transform((v) => v ?? []),
  Paged: z.boolean(),
  NewestID: z.number(),
  OldestID: z.number(),
  NewerURL: z.string(),
  OlderURL: z.string(),
  LatestURL: z.string(),
  Self: z.string(),
  NewURL: z.string(),
  GitHub: z.string(),
  Me: z.string(),
  AllURL: z.string(),
  MineURL: z.string(),
  Mine: z.boolean(),
})
type Data = z.infer<typeof schema>

const quickStates = ['active', 'queued', 'failed', 'succeeded', 'cancelled'] as const

export function runsFilterURL(f: Filter, patch: Partial<Omit<Filter, 'Active'>>): string {
  const next = {
    repo: patch.Repo ?? f.Repo,
    state: patch.State ?? f.State,
    workflow: patch.Workflow ?? f.Workflow,
    ref: patch.Ref ?? f.Ref,
    actor: patch.Actor ?? f.Actor,
  }
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(next)) {
    if (v) q.set(k, v)
  }
  const s = q.toString()
  return s ? `/runs?${s}` : '/runs'
}

export function filterSummary(f: Filter, repoExact: string, locale: Locale = defaultLocale): string {
  if (!f.Active) return ''
  const t = (id: MsgKey, params?: Params) => translate(locale, msg(id, params))
  const parts: string[] = []
  if (repoExact) parts.push(t('runs.fRepo', { repo: repoExact }))
  else if (f.Repo) parts.push(t('runs.fRepoLike', { repo: f.Repo }))
  if (f.State) parts.push(t('runs.fState', { state: runState(f.State, locale) }))
  if (f.Workflow) parts.push(t('runs.fWorkflow', { workflow: f.Workflow }))
  if (f.Ref) parts.push(t('runs.fRef', { ref: f.Ref }))
  if (f.Actor) parts.push(t('runs.fActor', { actor: f.Actor }))
  return parts.length > 0 ? t('runs.filteredBy', { parts: parts.join(t('list.separator')) }) : t('runs.filtered')
}

function stateDotClass(value: string): string | undefined {
  if (value === 'active' || value === 'queued') return css.dotWarn
  if (value === 'failed') return css.dotDanger
  if (value === 'succeeded') return css.dotOk
  if (value === 'cancelled' || value === 'skipped') return css.dotMuted
  return undefined
}

function QuickFilterBar({ data }: { data: Data }) {
  const t = useT()
  const text = useText()
  const { locale } = useLocale()
  const f = data.Filter

  const stateLabels = new Map(data.States.map((s) => [s.Value, text(s.Label)]))
  const stateValues: string[] = [...quickStates]
  if (f.State && !stateValues.includes(f.State)) stateValues.push(f.State)

  return (
    <div className={css.quickBar}>
      <nav className={css.statePills} aria-label={t('runs.quickStateLabel')}>
        <a
          href={runsFilterURL(f, { State: '' })}
          className={`${css.pill ?? ''} ${f.State === '' ? (css.pillActive ?? '') : ''}`}
          aria-current={f.State === '' ? 'page' : undefined}
        >
          {t('runs.allStates')}
        </a>
        {stateValues.map((value) => {
          const active = f.State === value
          const dot = stateDotClass(value)
          return (
            <a
              key={value}
              href={runsFilterURL(f, { State: value })}
              className={`${css.pill ?? ''} ${active ? (css.pillActive ?? '') : ''}`}
              aria-current={active ? 'page' : undefined}
            >
              {dot && <span className={`${css.dot ?? ''} ${dot}`} aria-hidden />}
              <span>{stateLabels.get(value) ?? runState(value, locale)}</span>
            </a>
          )
        })}
      </nav>

      {data.Me && (
        <nav className={css.scopeToggle} aria-label={t('runs.scope')}>
          <a
            href={data.AllURL}
            className={`${css.pill ?? ''} ${f.Actor === '' ? (css.pillActive ?? '') : ''}`}
            aria-current={f.Actor === '' ? 'page' : undefined}
          >
            {t('runs.scopeAll')}
          </a>
          <a
            href={data.MineURL}
            className={`${css.pill ?? ''} ${data.Mine ? (css.pillActive ?? '') : ''}`}
            aria-current={data.Mine ? 'page' : undefined}
          >
            {t('runs.scopeMine')}
          </a>
        </nav>
      )}
    </div>
  )
}

function ActiveTokens({ data }: { data: Data }) {
  const t = useT()
  const { locale } = useLocale()
  const f = data.Filter
  if (!f.Active) return null

  const chips: { key: string; label: string; href: string }[] = []
  if (f.Repo) {
    chips.push({
      key: 'repo',
      label: data.RepoExact ? t('runs.fRepo', { repo: data.RepoExact }) : t('runs.fRepoLike', { repo: f.Repo }),
      href: runsFilterURL(f, { Repo: '' }),
    })
  }
  if (f.State) {
    chips.push({
      key: 'state',
      label: t('runs.fState', { state: runState(f.State, locale) }),
      href: runsFilterURL(f, { State: '' }),
    })
  }
  if (f.Workflow) {
    chips.push({
      key: 'workflow',
      label: t('runs.fWorkflow', { workflow: f.Workflow }),
      href: runsFilterURL(f, { Workflow: '' }),
    })
  }
  if (f.Ref) {
    chips.push({
      key: 'ref',
      label: t('runs.fRef', { ref: f.Ref }),
      href: runsFilterURL(f, { Ref: '' }),
    })
  }
  if (f.Actor) {
    chips.push({
      key: 'actor',
      label: t('runs.fActor', { actor: f.Actor }),
      href: runsFilterURL(f, { Actor: '' }),
    })
  }

  return (
    <div className={css.tokens} role="region" aria-label={t('runs.activeFilters')}>
      {chips.map((c) => (
        <a key={c.key} href={c.href} className={css.token} aria-label={t('runs.removeFilter', { filter: c.label })}>
          <span>{c.label}</span>
          <XIcon size={12} aria-hidden />
        </a>
      ))}
      <LinkButton href="/runs" size="small" variant="invisible">
        {t('runs.clearFilter')}
      </LinkButton>
    </div>
  )
}

function FilterPanel({ data, hasLiveCount }: { data: Data; hasLiveCount: boolean }) {
  const t = useT()
  const text = useText()
  const f = data.Filter
  const advancedCount = [f.Workflow, f.Ref, data.Mine ? '' : f.Actor].filter(Boolean).length
  const [advancedOpen, setAdvancedOpen] = useState(() => advancedCount > 0)

  const repoHint = data.RepoExact ? t('runs.repoOnly', { repo: data.RepoExact }) : f.Repo ? t('runs.fRepoLike', { repo: f.Repo }) : t('runs.repoHint')
  const repoOptions = data.Repos.length > 0 ? data.Repos : [...new Set(data.Runs.map((r) => r.Repo))].sort()

  return (
    <Form action="/runs" method="get" className={css.filterForm} aria-label={t('runs.filterForm')}>
      <div className={css.primaryRow}>
        <FormControl className={css.repoField}>
          <FormControl.Label visuallyHidden>{t('runs.repo')}</FormControl.Label>
          <TextInput
            type="search"
            name="repo"
            list={repoOptions.length > 0 ? 'runs-repos' : undefined}
            defaultValue={f.Repo}
            placeholder={t('runs.repoPlaceholder')}
            leadingVisual={SearchIcon}
            spellCheck={false}
            autoCapitalize="off"
            size="small"
            block
          />
          <FormControl.Caption className="visually-hidden">{repoHint}</FormControl.Caption>
          {repoOptions.length > 0 && (
            <datalist id="runs-repos">
              {repoOptions.map((r) => (
                <option key={r} value={r} />
              ))}
            </datalist>
          )}
        </FormControl>

        <Button type="submit" size="small" leadingVisual={SearchIcon}>
          {t('runs.filter')}
        </Button>

        <Button
          type="button"
          size="small"
          variant="default"
          leadingVisual={FilterIcon}
          aria-expanded={advancedOpen}
          aria-controls="runs-advanced-filters"
          onClick={() => setAdvancedOpen((v) => !v)}
        >
          {t('runs.moreFilters')}
          {advancedCount > 0 && <CounterLabel className={css.moreCount}>{advancedCount}</CounterLabel>}
        </Button>

        <span className={css.spacer} />
        <span className={`${css.liveHint ?? ''} ${hasLiveCount ? (css.liveHintMobileOnly ?? '') : ''}`}>
          {t('ui.liveEvery', { seconds: liveSeconds })}
        </span>
      </div>

      {!advancedOpen ? (
        <>
          {f.State && <input type="hidden" name="state" value={f.State} />}
          {f.Workflow && <input type="hidden" name="workflow" value={f.Workflow} />}
          {f.Ref && <input type="hidden" name="ref" value={f.Ref} />}
          {f.Actor && <input type="hidden" name="actor" value={f.Actor} />}
        </>
      ) : (
        <div id="runs-advanced-filters" className={css.advancedPanel}>
          <FormControl>
            <FormControl.Label>{t('runs.state')}</FormControl.Label>
            <Select name="state" defaultValue={f.State} size="small" block>
              <Select.Option value="">{t('runs.allStates')}</Select.Option>
              {data.States.map((s) => (
                <Select.Option key={s.Value} value={s.Value}>
                  {text(s.Label)}
                </Select.Option>
              ))}
            </Select>
          </FormControl>
          <FormControl>
            <FormControl.Label>{t('runs.workflow')}</FormControl.Label>
            <TextInput
              type="search"
              name="workflow"
              defaultValue={f.Workflow}
              list="runs-workflows"
              placeholder={t('runs.workflowPlaceholder')}
              spellCheck={false}
              autoCapitalize="off"
              size="small"
              block
            />
            <datalist id="runs-workflows">
              {data.Workflows.map((w) => (
                <option key={w} value={w} />
              ))}
            </datalist>
          </FormControl>
          <FormControl>
            <FormControl.Label>{t('runs.ref')}</FormControl.Label>
            <TextInput
              type="search"
              name="ref"
              defaultValue={f.Ref}
              placeholder={t('runs.refPlaceholder')}
              spellCheck={false}
              autoCapitalize="off"
              size="small"
              block
            />
          </FormControl>
          <FormControl>
            <FormControl.Label>{t('runs.actor')}</FormControl.Label>
            <TextInput
              type="search"
              name="actor"
              defaultValue={f.Actor}
              placeholder={t('runs.actorPlaceholder')}
              spellCheck={false}
              autoCapitalize="off"
              size="small"
              block
            />
          </FormControl>
        </div>
      )}
    </Form>
  )
}

function Empty({ data }: { data: Data }) {
  const t = useT()
  if (data.Paged) {
    return (
      <EmptyState
        icon={InboxIcon}
        title={t('runs.emptyPaged')}
        secondary={{ label: t('runs.backToLatest'), href: data.LatestURL }}
      />
    )
  }
  if (data.Filter.Active) {
    return (
      <EmptyState icon={SearchIcon} title={t('runs.emptyFiltered')} secondary={{ label: t('runs.clearFilter'), href: '/runs' }}>
        <span className={css.emptyDesc}>{t('runs.emptyFilteredText')}</span>
        {data.RepoExact && (
          <span className={css.emptyAction}>
            <LinkButton href={data.NewURL} size="small" leadingVisual={PlayIcon}>
              {t('runs.startFor', { repo: data.RepoExact })}
            </LinkButton>
          </span>
        )}
      </EmptyState>
    )
  }
  return (
    <EmptyState icon={PlayIcon} title={t('runs.empty')}>
      {t('runs.emptyText')}
    </EmptyState>
  )
}

function Runs({ data }: PageProps<Data>) {
  useLive(true)
  const t = useT()
  const { locale } = useLocale()
  const f = data.Filter
  const summary = filterSummary(f, data.RepoExact, locale)
  const count =
    data.Runs.length === 0
      ? ''
      : data.Paged
        ? t('runs.showing', { newest: data.NewestID, oldest: data.OldestID })
        : t('runs.latestCount', { count: data.Runs.length })
  const showRepo = data.RepoExact === ''
  const showFilters = data.Runs.length > 0 || f.Active || data.Paged

  return (
    <div className={css.page}>
      <PageHeader
        title={t('nav.runs')}
        description={t('runs.description')}
        actions={
          <LinkButton href={data.NewURL} variant="primary" leadingVisual={PlayIcon}>
            {t('runNew.pageTitle')}
          </LinkButton>
        }
      />

      {showFilters && (
        <div className={css.controls}>
          <QuickFilterBar data={data} />
          <FilterPanel data={data} hasLiveCount={count !== ''} />
          <ActiveTokens data={data} />
        </div>
      )}

      <Box>
        <BoxHeader title={t('runs.builds')}>
          <span className={css.count}>
            {summary}
            {count && t('runs.live', { what: count, seconds: liveSeconds })}
          </span>
        </BoxHeader>
        {data.Runs.length > 0 ? (
          <div role="list" aria-label={t('runs.builds')}>
            {data.Runs.map((r) => (
              <RunRow key={r.ID} run={r} showRepo={showRepo} />
            ))}
          </div>
        ) : (
          <Empty data={data} />
        )}
      </Box>

      {(data.NewerURL || data.OlderURL || data.Paged) && (
        <nav className={css.pager} aria-label={t('pager.label')}>
          {data.NewerURL && (
            <LinkButton href={data.NewerURL} rel="prev" size="small">
              {t('runs.newer')}
            </LinkButton>
          )}
          {data.Paged && (
            <LinkButton href={data.LatestURL} size="small" variant="invisible">
              {t('runs.latest')}
            </LinkButton>
          )}
          {data.OlderURL && (
            <LinkButton href={data.OlderURL} rel="next" size="small">
              {t('runs.older')}
            </LinkButton>
          )}
        </nav>
      )}
    </div>
  )
}

export default definePage(schema, Runs)
