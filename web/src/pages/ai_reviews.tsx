import { ShieldCheckIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, FormControl, Label, LinkButton, Select, TextInput } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { Form, SubmitButton } from '../components/Form'
import { PageHeader } from '../components/PageHeader'
import { Ago } from '../components/Time'
import { useT } from '../i18n/locale'
import type { MsgKey } from '../i18n/messages'
import { list } from '../lib/envelope'
import css from './ai_reviews.module.css'

export const aiReviewViewSchema = z.object({
  ID: z.number(),
  Repo: z.string(),
  Provider: z.string(),
  Model: z.string(),
  TriggerSource: z.string(),
  Sender: z.string(),
  PRNumber: z.number(),
  HeadRef: z.string(),
  HeadSHA: z.string(),
  BaseRef: z.string(),
  BaseSHA: z.string(),
  RulesCommit: z.string(),
  State: z.string(),
  StateReason: z.string(),
  ConfigError: z.string(),
  Verdict: z.string(),
  SummaryMarkdown: z.string(),
  ReviewURL: z.string(),
  ReviewState: z.string().optional().default(''),
  Epoch: z.number(),
  AttemptCount: z.number(),
  CreatedAt: z.string(),
  StartedAt: z.string(),
  FinishedAt: z.string(),
  Report: z.unknown().nullable().optional(),
})

export type AIReviewView = z.infer<typeof aiReviewViewSchema>

const schema = z.object({
  State: z.string(),
  Repo: z.string().optional().default(''),
  Repos: list(z.string()).optional().default([]),
  NextBefore: z.number().optional().default(0),
  Runs: list(aiReviewViewSchema),
})

type Data = z.infer<typeof schema>

const states = ['all', 'active', 'succeeded', 'failed', 'cancelled'] as const

const stateLabelKeys: Record<string, MsgKey> = {
  all: 'aiReview.state.all',
  active: 'aiReview.state.active',
  debouncing: 'aiReview.state.debouncing',
  waiting_ci: 'aiReview.state.waiting_ci',
  ready: 'aiReview.state.ready',
  running: 'aiReview.state.running',
  succeeded: 'aiReview.state.succeeded',
  failed: 'aiReview.state.failed',
  cancelled: 'aiReview.state.cancelled',
  skipped: 'aiReview.state.skipped',
}

const verdictLabelKeys: Record<string, MsgKey> = {
  no_issues: 'aiReview.verdict.no_issues',
  issues_found: 'aiReview.verdict.issues_found',
  incomplete: 'aiReview.verdict.incomplete',
}

export function aiStateLabel(t: ReturnType<typeof useT>, state: string): string {
  const k = stateLabelKeys[state]
  return k ? t(k) : state
}

export function aiVerdictLabel(t: ReturnType<typeof useT>, verdict: string): string {
  const k = verdictLabelKeys[verdict]
  return k ? t(k) : verdict
}

export function aiStateTone(state: string): 'default' | 'accent' | 'success' | 'danger' | 'attention' {
  switch (state) {
    case 'succeeded':
      return 'success'
    case 'failed':
      return 'danger'
    case 'running':
    case 'ready':
      return 'accent'
    case 'debouncing':
    case 'waiting_ci':
      return 'attention'
    default:
      return 'default'
  }
}

export function isOpenAIReview(state: string): boolean {
  return state === 'debouncing' || state === 'waiting_ci' || state === 'ready' || state === 'running'
}

function listURL(state: string, repo: string, before?: number): string {
  const q = new URLSearchParams()
  if (state && state !== 'all') q.set('state', state)
  if (repo) q.set('repo', repo)
  if (before && before > 0) q.set('before', String(before))
  const s = q.toString()
  return s ? `/ai/reviews?${s}` : '/ai/reviews'
}

