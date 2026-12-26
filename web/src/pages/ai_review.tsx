import { Label, LinkButton } from '@primer/react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useLive } from '../app/live'
import { Box, BoxRow } from '../components/Box'
import { ConfirmForm, Form, SubmitButton } from '../components/Form'
import { PageHeader } from '../components/PageHeader'
import { Ago } from '../components/Time'
import { useT } from '../i18n/locale'
import type { MsgKey } from '../i18n/messages'
import { isWebURL } from '../lib/api'
import { list } from '../lib/envelope'
import css from './ai_reviews.module.css'
import { aiReviewViewSchema, aiStateLabel, aiStateTone, aiVerdictLabel, isOpenAIReview } from './ai_reviews'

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

const findingSchema = z.object({
  severity: z.string().optional(),
  evidence: z.string().optional(),
  title: z.string().optional(),
  path: z.string().optional(),
  line: z.number().optional(),
  impact: z.string().optional(),
  fix: z.string().optional(),
})

const reportSchema = z.object({
  findings: z.array(findingSchema).optional(),
})

const schema = z.object({
  Run: aiReviewViewSchema,
  Attempts: list(attemptSchema),
  CanRerun: z.boolean(),
})

type Data = z.infer<typeof schema>

const phaseLabelKeys: Record<string, MsgKey> = {
  starting: 'aiReview.phase.starting',
  running: 'aiReview.phase.running',
  succeeded: 'aiReview.phase.succeeded',
  failed: 'aiReview.phase.failed',
  timed_out: 'aiReview.phase.timed_out',
  cancelled: 'aiReview.phase.cancelled',
}

const reviewStateLabelKeys: Record<string, MsgKey> = {
  pending: 'aiReview.reviewState.pending',
  publishing: 'aiReview.reviewState.publishing',
  published: 'aiReview.reviewState.published',
  unknown: 'aiReview.reviewState.unknown',
}

function severityTone(sev: string | undefined): 'default' | 'danger' | 'attention' | 'accent' {
  switch (sev) {
    case 'P0':
    case 'P1':
    case 'critical':
    case 'high':
      return 'danger'
    case 'P2':
    case 'medium':
      return 'attention'
    case 'P3':
    case 'low':
      return 'accent'
    default:
      return 'default'
  }
}

