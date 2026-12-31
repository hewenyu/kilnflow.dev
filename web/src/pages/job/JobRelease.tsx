import { Label, Link } from '@primer/react'
import type { ReactNode } from 'react'
import { Box, BoxBody, BoxHeader, BoxRow } from '../../components/Box'
import { Callout } from '../../components/Callout'
import { StatusIcon } from '../../components/StatusIcon'
import { useLocale, useT } from '../../i18n/locale'
import { isWebURL } from '../../lib/api'
import { labelVariant, releaseState, stateTone, targetKind, targetState, targetTone } from '../../lib/format'
import {
  githubDetailOf,
  imageDetailOf,
  legacyProgressOf,
  npmDetailOf,
  uploadDetailOf,
  type Release,
  type ReleaseTarget,
} from './schema'
import css from '../job.module.css'

function ExternalLink({ href, children }: { href: string; children: ReactNode }) {
  if (!isWebURL(href)) return <span className={css.wrap}>{children}</span>
  return (
    <Link href={href} rel="noreferrer">
      {children}
    </Link>
  )
}

function TargetResult({ target: t }: { target: ReleaseTarget }) {
  const tr = useT()
  switch (t.Kind) {
    case 'github': {
      const d = githubDetailOf(t.Detail)
      return (
        <>
          {d.html_url && <ExternalLink href={d.html_url}>{d.html_url}</ExternalLink>}
          {d.draft && <span className={css.muted}>{tr('job.releaseDraft')}</span>}
        </>
      )
    }
    case 'image': {
      const d = imageDetailOf(t.Detail)
      return (
        <>
          {d.digest && <code className={css.wrap}>{d.digest}</code>}
          {d.tags && d.tags.length > 0 && <span> {tr('job.releaseTags', { tags: d.tags.join(tr('list.enum')) })}</span>}
        </>
      )
    }
    case 'upload': {
      const d = uploadDetailOf(t.Detail)
      return (
        <>
          {d.previous && <span className={css.muted}>{tr('job.uploadPrevious')}</span>}
          {t.State === 'committed' && d.latest && <span className={css.muted}>{tr('job.uploadLatest')}</span>}
          {t.State === 'committed' &&
            d.assets?.map((a, idx) => (
              <span key={`${idx}:${a.name}`} className={css.asset}>
                {a.url ? <ExternalLink href={a.url}>{a.name}</ExternalLink> : <span className={css.wrap}>{a.name}</span>}
              </span>
            ))}
        </>
      )
    }
    case 'npm': {
      const d = npmDetailOf(t.Detail)
      const pkg = d.package && d.version ? `${d.package}@${d.version}` : ''
      return (
        <>
          {t.State === 'committed' && pkg && (
            <span>
              {t.URL ? (
                <ExternalLink href={t.URL}>
                  <code>{pkg}</code>
                </ExternalLink>
              ) : (
                <code>{pkg}</code>
              )}
              {d.dist_tag && (
                <>
                  {' '}
                  · dist-tag <code>{d.dist_tag}</code>
                </>
              )}
              {d.access && ` · ${tr('job.npmAccess', { access: d.access })}`}
            </span>
          )}
          {d.previous && <span className={`${css.muted} ${css.block}`}>{tr('job.npmPrevious')}</span>}
        </>
      )
    }
    default:
      return null
  }
}

function targetSortRank(state: string): number {
  const tone = targetTone(state)
  if (tone === 'bad') return 0
  if (state !== 'committed') return 1
  return 2
}

export function JobRelease({ release }: { release: Release | null }) {
  const t = useT()
  const { locale } = useLocale()
  if (!release) {
    return (
      <Box as="section" aria-labelledby="release-h">
        <BoxHeader title={t('job.logNotePublish')} id="release-h" />
        <BoxBody>
          <p className={css.emptyText}>{t('job.releaseNotStarted')}</p>
        </BoxBody>
      </Box>
    )
  }

  const legacy = release.Targets.length === 0 ? legacyProgressOf(release.Progress) : null
  const orderedTargets = release.Targets.map((target, idx) => ({ target, idx })).sort(
    (a, b) => targetSortRank(a.target.State) - targetSortRank(b.target.State) || a.idx - b.idx,
  )
  const committedCount = release.Targets.filter((x) => x.State === 'committed').length
  const failedTargets = release.Targets.filter((x) => targetTone(x.State) === 'bad')

  return (
    <Box as="section" aria-labelledby="release-h">
      <BoxHeader title={t('job.logNotePublish')} id="release-h">
        <div className={css.releaseHeaderMeta}>
          {release.Targets.length > 0 && (
            <span className={`${css.muted ?? ''} num`}>
              {t('job.releaseCommitted', { committed: committedCount, total: release.Targets.length })}
            </span>
          )}
          {failedTargets.length > 0 && (
            <Label variant="danger">{t('job.releaseFailedCount', { count: failedTargets.length })}</Label>
          )}
          <Label variant={labelVariant(stateTone(release.State))} title={release.State}>
            {releaseState(release.State, locale)}
          </Label>
        </div>
      </BoxHeader>

      {failedTargets.length > 0 && (
        <BoxBody className={css.releaseAlertBody}>
          <Callout tone="critical" title={t('job.releaseFailedBanner', { count: failedTargets.length })}>
            {failedTargets.map((x) => x.Name).join(t('list.enum'))}
          </Callout>
        </BoxBody>
      )}

      <BoxBody>
        <dl className={css.kv}>
          <dt>{t('job.releaseTarget')}</dt>
          <dd className={css.wrap}>{release.Target}</dd>
          <dt>tag</dt>
          <dd>
            <code>{release.Tag}</code>
          </dd>
          <dt>{t('job.releaseStage')}</dt>
          <dd>
            <code>{release.Stage}</code>
          </dd>
          {legacy?.html_url && (
            <>
              <dt>Release</dt>
              <dd className={css.wrap}>
                <ExternalLink href={legacy.html_url}>{legacy.html_url}</ExternalLink>
              </dd>
            </>
          )}
          {legacy?.images?.map((i) => (
            <div key={i.name + i.digest} className={css.kvRow}>
              <dt>{t('job.releaseImage')}</dt>
              <dd className={css.wrap}>
                <code>
                  {i.name}@{i.digest}
                </code>
                {i.tags && i.tags.length > 0 && ` ${t('job.releaseTags', { tags: i.tags.join(t('list.enum')) })}`}
              </dd>
            </div>
          ))}
          {release.Error && (
            <>
              <dt>{t('job.releaseError')}</dt>
              <dd className={`${css.wrap} ${css.bad}`}>{release.Error}</dd>
            </>
          )}
        </dl>
      </BoxBody>

      {orderedTargets.map(({ target: x }) => (
        <BoxRow key={`${x.Kind}:${x.Name}`} className={css.target}>
          <StatusIcon state={x.State} tone={targetTone(x.State)} label={targetState(x.State, locale)} />
          <div className={css.targetMain}>
            <div className={css.targetName}>
              <strong>{x.Name}</strong>
              <span className={css.muted}>{targetKind(x.Kind, locale)}</span>
              <Label variant={labelVariant(targetTone(x.State))} title={x.State}>
                {targetState(x.State, locale)}
              </Label>
            </div>
            {x.Kind === 'upload' && x.Name !== x.Target && (
              <code className={`${css.muted ?? ''} ${css.wrap ?? ''}`}>{x.Target}</code>
            )}
            {x.Error && <p className={css.targetError}>{x.Error}</p>}
            <div className={css.targetResult}>
              <TargetResult target={x} />
            </div>
          </div>
        </BoxRow>
      ))}
    </Box>
  )
}