function AIReviews({ data, env }: PageProps<Data>) {
  const t = useT()
  const admin = env.Session?.Admin === true
  useLive(data.Runs.some((r) => isOpenAIReview(r.State)))
  return (
    <>
      <PageHeader title={t('nav.aiReviews')} description={t('aiReviews.description')} />
      {admin && data.Repos.length > 0 && (
        <Box className={css.triggerBox}>
          <BoxHeader title={t('aiReviews.triggerTitle')} />
          <BoxRow>
            <Form action="/ai/reviews/trigger" className={css.triggerForm} aria-label={t('aiReviews.triggerTitle')}>
              <FormControl required>
                <FormControl.Label>{t('aiReviews.repo')}</FormControl.Label>
                <Select name="repo" defaultValue={data.Repo || data.Repos[0]}>
                  {data.Repos.map((r) => (
                    <Select.Option key={r} value={r}>
                      {r}
                    </Select.Option>
                  ))}
                </Select>
              </FormControl>
              <FormControl>
                <FormControl.Label>{t('aiReviews.pr')}</FormControl.Label>
                <TextInput name="pr" inputMode="numeric" pattern="#?[0-9]*" placeholder={t('aiReviews.prPlaceholder')} />
              </FormControl>
              <FormControl>
                <FormControl.Label>{t('aiReviews.ref')}</FormControl.Label>
                <TextInput name="ref" placeholder={t('aiReviews.refPlaceholder')} />
              </FormControl>
              <SubmitButton variant="primary">{t('aiReviews.triggerButton')}</SubmitButton>
            </Form>
          </BoxRow>
        </Box>
      )}
      <div className={css.filters}>
        <ActionMenu>
          <ActionMenu.Button>{t('aiReviews.filterState', { state: aiStateLabel(t, data.State || 'all') })}</ActionMenu.Button>
          <ActionMenu.Overlay>
            <ActionList selectionVariant="single">
              {states.map((st) => (
                <ActionList.LinkItem key={st} href={listURL(st, data.Repo)} active={data.State === st}>
                  {aiStateLabel(t, st)}
                </ActionList.LinkItem>
              ))}
            </ActionList>
          </ActionMenu.Overlay>
        </ActionMenu>
        <ActionMenu>
          <ActionMenu.Button>{t('aiReviews.filterRepo', { repo: data.Repo || t('aiReview.state.all') })}</ActionMenu.Button>
          <ActionMenu.Overlay>
            <ActionList selectionVariant="single">
              <ActionList.LinkItem href={listURL(data.State, '')} active={!data.Repo}>
                {t('aiReview.state.all')}
              </ActionList.LinkItem>
              {data.Repos.map((repo) => (
                <ActionList.LinkItem key={repo} href={listURL(data.State, repo)} active={data.Repo === repo}>
                  {repo}
                </ActionList.LinkItem>
              ))}
            </ActionList>
          </ActionMenu.Overlay>
        </ActionMenu>
      </div>
      <Box>
        {data.Runs.length > 0 ? (
          <ul className={css.list} aria-label={t('aiReviews.listLabel')}>
            {data.Runs.map((run) => (
              <BoxRow key={run.ID} as="li">
                <div className={css.row}>
                  <div>
                    <a href={`/ai/reviews/${run.ID}`}>
                      <strong>
                        {run.Repo} #{run.ID}
                      </strong>
                    </a>{' '}
                    <Label variant={aiStateTone(run.State)}>{aiStateLabel(t, run.State)}</Label>{' '}
                    {run.Verdict && <Label>{aiVerdictLabel(t, run.Verdict)}</Label>}
                    <div className={css.meta}>
                      {run.PRNumber > 0 ? `PR #${run.PRNumber}` : run.HeadRef} · {run.HeadSHA.slice(0, 8)} · {run.Provider}
                      {run.Model ? ` (${run.Model})` : ''}
                    </div>
                  </div>
                  <div className={css.time}>
                    <Ago t={run.CreatedAt} fallback={run.CreatedAt} />
                  </div>
                </div>
              </BoxRow>
            ))}
          </ul>
        ) : (
          <EmptyState icon={ShieldCheckIcon} title={t('aiReviews.emptyTitle')}>
            {t('aiReviews.emptyText')}
          </EmptyState>
        )}
      </Box>
      {data.NextBefore > 0 && (
        <div className={css.pagination}>
          <LinkButton href={listURL(data.State, data.Repo, data.NextBefore)}>{t('aiReviews.nextPage')}</LinkButton>
        </div>
      )}
    </>
  )
}

export default definePage(schema, AIReviews)
