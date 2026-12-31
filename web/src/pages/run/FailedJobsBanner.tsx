import { ArrowRightIcon } from '@primer/octicons-react'
import { Link, LinkButton } from '@primer/react'
import { AttentionBox, type AttentionItem } from '../../components/AttentionBox'
import { useLocale, useT } from '../../i18n/locale'
import { jobState, stateTone } from '../../lib/format'
import type { JobView } from '../../lib/schemas'
import css from '../run.module.css'

export function FailedJobsBanner({ jobs }: { jobs: readonly JobView[] }) {
  const t = useT()
  const { locale } = useLocale()

  const items: AttentionItem[] = []
  for (const j of jobs) {
    const isFailed = stateTone(j.State) === 'bad'
    const isBlocked = j.State === 'pending' && Boolean(j.WaitReason)
    if (!isFailed && !isBlocked) continue

    const meta = [j.Platform, j.Runner].filter(Boolean).join(' · ')
    const detailText = isFailed ? (j.Reason ?? '') : (j.WaitReason ?? '')

    items.push({
      key: String(j.ID),
      severity: isFailed ? 'danger' : 'attention',
      badge: jobState(j.State, locale),
      title: (
        <span className={css.attentionJobTitle}>
          <Link href={`/jobs/${j.ID}`}>{j.DisplayName}</Link>
          {meta && <span className={css.attentionJobMeta}>{meta}</span>}
        </span>
      ),
      detail: detailText || undefined,
      action: (
        <LinkButton href={`/jobs/${j.ID}`} size="small" trailingVisual={ArrowRightIcon}>
          {t('run.viewJobLog')}
        </LinkButton>
      ),
    })
  }

  return <AttentionBox id="run-attention" title={t('run.attentionTitle')} items={items} />
}
