import { SearchIcon } from '@primer/octicons-react'
import { Button, Checkbox, CheckboxGroup, FormControl, Select } from '@primer/react'
import { useState } from 'react'
import { Box, BoxHeader, BoxRow } from '../../components/Box'
import { Callout } from '../../components/Callout'
import { CollapsibleGroup } from '../../components/CollapsibleGroup'
import { ConfirmForm, Form, SubmitButton } from '../../components/Form'
import { Msg, Trans, useT, type Tags } from '../../i18n/locale'
import { isEmpty } from '../../i18n/messages'
import { size } from '../../lib/format'
import { EntriesTable } from './EntriesTable'
import { cacheKindText, scopeText, type RunnerCacheData } from './schema'
import { sortEntries, type PurgeScopeDraft } from './state'
import css from './runner_cache.module.css'

const strong: Tags = { b: (c) => <b>{c}</b> }

export function PurgeTab({
  data,
  draftScope,
  onClearDraft,
}: {
  data: RunnerCacheData
  draftScope: PurgeScopeDraft | null
  onClearDraft: () => void
}) {
  const t = useT()
  const [sharedOpen, setSharedOpen] = useState(false)

  const repo = draftScope ? draftScope.repo : data.Repo
  const kindsPicked = draftScope ? draftScope.kinds : data.KindsPicked
  const domain = draftScope ? draftScope.domain : data.Domain
  const formKey = [draftScope ? 'draft' : 'server', repo, kindsPicked.join(','), domain].join('|')

  const p = data.Preview
  const name = data.Runner.Name
  const previewScope = scopeText(data.Repo, data.KindsPicked, data.Domain, t)
  const sharedBytes = p ? p.Shared.reduce((sum, e) => sum + e.Size, 0) : 0

  return (
    <div
      id="runner-cache-panel-purge"
      role="tabpanel"
      aria-labelledby="runner-cache-tab-purge"
      className={css.tabPanel}
    >
      <Box as="section" aria-labelledby="purge-title">
        <BoxHeader title={t('runnerCache.purgeTitle')} id="purge-title">
          {draftScope && (
            <Button type="button" size="small" variant="invisible" onClick={onClearDraft}>
              {t('runnerCache.resetScope')}
            </Button>
          )}
        </BoxHeader>
        {draftScope && (
          <BoxRow className={css.prefillRow}>
            <span>{t('runnerCache.prefilledNotice')}</span>
          </BoxRow>
        )}
        <BoxRow className={css.block}>
          <Form key={formKey} action={data.Self} method="get" className={css.form} aria-label={t('runnerCache.formLabel')}>
            <input type="hidden" name="preview" value="1" />
            <div className={css.formGrid}>
              <FormControl>
                <FormControl.Label>{t('runnerCache.colRepo')}</FormControl.Label>
                <Select name="repo" defaultValue={repo}>
                  <Select.Option value="">{t('runnerCache.optAllRepos')}</Select.Option>
                  {data.Repos.map((r) => (
                    <Select.Option key={r} value={r}>
                      {r}
                    </Select.Option>
                  ))}
                </Select>
                <FormControl.Caption>{t('runnerCache.repoCaption')}</FormControl.Caption>
              </FormControl>
              <FormControl>
                <FormControl.Label>{t('runnerCache.colDomain')}</FormControl.Label>
                <Select name="domain" defaultValue={domain}>
                  <Select.Option value="">{t('runnerCache.optAllDomains')}</Select.Option>
                  {data.Domains.map((d) => (
                    <Select.Option key={d} value={d}>
                      {d}
                    </Select.Option>
                  ))}
                </Select>
                <FormControl.Caption>{t('runnerCache.domainCaption')}</FormControl.Caption>
              </FormControl>
            </div>
            <CheckboxGroup>
              <CheckboxGroup.Label>{t('runnerCache.colKind')}</CheckboxGroup.Label>
              <CheckboxGroup.Caption>{t('runnerCache.kindCaption')}</CheckboxGroup.Caption>
              <div className={css.kinds}>
                {data.Kinds.map((k) => (
                  <FormControl key={k}>
                    <Checkbox name="kind" value={k} defaultChecked={kindsPicked.includes(k)} />
                    <FormControl.Label>{cacheKindText(k, t)}</FormControl.Label>
                  </FormControl>
                ))}
              </div>
            </CheckboxGroup>
            <div>
              <SubmitButton leadingVisual={SearchIcon}>{t('runnerCache.preview')}</SubmitButton>
            </div>
          </Form>
        </BoxRow>
      </Box>

      {!p ? (
        <Box as="section" aria-label={t('runnerCache.preview')}>
          <BoxRow className={css.muted}>{t('runnerCache.previewPrompt')}</BoxRow>
        </Box>
      ) : !isEmpty(p.Error) ? (
        <Callout tone="critical" title={t('runnerCache.previewFailed')}>
          <Msg text={p.Error} />
        </Callout>
      ) : (
        <>
          <Box as="section" aria-labelledby="preview-title">
            <BoxHeader title={t('runnerCache.preview')} id="preview-title">
              <ConfirmForm
                action={`/runners/cache/${encodeURIComponent(name)}/purge`}
                fields={{ repo: data.Repo, kind: data.KindsPicked.join(','), domain: data.Domain }}
                button={t('runnerCache.purge')}
                buttonProps={{ size: 'small' }}
                title={t('runnerCache.purgeConfirmTitle', { name })}
                confirmLabel={t('runnerCache.purgeConfirm')}
              >
                <ul className={css.confirmList}>
                  <li>{t('runnerCache.confirmScope', { scope: previewScope })}</li>
                  <li>{t('runnerCache.confirmMatched', { count: p.Matched.length, size: size(p.MatchedBytes) })}</li>
                  <li>{t('runnerCache.confirmWhen', { name })}</li>
                </ul>
              </ConfirmForm>
            </BoxHeader>
            <BoxRow className={css.block}>
              <p className={css.line}>
                <Trans
                  id="runnerCache.previewLine"
                  params={{ scope: previewScope, count: p.Matched.length, size: size(p.MatchedBytes) }}
                  tags={strong}
                />
              </p>
              {p.Notes.length > 0 && (
                <ul className={css.notes} aria-label={t('runnerCache.notesLabel')}>
                  {p.Notes.map((n, i) => (
                    <li key={i}>
                      <Msg text={n} />
                    </li>
                  ))}
                </ul>
              )}
            </BoxRow>
            {p.Matched.length > 0 ? (
              <EntriesTable
                entries={sortEntries(p.Matched, 'size')}
                label={t('runnerCache.matchedLabel')}
                totalBytes={data.TotalBytes}
              />
            ) : (
              <BoxRow className={css.muted}>{t('runnerCache.matchedEmpty')}</BoxRow>
            )}
          </Box>

          {p.Shared.length > 0 && (
            <CollapsibleGroup
              title={t('runnerCache.sharedTitle', { count: p.Shared.length })}
              summary={size(sharedBytes)}
              open={sharedOpen}
              onToggle={() => setSharedOpen((o) => !o)}
              label={t('runnerCache.sharedLabel')}
            >
              <EntriesTable
                entries={sortEntries(p.Shared, 'size')}
                label={t('runnerCache.sharedLabel')}
                totalBytes={data.TotalBytes}
              />
            </CollapsibleGroup>
          )}
        </>
      )}
    </div>
  )
}
