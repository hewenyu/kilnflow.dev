import { TrashIcon } from '@primer/octicons-react'
import { Button, Label } from '@primer/react'
import { DisclosurePanel, type DisclosureFact } from '../../components/CollapsibleGroup'
import { Ago } from '../../components/Time'
import { useLocale, useT } from '../../i18n/locale'
import { clock, size } from '../../lib/format'
import { cacheKindText, type Entry } from './schema'
import css from './runner_cache.module.css'

function entryKey(e: Entry): string {
  return `${e.Kind}:${e.Path}:${e.Name}`
}

export function EntriesTable({
  entries,
  label,
  totalBytes,
  onQuickPurge,
}: {
  entries: readonly Entry[]
  label: string
  totalBytes: number
  onQuickPurge?: (entry: Entry) => void
}) {
  const t = useT()
  const { locale } = useLocale()
  const cols = {
    name: t('runnerCache.colName'),
    repo: t('runnerCache.colRepo'),
    size: t('runnerCache.colSize'),
    lastUsed: t('runnerCache.colLastUsed'),
    expires: t('runnerCache.colExpires'),
    actions: t('runnerCache.colActions'),
  }
  const maxEntrySize = entries.reduce((max, e) => (e.Size > max ? e.Size : max), 0)
  const shareDenom = totalBytes > 0 ? totalBytes : maxEntrySize

  return (
    <div className={css.scroll} role="region" aria-label={label} tabIndex={0}>
      <table className={css.table} aria-label={label}>
        <thead>
          <tr>
            <th scope="col">{cols.name}</th>
            <th scope="col">{cols.repo}</th>
            <th scope="col" className={css.right}>
              {cols.size}
            </th>
            <th scope="col">{cols.lastUsed}</th>
            <th scope="col">{cols.expires}</th>
            {onQuickPurge && (
              <th scope="col" className={css.right}>
                {cols.actions}
              </th>
            )}
          </tr>
        </thead>
        <tbody>
          {entries.map((e) => {
            const sharePct = shareDenom > 0 ? Math.min(100, (e.Size / shareDenom) * 100) : 0
            const facts: DisclosureFact[] = []
            if (e.Path) facts.push({ label: t('runnerCache.colPath'), value: e.Path, mono: true })
            if (e.Platform) facts.push({ label: t('runnerCache.colPlatform'), value: e.Platform, mono: true })
            if (e.Domain) facts.push({ label: t('runnerCache.colDomain'), value: e.Domain, mono: true })
            const displayName = e.Name || e.Path

            return (
              <tr key={entryKey(e)}>
                <td data-label={cols.name}>
                  <div className={css.entryCell}>
                    <div className={css.entryMain}>
                      <span className={css.name} title={e.Path}>
                        {displayName}
                      </span>
                      <span className={css.badges}>
                        <Label variant="secondary">{cacheKindText(e.Kind, t)}</Label>
                        {e.Platform && <span className={`${css.metaChip ?? ''} mono`}>{e.Platform}</span>}
                        {e.Domain && <span className={css.metaChip}>{e.Domain}</span>}
                      </span>
                    </div>
                    {facts.length > 0 && e.Path !== displayName && (
                      <DisclosurePanel
                        label={t('runnerCache.showPath')}
                        openLabel={t('runnerCache.hidePath')}
                        items={facts}
                        className={css.pathDisclosure}
                      />
                    )}
                  </div>
                </td>
                <td data-label={cols.repo} className={css.repoCell}>
                  {e.Repo || <span className={css.muted}>{t('runnerCache.shared')}</span>}
                </td>
                <td data-label={cols.size} className={`num ${css.right ?? ''}`}>
                  <div className={css.sizeCell}>
                    <span>{size(e.Size)}</span>
                    {e.Size > 0 && shareDenom > 0 && (
                      <span
                        className={css.sizeBarTrack}
                        title={t('runnerCache.sizeShare', { pct: Math.round(sharePct) })}
                        aria-hidden
                      >
                        <span className={css.sizeBarFill} style={{ width: `${sharePct.toFixed(2)}%` }} />
                      </span>
                    )}
                  </div>
                </td>
                <td data-label={cols.lastUsed} className={css.nowrap}>
                  <Ago t={e.LastUsed} fallback="—" />
                </td>
                <td data-label={cols.expires} className={css.nowrap}>
                  {e.Expires ? <time dateTime={e.Expires}>{clock(e.Expires, locale)}</time> : '—'}
                </td>
                {onQuickPurge && (
                  <td className={`${css.right ?? ''} ${css.actionCell ?? ''}`}>
                    <Button
                      type="button"
                      size="small"
                      variant="invisible"
                      leadingVisual={TrashIcon}
                      aria-label={t('runnerCache.purgeScopeActionLabel', { name: displayName })}
                      onClick={() => onQuickPurge(e)}
                    >
                      {t('runnerCache.purgeScopeAction')}
                    </Button>
                  </td>
                )}
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}
