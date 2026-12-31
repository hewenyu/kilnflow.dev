import { DownloadIcon, FileIcon, FileSymlinkFileIcon, PackageIcon } from '@primer/octicons-react'
import { Label, Link, LinkButton } from '@primer/react'
import { Box, BoxBody, BoxHeader } from '../../components/Box'
import { Callout } from '../../components/Callout'
import { CopyButton } from '../../components/CopyButton'
import { Trans, useLocale, useT } from '../../i18n/locale'
import { clock, shortDigest, size } from '../../lib/format'
import type { JobPage, Output } from './schema'
import css from '../job.module.css'

function OutputsIntro({ p }: { p: JobPage }) {
  const t = useT()
  const j = p.Job
  const jobLink = (id: number) => ({ link: (c: string) => <Link href={`/jobs/${id}`}>{c}</Link> })
  return (
    <p className={css.intro}>
      {j.ReusedFrom !== null ? (
        <Trans id="job.outputsReused" params={{ job: j.ReusedFrom }} tags={jobLink(j.ReusedFrom)} />
      ) : j.CachedFrom !== null ? (
        <Trans id="job.outputsCached" params={{ job: j.CachedFrom }} tags={jobLink(j.CachedFrom)} />
      ) : p.Producer ? (
        t('job.outputsProducer', { n: p.Producer.N, id: p.Producer.ID })
      ) : (
        t('job.outputsThis')
      )}
      {t('job.outputsDownload')}
    </p>
  )
}

function downloadURL(jobID: number, output: string, path: string): string {
  return `/jobs/${jobID}/download?${new URLSearchParams({ output, path }).toString()}`
}

function OutputBlock({ jobID, o }: { jobID: number; o: Output }) {
  const t = useT()
  const hidden = o.FileCount - o.Files.length
  return (
    <div className={css.output}>
      <div className={css.outputHead}>
        <PackageIcon size={16} />
        <h3 className={css.outputName}>{o.Name}</h3>
        <span className={css.muted}>
          {o.Missing ? t('job.manifestGoneShort') : t('job.outputFiles', { count: o.FileCount, size: size(o.Size) })}
        </span>
      </div>
      {o.Missing ? (
        <p className={css.outputNote}>{t('job.manifestGone')}</p>
      ) : (
        <ul className={css.files}>
          {o.Files.map((f) => (
            <li key={f.path} className={css.file}>
              {f.symlink ? (
                <FileSymlinkFileIcon size={16} className={css.fileIcon} />
              ) : (
                <FileIcon size={16} className={css.fileIcon} />
              )}
              <span className={css.filePath}>
                <code title={f.digest ? `sha256 ${f.digest}` : undefined}>{f.path}</code>
                {f.exec && <Label variant="secondary">{t('job.fileExec')}</Label>}
                {f.symlink && <span className={css.muted}> → {f.symlink}</span>}
              </span>
              <span className={css.fileSize}>{f.symlink ? '—' : size(f.size)}</span>
              <span className={css.fileAction}>
                {f.digest && !f.symlink && (
                  <span title={`sha256 ${f.digest} (${shortDigest(f.digest)})`}>
                    <CopyButton value={f.digest} label={t('job.copyDigest', { path: f.path })} />
                  </span>
                )}
                {f.symlink ? (
                  <span className={css.muted}>{t('job.fileSymlink')}</span>
                ) : f.Missing ? (
                  <span className={css.bad}>{t('job.fileGone')}</span>
                ) : (
                  <LinkButton
                    href={downloadURL(jobID, o.Name, f.path)}
                    size="small"
                    leadingVisual={DownloadIcon}
                    aria-label={t('job.downloadFile', { output: o.Name, path: f.path })}
                  >
                    {t('job.download')}
                  </LinkButton>
                )}
              </span>
            </li>
          ))}
        </ul>
      )}
      {!o.Missing && hidden > 0 && (
        <p className={css.outputNote}>{t('job.moreFiles', { count: hidden, shown: o.Files.length })}</p>
      )}
    </div>
  )
}

export function JobOutputs({ p }: { p: JobPage }) {
  const t = useT()
  const { locale } = useLocale()
  const o = p.Outputs
  const has = o !== null && o.Manifest !== '' && (o.Missing || o.Outputs.length > 0)

  if (!has && p.Declared.length === 0) return null

  return (
    <Box as="section" aria-labelledby="outputs-h">
      <BoxHeader title={t('job.outputs')} id="outputs-h" />
      {has ? (
        <>
          <BoxBody className={css.introBody}>
            <OutputsIntro p={p} />
          </BoxBody>
          {o.Missing ? (
            <BoxBody>
              {p.Purged !== null ? (
                <Callout title={t('rerun.purgedTitle')} hideTitle>
                  {t('job.outputsPurged', { time: clock(p.Purged, locale) })}
                </Callout>
              ) : (
                <Callout tone="warning" title={t('job.manifestMissingTitle')} hideTitle>
                  {t('job.manifestMissing')}
                </Callout>
              )}
            </BoxBody>
          ) : (
            o.Outputs.map((out) => <OutputBlock key={out.Name} jobID={p.Job.ID} o={out} />)
          )}
        </>
      ) : (
        <BoxBody>
          <p className={css.emptyText}>
            {t(p.Terminal ? 'job.declaredFailed' : 'job.declaredPending', { names: p.Declared.join(t('list.enum')) })}
          </p>
        </BoxBody>
      )}
    </Box>
  )
}
