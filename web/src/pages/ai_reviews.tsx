import { ShieldCheckIcon } from '@primer/octicons-react'
import { ActionList, ActionMenu, Label } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Box, BoxRow } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { PageHeader } from '../components/PageHeader'
import { useT } from '../i18n/locale'
import { list } from '../lib/envelope'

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
  Runs: list(aiReviewViewSchema),
})

type Data = z.infer<typeof schema>

const states = ['all', 'active', 'succeeded', 'failed', 'cancelled'] as const

function stateTone(state: string): 'default' | 'accent' | 'success' | 'danger' | 'attention' {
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

function AIReviews({ data }: PageProps<Data>) {
  const t = useT()
  return (
    <>
      <PageHeader title={t('nav.aiReviews')} description={t('aiReviews.description')} />
      <div style={{ marginBottom: 12 }}>
        <ActionMenu>
          <ActionMenu.Button>{t('aiReviews.filterState', { state: data.State || 'all' })}</ActionMenu.Button>
          <ActionMenu.Overlay>
            <ActionList selectionVariant="single">
              {states.map((st) => (
                <ActionList.LinkItem
                  key={st}
                  href={st === 'all' ? '/ai/reviews' : `/ai/reviews?state=${encodeURIComponent(st)}`}
                  active={data.State === st}
                >
                  {st}
                </ActionList.LinkItem>
              ))}
            </ActionList>
          </ActionMenu.Overlay>
        </ActionMenu>
      </div>
      <Box>
        {data.Runs.length > 0 ? (
          <ul style={{ listStyle: 'none', margin: 0, padding: 0 }} aria-label={t('aiReviews.listLabel')}>
            {data.Runs.map((run) => (
              <BoxRow key={run.ID} as="li">
                <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 12 }}>
                  <div>
                    <a href={`/ai/reviews/${run.ID}`}>
                      <strong>
                        {run.Repo} #{run.ID}
                      </strong>
                    </a>{' '}
                    <Label variant={stateTone(run.State)}>{run.State}</Label>{' '}
                    {run.Verdict && <Label>{run.Verdict}</Label>}
                    <div style={{ fontSize: 12, opacity: 0.75, marginTop: 4 }}>
                      {run.PRNumber > 0 ? `PR #${run.PRNumber}` : run.HeadRef} · {run.HeadSHA.slice(0, 8)} · {run.Provider}
                      {run.Model ? ` (${run.Model})` : ''}
                    </div>
                  </div>
                  <div style={{ fontSize: 12, opacity: 0.75 }}>{run.CreatedAt}</div>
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
    </>
  )
}

export default definePage(schema, AIReviews)
