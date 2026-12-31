import { CounterLabel, Label } from '@primer/react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { Ago } from '../../components/Time'
import { Trans, useT } from '../../i18n/locale'
import { size } from '../../lib/format'
import { scopeText, type Failure, type Purge, type RunnerCacheData } from './schema'
import css from './runner_cache.module.css'

function Failures({ list: items, label }: { list: readonly Failure[]; label: string }) {
  const t = useT()
  if (items.length === 0) return null
  return (
    <ul className={css.failures} aria-label={label}>
      {items.map((f) => (
        <li key={`${f.Kind}:${f.Path}`}>
          <span className="mono">{f.Path || f.Kind}</span>
          {t('runnerCache.colon')}
          <span className={css.err}>{f.Error}</span>
        </li>
      ))}
    </ul>
  )
}

function Removed({ removed, bytes, failures }: { removed: number; bytes: number; failures: number }) {
  const t = useT()
  return (
    <>
      {t('runnerCache.removed', { count: removed, size: size(bytes) })}
      {failures > 0 && <span className={css.err}>{t('runnerCache.removeFailed', { count: failures })}</span>}
    </>
  )
}

function PurgeRow({ p }: { p: Purge }) {
  const t = useT()
  return (
    <BoxRow as="li" className={css.block}>
      <div className={css.purgeHead}>
        <b className="num">#{p.ID}</b>
        <span>{scopeText(p.Repo, p.Kinds, p.Domain, t)}</span>
        {p.State === 'done' ? (
          <Label variant={p.Failures.length > 0 ? 'danger' : 'success'}>{t('runnerCache.purgeDone')}</Label>
        ) : (
          <Label variant="attention">{t('runnerCache.purgePending')}</Label>
        )}
      </div>
      <p className={css.meta}>
        <Trans
          id="runnerCache.purgeBy"
          params={{ actor: p.Actor || '—' }}
          tags={{ ago: () => <Ago t={p.Created} /> }}
        />
        {p.State === 'done' && (
          <>
            <Trans id="runnerCache.purgeRan" tags={{ ago: () => <Ago t={p.Done} /> }} />
            <Removed removed={p.Removed} bytes={p.RemovedBytes} failures={p.Failures.length} />
          </>
        )}
      </p>
      <Failures list={p.Failures} label={t('runnerCache.purgeFailures', { id: p.ID })} />
    </BoxRow>
  )
}

export function HistoryTab({ data }: { data: RunnerCacheData }) {
  const t = useT()
  const gc = data.GC
  return (
    <div
      id="runner-cache-panel-history"
      role="tabpanel"
      aria-labelledby="runner-cache-tab-history"
      className={css.tabPanel}
    >
      <Box as="section" aria-labelledby="gc-title">
        <BoxHeader title={t('runnerCache.gcTitle')} id="gc-title">
          {gc && gc.Failures.length > 0 && (
            <Label variant="danger">{t('runnerCache.badgeGCFailed')}</Label>
          )}
        </BoxHeader>
        <BoxRow className={css.block}>
          {gc ? (
            <>
              <p className={css.line}>
                <Trans id="runnerCache.gcAt" tags={{ ago: () => <Ago t={gc.At} /> }} />
                <Removed removed={gc.Removed} bytes={gc.RemovedBytes} failures={gc.Failures.length} />
              </p>
              <Failures list={gc.Failures} label={t('runnerCache.gcFailures')} />
            </>
          ) : (
            <p className={css.muted}>{t('runnerCache.gcEmpty')}</p>
          )}
        </BoxRow>
      </Box>

      <Box as="section" aria-labelledby="purges-title">
        <BoxHeader
          id="purges-title"
          title={
            <span className={css.headerWithCount}>
              <span>{t('runnerCache.purgesTitle')}</span>
              {data.Purges.length > 0 && <CounterLabel>{data.Purges.length}</CounterLabel>}
            </span>
          }
        />
        {data.Purges.length > 0 ? (
          <ul className={css.rows} aria-label={t('runnerCache.purgesTitle')}>
            {data.Purges.map((p) => (
              <PurgeRow key={p.ID} p={p} />
            ))}
          </ul>
        ) : (
          <BoxRow className={css.muted}>{t('runnerCache.purgesEmpty')}</BoxRow>
        )}
      </Box>
    </div>
  )
}
