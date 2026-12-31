import { Label } from '@primer/react'
import type { AttentionItem } from '../../components/AttentionBox'
import { Form, SubmitButton } from '../../components/Form'
import { Msg, useT } from '../../i18n/locale'
import type { MsgKey } from '../../i18n/messages'
import { short } from '../../lib/format'
import type { AttentionRecord } from './metrics'
import type { AutoTag, MergeQueueData } from './schema'
import css from './merge_queue.module.css'

export const removals: Readonly<Record<string, { text: MsgKey; variant: 'attention' }>> = {
  conflict_author: { text: 'mergeQueue.removalAuthor', variant: 'attention' },
}

export const autoTagStates: Readonly<
  Record<string, { text: MsgKey; variant: 'secondary' | 'accent' | 'success' | 'attention' | 'danger' }>
> = {
  pending: { text: 'autoTagState.pending', variant: 'secondary' },
  tagging: { text: 'autoTagState.tagging', variant: 'accent' },
  tagged: { text: 'autoTagState.tagged', variant: 'accent' },
  planned: { text: 'autoTagState.planned', variant: 'success' },
  skipped: { text: 'autoTagState.skipped', variant: 'attention' },
  failed: { text: 'autoTagState.failed', variant: 'danger' },
}

export function toneClass(tone: string): string | undefined {
  if (tone === 'bad') return css.dangerText
  if (tone === 'warn') return css.warnText
  return undefined
}

export function PRLink({ data, repo, pr }: { data: MergeQueueData; repo: string; pr: number }) {
  if (!data.GitHub) return <b>#{pr}</b>
  return (
    <a href={`${data.GitHub}/${repo}/pull/${pr}`} rel="noreferrer" className={css.pr}>
      #{pr}
    </a>
  )
}

export function Commit({ data, repo, sha, label }: { data: MergeQueueData; repo: string; sha: string; label: string }) {
  if (!sha) return null
  return data.GitHub ? (
    <a href={`${data.GitHub}/${repo}/commit/${sha}`} rel="noreferrer" className="mono" title={`${label} ${sha}`}>
      {short(sha)}
    </a>
  ) : (
    <code title={`${label} ${sha}`}>{short(sha)}</code>
  )
}

export function AutoTagTitle({ data, repo, tag }: { data: MergeQueueData; repo: string; tag: AutoTag }) {
  const t = useT()
  if (!tag.Tag) return <span className={css.muted}>{t('mergeQueue.noVersion')}</span>
  if (data.GitHub && (tag.State === 'tagged' || tag.State === 'planned')) {
    return (
      <a
        href={`${data.GitHub}/${repo}/releases/tag/${encodeURIComponent(tag.Tag)}`}
        rel="noreferrer"
        className={`mono ${css.pr ?? ''}`}
      >
        {tag.Tag}
      </a>
    )
  }
  return <b className="mono">{tag.Tag}</b>
}

export function IssueResolveActions({ repo, pr }: { repo: string; pr: number }) {
  const t = useT()
  return (
    <div className={css.inlineActions}>
      <Form action="/merge-queue/issues/resolve" aria-label={t('mergeQueue.issuesRetryLabel', { repo, pr })}>
        <input type="hidden" name="repo" value={repo} />
        <input type="hidden" name="pr" value={String(pr)} />
        <input type="hidden" name="action" value="retry" />
        <SubmitButton size="small">{t('mergeQueue.issuesRetry')}</SubmitButton>
      </Form>
      <Form action="/merge-queue/issues/resolve" aria-label={t('mergeQueue.issuesDismissLabel', { repo, pr })}>
        <input type="hidden" name="repo" value={repo} />
        <input type="hidden" name="pr" value={String(pr)} />
        <input type="hidden" name="action" value="dismiss" />
        <SubmitButton size="small">{t('mergeQueue.issuesDismiss')}</SubmitButton>
      </Form>
    </div>
  )
}

export function AutoTagRetryForm({ repo, sha }: { repo: string; sha: string }) {
  const t = useT()
  return (
    <Form action="/merge-queue/autotag/retry" aria-label={t('mergeQueue.retryLabel', { sha: sha.slice(0, 7) })}>
      <input type="hidden" name="repo" value={repo} />
      <input type="hidden" name="sha" value={sha} />
      <SubmitButton size="small">{t('mergeQueue.retry')}</SubmitButton>
    </Form>
  )
}

export function buildAttentionItems(
  records: readonly AttentionRecord[],
  data: MergeQueueData,
  admin: boolean,
  t: ReturnType<typeof useT>,
): AttentionItem[] {
  const showRepo = !data.Repo && data.Queues.length > 1

  return records.map((rec): AttentionItem => {
    if (rec.kind === 'autotag_failed') {
      const { tag, repo, repoURL } = rec
      return {
        key: rec.key,
        severity: 'danger',
        badge: t('mergeQueue.attentionAutoTagBadge'),
        title: (
          <span className={css.attentionTitleRow}>
            {showRepo && (
              <a href={repoURL} className={css.attentionRepo}>
                {repo}
              </a>
            )}
            <AutoTagTitle data={data} repo={repo} tag={tag} />
            <PRLink data={data} repo={repo} pr={tag.PR} />
            <Commit data={data} repo={repo} sha={tag.SHA} label={t('mergeQueue.mergedCommitLabel')} />
            {tag.BaseRef && <Label variant="secondary">→ {tag.BaseRef}</Label>}
          </span>
        ),
        detail:
          tag.Reason || tag.Tries > 1 ? (
            <>
              {tag.Reason && <Msg text={tag.Reason} />}
              {tag.Tries > 1 && t('mergeQueue.tries', { count: tag.Tries })}
            </>
          ) : undefined,
        action: admin && tag.Retryable ? <AutoTagRetryForm repo={repo} sha={tag.SHA} /> : undefined,
      }
    }

    const { entry, repo, repoURL } = rec
    return {
      key: rec.key,
      severity: entry.StatusTone === 'warn' ? 'attention' : 'danger',
      badge: t('mergeQueue.attentionIssuesBadge'),
      title: (
        <span className={css.attentionTitleRow}>
          {showRepo && (
            <a href={repoURL} className={css.attentionRepo}>
              {repo}
            </a>
          )}
          <PRLink data={data} repo={repo} pr={entry.PR} />
          {entry.BaseRef && <Label variant="secondary">→ {entry.BaseRef}</Label>}
          {entry.MergeSHA && <Commit data={data} repo={repo} sha={entry.MergeSHA} label={t('mergeQueue.mergeCommit')} />}
        </span>
      ),
      detail: entry.Status ? <Msg text={entry.Status} /> : undefined,
      action: admin ? <IssueResolveActions repo={repo} pr={entry.PR} /> : undefined,
    }
  })
}
