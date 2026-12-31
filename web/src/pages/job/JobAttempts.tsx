import { CounterLabel, Label, Link } from '@primer/react'
import { useState } from 'react'
import { Box, BoxBody, BoxFooter, BoxHeader, BoxRow } from '../../components/Box'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { StatusIcon } from '../../components/StatusIcon'
import { Duration, secondMs, useNow } from '../../components/Time'
import { useLocale, useT } from '../../i18n/locale'
import { dur, labelVariant, outcome, outcomeTone, size } from '../../lib/format'
import type { Attempt, JobPage } from './schema'
import css from '../job.module.css'

const cacheHitOrder = ['git', 'image', 'runtime', 'toolcache'] as const

function formatPhaseMs(ms: number | null | undefined): string {
  if (!ms || ms <= 0) return '—'
  if (ms < 1000) return `${ms}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`
  return `${Math.floor(ms / 60_000)}m${Math.floor((ms % 60_000) / 1000)}s`
}

function orderedCacheHits(hits: Record<string, boolean> | null | undefined): [string, boolean][] {
  if (!hits) return []
  const entries: [string, boolean][] = []
  const seen = new Set<string>()
  for (const k of cacheHitOrder) {
    if (Object.hasOwn(hits, k)) {
      entries.push([k, Boolean(hits[k])])
      seen.add(k)
    }
  }
  for (const k of Object.keys(hits).sort()) {
    if (!seen.has(k)) entries.push([k, Boolean(hits[k])])
  }
  return entries
}

function AttemptRow({ a, jobID, viewing }: { a: Attempt; jobID: number; viewing: boolean }) {
  const t = useT()
  const { locale } = useLocale()
  const tone = outcomeTone(a.Outcome)
  const meta = [a.ExitCode !== null ? t('job.attemptExit', { code: a.ExitCode }) : '', a.ErrorClass].filter(Boolean)
  const hasPhases = (a.PrepareMS ?? 0) > 0 || (a.StepMS ?? 0) > 0 || (a.UploadMS ?? 0) > 0
  const peakMem = a.PeakMemoryBytes ?? 0
  const cacheEntries = orderedCacheHits(a.CacheHits)
  const hasProfile = hasPhases || peakMem > 0 || cacheEntries.length > 0

  return (
    <BoxRow className={`${css.attempt ?? ''} ${viewing ? (css.attemptViewing ?? '') : ''}`} aria-current={viewing ? 'true' : undefined}>
      <StatusIcon state={a.Outcome || 'running'} tone={tone} label={outcome(a.Outcome, locale)} />
      <div className={css.attemptMain}>
        <div className={css.attemptTitle}>
          <strong>{t('job.attemptN', { n: a.N })}</strong>
          <Label variant={labelVariant(tone)} title={a.Outcome}>
            {outcome(a.Outcome, locale)}
          </Label>
          {a.OOMKilled && <Label variant="danger">{t('job.attemptOOM')}</Label>}
          {a.Current && <Label variant="accent">{t('job.attemptCurrent')}</Label>}
        </div>
        <p className={css.attemptMeta}>
          {a.Runner ? (
            <Link href={`/runners/detail/${encodeURIComponent(a.Runner)}`}>{a.Runner}</Link>
          ) : (
            '—'
          )}
          {t('list.separator')}
          <Duration start={a.Started} end={a.Finished} />
          {meta.map((m) => t('list.separator') + m).join('')}
          <span className={css.attemptTechMeta}>
            <code>
              #{a.ID} · epoch {a.Epoch}
            </code>
          </span>
        </p>
        {a.Message && <p className={css.attemptMsg}>{a.Message}</p>}
        {hasProfile && (
          <div className={css.attemptProfile}>
            {hasPhases && (
              <span className="num">
                {t('job.attemptPhases', {
                  prepare: formatPhaseMs(a.PrepareMS),
                  step: formatPhaseMs(a.StepMS),
                  upload: formatPhaseMs(a.UploadMS),
                })}
              </span>
            )}
            {peakMem > 0 && <span className="num">{t('job.attemptPeakMemory', { size: size(peakMem) })}</span>}
            {cacheEntries.length > 0 && (
              <span className={css.attemptCacheList}>
                {cacheEntries.map(([kind, hit]) => (
                  <Label key={kind} variant={hit ? 'success' : 'secondary'}>
                    {t(hit ? 'job.cacheHit' : 'job.cacheMiss', { kind })}
                  </Label>
                ))}
              </span>
            )}
          </div>
        )}
      </div>
      <div className={css.attemptAction}>
        {viewing ? (
          <span className={css.muted}>{t('job.attemptViewing')}</span>
        ) : (
          <Link href={`/jobs/${jobID}?attempt=${a.ID}`}>{t('job.attemptViewLog')}</Link>
        )}
      </div>
    </BoxRow>
  )
}

export function JobAttempts({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  const now = useNow(secondMs, false)
  const single = p.Attempts.length === 1 ? p.Attempts[0] : undefined
  const singleSucceeded = Boolean(single && single.Outcome === 'succeeded' && !single.OOMKilled && !p.Viewing)
  const [open, setOpen] = useState(!singleSucceeded)

  if (p.Attempts.length === 0 && (p.Terminal || p.Publish)) return null

  if (single && singleSucceeded) {
    const cacheEntries = orderedCacheHits(single.CacheHits)
    const hitCount = cacheEntries.filter(([, hit]) => hit).length
    const summaryParts = [
      single.Runner,
      single.Started > 0 ? dur(single.Started, single.Finished, now, locale) : '',
      single.PeakMemoryBytes && single.PeakMemoryBytes > 0 ? t('job.attemptPeakMemory', { size: size(single.PeakMemoryBytes) }) : '',
      cacheEntries.length > 0 ? t('job.attemptCacheSummary', { hits: hitCount, total: cacheEntries.length }) : '',
    ].filter(Boolean)

    return (
      <CollapsibleGroup
        title={t('job.attempts')}
        count={1}
        summary={summaryParts.join(' · ')}
        chips={<Label variant="success">{outcome(single.Outcome, locale)}</Label>}
        open={open}
        onToggle={() => setOpen((v) => !v)}
        label={t('job.attempts')}
      >
        <AttemptRow a={single} jobID={p.Job.ID} viewing={single.ID === p.Attempt} />
        <BoxFooter className={css.footNote}>{t('job.attemptsNote')}</BoxFooter>
      </CollapsibleGroup>
    )
  }

  return (
    <Box as="section" aria-labelledby="attempts-h">
      <BoxHeader
        title={
          <>
            {t('job.attempts')} {p.Attempts.length > 0 && <CounterLabel>{p.Attempts.length}</CounterLabel>}
          </>
        }
        id="attempts-h"
      />
      {p.Attempts.length === 0 ? (
        <BoxBody>
          <p className={css.emptyText}>{t('job.attemptsEmpty')}</p>
        </BoxBody>
      ) : (
        <>
          {p.Attempts.map((a) => (
            <AttemptRow key={a.ID} a={a} jobID={p.Job.ID} viewing={a.ID === p.Attempt} />
          ))}
          <BoxFooter className={css.footNote}>{t('job.attemptsNote')}</BoxFooter>
        </>
      )}
    </Box>
  )
}