function AIReviewDetail({ data, env }: PageProps<Data>) {
  const t = useT()
  const r = data.Run
  const admin = env.Session?.Admin === true
  const open = isOpenAIReview(r.State)
  useLive(open || r.ReviewState === 'pending' || r.ReviewState === 'publishing')
  const parsedReport = reportSchema.safeParse(r.Report)
  const findings = parsedReport.success ? (parsedReport.data.findings ?? []) : []
  const reviewStateKey = r.ReviewState ? reviewStateLabelKeys[r.ReviewState] : undefined
  const canReconcile = admin && (r.ReviewState === 'unknown' || r.ReviewState === 'publishing')

  return (
    <>
      <PageHeader
        title={t('aiReview.pageTitle', { id: r.ID })}
        description={`${r.Repo} · ${r.Provider}${r.Model ? ` (${r.Model})` : ''} · ${r.HeadSHA.slice(0, 12)}`}
        actions={
          <div className={css.actions}>
            <LinkButton href="/ai/reviews">{t('aiReview.back')}</LinkButton>
            {canReconcile && (
              <>
                <Form action={`/ai/reviews/${r.ID}/reconcile`}>
                  <input type="hidden" name="action" value="recheck" />
                  <SubmitButton>{t('aiReview.recheck')}</SubmitButton>
                </Form>
                <ConfirmForm
                  action={`/ai/reviews/${r.ID}/reconcile`}
                  fields={{ action: 'republish' }}
                  button={t('aiReview.republish')}
                  title={t('aiReview.republishConfirmTitle', { id: r.ID })}
                  confirmLabel={t('aiReview.republishConfirmButton')}
                  danger
                >
                  {t('aiReview.republishConfirmBody')}
                </ConfirmForm>
              </>
            )}
            {admin && open && (
              <ConfirmForm
                action={`/ai/reviews/${r.ID}/cancel`}
                button={t('aiReview.cancel')}
                buttonProps={{ variant: 'danger' }}
                title={t('aiReview.cancelConfirmTitle', { id: r.ID })}
                confirmLabel={t('aiReview.cancelConfirmButton')}
                danger
              >
                {t('aiReview.cancelConfirmBody')}
              </ConfirmForm>
            )}
            {admin && data.CanRerun && (
              <ConfirmForm
                action={`/ai/reviews/${r.ID}/rerun`}
                button={t('aiReview.rerun')}
                buttonProps={{ variant: 'primary' }}
                title={t('aiReview.rerunConfirmTitle', { id: r.ID })}
                confirmLabel={t('aiReview.rerunConfirmButton')}
                danger={false}
              >
                {t('aiReview.rerunConfirmBody')}
              </ConfirmForm>
            )}
          </div>
        }
      />
      <Box>
        <BoxRow>
          <div className={css.summaryGrid}>
            <div>
              <strong>{t('aiReview.state')}</strong>
              <div>
                <Label variant={aiStateTone(r.State)}>{aiStateLabel(t, r.State)}</Label>
              </div>
            </div>
            <div>
              <strong>{t('aiReview.verdict')}</strong>
              <div>{r.Verdict ? aiVerdictLabel(t, r.Verdict) : '-'}</div>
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
            {r.ReviewState && (
              <div>
                <strong>{t('aiReview.reviewState')}</strong>
                <div>{reviewStateKey ? t(reviewStateKey) : r.ReviewState}</div>
              </div>
            )}
          </div>
          {r.ConfigError && (
            <p className={css.detailNote}>
              <strong>{t('aiReview.configError')}</strong>: {r.ConfigError}
            </p>
          )}
          {r.StateReason && (
            <p className={css.detailNote}>
              <strong>{t('aiReview.reason')}</strong>: {r.StateReason}
            </p>
          )}
          {r.ReviewURL && isWebURL(r.ReviewURL) && (
            <p className={css.detailNote}>
              <a href={r.ReviewURL} target="_blank" rel="noreferrer">
                {t('aiReview.prReviewLink')}
              </a>
            </p>
          )}
        </BoxRow>
        {findings.length > 0 && (
          <BoxRow>
            <h2 className={css.sectionHeading}>{t('aiReview.findings', { count: findings.length })}</h2>
            <ul className={css.findingsList}>
              {findings.map((f, idx) => (
                <li key={`${f.path ?? 'finding'}-${f.line ?? idx}-${f.title ?? ''}`}>
                  <div className={css.findingHeader}>
                    {f.severity && <Label variant={severityTone(f.severity)}>{f.severity}</Label>}
                    {f.evidence && <Label>{f.evidence}</Label>}
                    <strong>{f.title || '-'}</strong>
                    {f.path && (
                      <code className={css.findingPath}>
                        {f.path}
                        {f.line && f.line > 0 ? `:${f.line}` : ''}
                      </code>
                    )}
                  </div>
                  {f.impact && <div className={css.findingImpact}>{f.impact}</div>}
                  {f.fix && <div className={css.findingFix}>{f.fix}</div>}
                </li>
              ))}
            </ul>
          </BoxRow>
        )}
        {r.SummaryMarkdown && (
          <BoxRow>
            <h2 className={css.sectionHeading}>{t('aiReview.summary')}</h2>
            <pre className={css.summaryText}>{r.SummaryMarkdown}</pre>
          </BoxRow>
        )}
      </Box>
      <h2 className={css.outerHeading}>{t('aiReview.attempts')}</h2>
      <Box>
        {data.Attempts.length > 0 ? (
          <ul className={css.list}>
            {data.Attempts.map((a) => {
              const phaseKey = phaseLabelKeys[a.Phase]
              return (
                <BoxRow key={a.ID} as="li">
                  <div className={css.row}>
                    <div>
                      <strong>
                        #{a.Number} (epoch {a.Epoch})
                      </strong>{' '}
                      <Label>{phaseKey ? t(phaseKey) : a.Phase}</Label>
                      {a.SessionID && (
                        <span>
                          {' '}
                          ·{' '}
                          {a.SessionURL && isWebURL(a.SessionURL) ? (
                            <a href={a.SessionURL} target="_blank" rel="noreferrer">
                              {a.SessionID}
                            </a>
                          ) : (
                            <code>{a.SessionID}</code>
                          )}
                        </span>
                      )}
                      {a.OutcomeReason && <div className={css.meta}>{a.OutcomeReason}</div>}
                    </div>
                    <div className={css.time}>
                      <Ago t={a.StartedAt} fallback={a.StartedAt} />
                    </div>
                  </div>
                </BoxRow>
              )
            })}
          </ul>
        ) : (
          <BoxRow>{t('aiReview.noAttempts')}</BoxRow>
        )}
      </Box>
    </>
  )
}

export default definePage(schema, AIReviewDetail)
