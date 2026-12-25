import { Label, LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Box, BoxRow } from '../components/Box'
import { Form, SubmitButton } from '../components/Form'
import { PageHeader } from '../components/PageHeader'
import { useT } from '../i18n/locale'
import { list } from '../lib/envelope'
import { aiReviewViewSchema } from './ai_reviews'

const attemptSchema = z.object({
  ID: z.number(),
  Number: z.number(),
  Epoch: z.number(),
  Phase: z.string(),
  SessionID: z.string(),
  SessionURL: z.string(),
  OutcomeReason: z.string(),
  Verdict: z.string(),
  StartedAt: z.string(),
  FinishedAt: z.string(),
})

const schema = z.object({
  Run: aiReviewViewSchema,
  Attempts: list(attemptSchema),
})

type Data = z.infer<typeof schema>

function isOpen(state: string): boolean {
  return state === 'debouncing' || state === 'waiting_ci' || state === 'ready' || state === 'running'
}

function AIReviewDetail({ data, env }: PageProps<Data>) {
  const t = useT()
  const r = data.Run
  const admin = env.Session?.Admin === true
  return (
    <>
      <PageHeader
        title={t('aiReview.pageTitle', { id: r.ID })}
        description={`${r.Repo} · ${r.Provider}${r.Model ? ` (${r.Model})` : ''} · ${r.HeadSHA.slice(0, 12)}`}
        actions={
          <div style={{ display: 'flex', gap: 8 }}>
            <LinkButton href="/ai/reviews">{t('aiReview.back')}</LinkButton>
            {admin && isOpen(r.State) && (
              <Form action={`/ai/reviews/${r.ID}/cancel`}>
                <SubmitButton variant="danger">{t('aiReview.cancel')}</SubmitButton>
              </Form>
            )}
            {admin && !isOpen(r.State) && (
              <Form action={`/ai/reviews/${r.ID}/rerun`}>
                <SubmitButton variant="primary">{t('aiReview.rerun')}</SubmitButton>
              </Form>
            )}
          </div>
        }
      />
      <Box>
        <BoxRow>
          <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(180px, 1fr))', gap: 12 }}>
            <div>
              <strong>{t('aiReview.state')}</strong>
              <div>
                <Label>{r.State}</Label>
              </div>
            </div>
            <div>
              <strong>{t('aiReview.verdict')}</strong>
              <div>{r.Verdict || '-'}</div>
            </div>
            <div>
              <strong>{t('aiReview.rulesCommit')}</strong>
              <div>
                <code>{r.RulesCommit ? r.RulesCommit.slice(0, 12) : '-'}</code>
              </div>
            </div>
            <div>
              <strong>{t('aiReview.epoch')}</strong>
              <div>{r.Epoch}</div>
            </div>
          </div>
          {r.ConfigError && (
            <p style={{ marginTop: 12 }}>
              <strong>{t('aiReview.configError')}</strong>: {r.ConfigError}
            </p>
          )}
          {r.StateReason && (
            <p style={{ marginTop: 12 }}>
              <strong>{t('aiReview.reason')}</strong>: {r.StateReason}
            </p>
          )}
          {r.ReviewURL && (
            <p style={{ marginTop: 12 }}>
              <a href={r.ReviewURL} target="_blank" rel="noreferrer">
                {t('aiReview.prReviewLink')}
              </a>
            </p>
          )}
        </BoxRow>
        {r.SummaryMarkdown && (
          <BoxRow>
            <h2 style={{ fontSize: 16, marginTop: 0 }}>{t('aiReview.summary')}</h2>
            <pre style={{ whiteSpace: 'pre-wrap', fontFamily: 'inherit', margin: 0 }}>{r.SummaryMarkdown}</pre>
          </BoxRow>
        )}
      </Box>
      <h2 style={{ fontSize: 16, margin: '20px 0 8px' }}>{t('aiReview.attempts')}</h2>
      <Box>
        {data.Attempts.length > 0 ? (
          <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
            {data.Attempts.map((a) => (
              <BoxRow key={a.ID} as="li">
                <div>
                  <strong>
                    #{a.Number} (epoch {a.Epoch})
                  </strong>{' '}
                  <Label>{a.Phase}</Label>
                  {a.SessionID && (
                    <span>
                      {' '}
                      ·{' '}
                      {a.SessionURL ? (
                        <a href={a.SessionURL} target="_blank" rel="noreferrer">
                          {a.SessionID}
                        </a>
                      ) : (
                        <code>{a.SessionID}</code>
                      )}
                    </span>
                  )}
                  {a.OutcomeReason && <div style={{ fontSize: 12, opacity: 0.75 }}>{a.OutcomeReason}</div>}
                </div>
              </BoxRow>
            ))}
          </ul>
        ) : (
          <BoxRow>{t('aiReview.noAttempts')}</BoxRow>
        )}
      </Box>
    </>
  )
}

export default definePage(schema, AIReviewDetail)
