import {
  KebabHorizontalIcon,
  LockIcon,
  PlayIcon,
  RepoIcon,
  SearchIcon,
  SyncIcon,
} from '@primer/octicons-react'
import {
  ActionList,
  ActionMenu,
  Button,
  ConfirmationDialog,
  CounterLabel,
  IconButton,
  Label,
  LinkButton,
  TextInput,
} from '@primer/react'
import { useEffect, useRef, useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { useRefreshLock } from '../app/live'
import { useRouter } from '../app/router'
import { Box, BoxRow } from '../components/Box'
import { Callout } from '../components/Callout'
import { EmptyState } from '../components/EmptyState'
import { Form, SubmitButton } from '../components/Form'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Trans, useT } from '../i18n/locale'
import { list } from '../lib/envelope'
import { Crumbs, HelpDetails, settingsTags, withAgo } from './settings/common'
import css from './settings_repos.module.css'

// 设置 · 仓库：可搜索、按状态筛选、分页的仓库列表；pick=env 时是新建仓库级 environment 的仓库选择器。

const repoSchema = z.object({
  FullName: z.string(),
  DefaultBranch: z.string(),
  Private: z.boolean(),
  Active: z.boolean(),
  InstallationID: z.number(),
})
type Repo = z.infer<typeof repoSchema>

/** store.SyncStatus：最近一次"刷新仓库"的结果（字段带 json tag）。 */
const syncSchema = z.object({
  at: z.string(),
  actor: z.string(),
  error: z.string().default(''),
  installations: z.number(),
  repos: z.number(),
})

const schema = z.object({
  Section: z.string(),
  Repos: list(repoSchema),
  Query: z.string(),
  ActiveFilter: z.string().default(''),
  Page: z.number(),
  Pages: z.number(),
  Total: z.number(),
  PrevURL: z.string(),
  NextURL: z.string(),
  /** 非空时是选择器（"env"：为新建仓库级 environment 选择仓库）。 */
  Pick: z.string(),
  Sync: syncSchema.nullable(),
})
type Data = z.infer<typeof schema>

function reposFilterURL(query: string, active: string): string {
  const params = new URLSearchParams()
  if (query !== '') params.set('q', query)
  if (active !== '') params.set('active', active)
  const qs = params.toString()
  return qs ? `/settings/repos?${qs}` : '/settings/repos'
}

function splitRepoName(fullName: string): [string, string] {
  const idx = fullName.indexOf('/')
  if (idx <= 0) return ['', fullName]
  return [fullName.slice(0, idx + 1), fullName.slice(idx + 1)]
}

function SyncStatus({ sync }: { sync: Data['Sync'] }) {
  const t = useT()
  if (sync?.error) {
    return (
      <div className={css.syncCallout} id="r-sync">
        <Callout tone="critical" title={t('repos.syncFailedTitle')}>
          <p className={css.syncErrorText}>
            <Trans id="repos.lastSync" params={{ actor: sync.actor }} tags={withAgo(sync.at)} />
            {t('repos.syncFailed', { error: sync.error })}
            {t('repos.end')}
          </p>
        </Callout>
      </div>
    )
  }
  return (
    <div className={css.syncBar} id="r-sync">
      <SyncIcon size={14} className={css.syncIcon} aria-hidden />
      <span>
        {sync ? (
          <>
            <Trans id="repos.lastSync" params={{ actor: sync.actor }} tags={withAgo(sync.at)} />
            {t('repos.syncResult', { installations: sync.installations, repos: sync.repos })}
            {t('repos.end')}
          </>
        ) : (
          t('repos.neverSynced')
        )}
      </span>
    </div>
  )
}

function RepoOps({
  r,
  pick,
  onRequestReconcile,
}: {
  r: Repo
  pick: boolean
  onRequestReconcile: (fullName: string) => void
}) {
  const t = useT()
  const repo = { repo: r.FullName }
  if (!r.Active) {
    return <span className={css.disabled}>{t('repos.inactiveNote')}</span>
  }
  if (pick) {
    return (
      <LinkButton
        href={`/settings/environments/new?repo=${encodeURIComponent(r.FullName)}`}
        variant="default"
        size="small"
        aria-label={t('repos.pickLabel', repo)}
      >
        {t('repos.pick')}
      </LinkButton>
    )
  }
  return (
    <>
      <LinkButton
        href={`/settings/scope?repo=${encodeURIComponent(r.FullName)}`}
        size="small"
        aria-label={t('repos.varsLabel', repo)}
      >
        {t('repos.vars')}
      </LinkButton>
      <ActionMenu>
        <ActionMenu.Anchor>
          <IconButton
            icon={KebabHorizontalIcon}
            size="small"
            variant="invisible"
            aria-label={t('repos.moreActions', repo)}
          />
        </ActionMenu.Anchor>
        <ActionMenu.Overlay align="end">
          <ActionList aria-label={t('repos.moreActions', repo)}>
            <ActionList.LinkItem href={`/runs?repo=${encodeURIComponent(r.FullName)}`}>
              <ActionList.LeadingVisual>
                <PlayIcon />
              </ActionList.LeadingVisual>
              {t('repos.runs')}
            </ActionList.LinkItem>
            <ActionList.Item onSelect={() => onRequestReconcile(r.FullName)}>
              <ActionList.LeadingVisual>
                <SyncIcon />
              </ActionList.LeadingVisual>
              {t('repos.reconcile')}
            </ActionList.Item>
          </ActionList>
        </ActionMenu.Overlay>
      </ActionMenu>
    </>
  )
}

function RepoRow({
  r,
  pick,
  onRequestReconcile,
}: {
  r: Repo
  pick: boolean
  onRequestReconcile: (fullName: string) => void
}) {
  const t = useT()
  const [ownerPrefix, repoName] = splitRepoName(r.FullName)
  return (
    <BoxRow hoverable className={css.row}>
      {r.Private ? <LockIcon className={css.icon} aria-hidden /> : <RepoIcon className={css.icon} aria-hidden />}
      <div className={css.main}>
        <span className={css.name}>
          {ownerPrefix && <span className={css.owner}>{ownerPrefix}</span>}
          {repoName}
        </span>
        <div className={css.meta}>
          {r.DefaultBranch && <code className={css.branch}>{r.DefaultBranch}</code>}
          <span>{t(r.Private ? 'repoVisibility.private' : 'repoVisibility.public')}</span>
          {!r.Active && <Label variant="attention">{t('repos.inactive')}</Label>}
        </div>
      </div>
      <div className={css.ops}>
        <RepoOps r={r} pick={pick} onRequestReconcile={onRequestReconcile} />
      </div>
    </BoxRow>
  )
}

function SettingsRepos({ data }: PageProps<Data>) {
  const t = useT()
  const { submit } = useRouter()
  const pick = data.Pick !== ''
  const [reconcileRepo, setReconcileRepo] = useState<string | null>(null)
  const [reconciling, setReconciling] = useState(false)
  const mounted = useRef(true)
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])
  useRefreshLock(reconcileRepo !== null || reconciling)

  const clearURL = pick ? `/settings/repos?pick=${encodeURIComponent(data.Pick)}` : '/settings/repos'
  const hasFilter = data.Query !== '' || (!pick && data.ActiveFilter !== '')

  const handleConfirmReconcile = (gesture: 'confirm' | 'close-button' | 'cancel' | 'escape') => {
    if (reconciling) return
    if (gesture !== 'confirm' || reconcileRepo === null) {
      setReconcileRepo(null)
      return
    }
    setReconciling(true)
    const body = new URLSearchParams({
      repo: reconcileRepo,
      q: data.Query,
      page: String(data.Page),
    })
    void submit({ action: '/settings/repos/reconcile', body }).finally(() => {
      if (mounted.current) {
        setReconciling(false)
        setReconcileRepo(null)
      }
    })
  }

  return (
    <SettingsLayout section={data.Section}>
      {pick ? (
        <Subhead description={t('repos.pickDesc')}>
          <span className={css.heading}>
            <Crumbs
              items={[
                { label: t('settingsNav.envs'), href: '/settings/environments' },
                { label: t('repos.crumbNew'), href: '/settings/environments/new' },
              ]}
              current={t('repos.pickCurrent')}
            />
            <CounterLabel>{data.Total}</CounterLabel>
          </span>
        </Subhead>
      ) : (
        <>
          <Subhead
            actions={
              <Form action="/sync">
                <input type="hidden" name="q" value={data.Query} />
                <input type="hidden" name="page" value={data.Page} />
                <SubmitButton leadingVisual={SyncIcon}>{t('repos.refresh')}</SubmitButton>
              </Form>
            }
            description={t('repos.description')}
          >
            <span className={css.heading}>
              <span>{t('settingsNav.repos')}</span>
              <CounterLabel>{data.Total}</CounterLabel>
            </span>
          </Subhead>
          <SyncStatus sync={data.Sync} />
        </>
      )}

      <div className={css.toolbar}>
        <Form action="/settings/repos" method="get" className={css.search} aria-label={t('repos.searchLabel')}>
          {pick && <input type="hidden" name="pick" value={data.Pick} />}
          {!pick && data.ActiveFilter && <input type="hidden" name="active" value={data.ActiveFilter} />}
          <TextInput
            className={css.searchInput}
            size="small"
            type="search"
            name="q"
            leadingVisual={SearchIcon}
            defaultValue={data.Query}
            aria-label={t('repos.searchLabel')}
            placeholder={t('repos.searchPlaceholder')}
            spellCheck={false}
            autoCapitalize="off"
          />
          <Button type="submit" size="small">
            {t('settingsForm.search')}
          </Button>
          {hasFilter && (
            <LinkButton href={clearURL} size="small" variant="invisible">
              {t('repos.clear')}
            </LinkButton>
          )}
        </Form>

        {!pick && (
          <div className={css.filterPills} role="group" aria-label={t('repos.statusFilterLabel')}>
            {(
              [
                { value: '', label: t('repos.filterAll') },
                { value: 'active', label: t('repos.filterActive') },
                { value: 'inactive', label: t('repos.inactive') },
              ] as const
            ).map((opt) => {
              const selected = data.ActiveFilter === opt.value
              return (
                <LinkButton
                  key={opt.value || 'all'}
                  href={reposFilterURL(data.Query, opt.value)}
                  size="small"
                  variant="default"
                  className={selected ? css.filterPillActive : undefined}
                  aria-current={selected ? 'page' : undefined}
                >
                  {opt.label}
                </LinkButton>
              )
            })}
          </div>
        )}
      </div>

      <p className={css.count}>
        {data.Query
          ? t('repos.countMatch', { count: data.Total, query: data.Query })
          : t('repos.countAll', { count: data.Total })}
        {data.Pages > 1 && t('repos.pageSuffix', { page: data.Page, pages: data.Pages })}
      </p>

      <Box>
        {data.Repos.map((r) => (
          <RepoRow key={r.FullName} r={r} pick={pick} onRequestReconcile={setReconcileRepo} />
        ))}
        {data.Repos.length === 0 && (
          <EmptyState
            icon={hasFilter ? SearchIcon : RepoIcon}
            title={hasFilter ? t('repos.noMatch') : t('repos.emptyTitle')}
            secondary={hasFilter ? { label: t('repos.clear'), href: clearURL } : undefined}
          >
            {hasFilter ? t('repos.noMatchHint') : t('repos.empty')}
          </EmptyState>
        )}
      </Box>

      {data.Pages > 1 && (
        <nav className={css.pager} aria-label={t('pager.label')}>
          {data.PrevURL && (
            <LinkButton href={data.PrevURL} rel="prev" size="small">
              {t('pager.prev')}
            </LinkButton>
          )}
          <span className={css.pagerText}>{t('pager.page', { page: data.Page, pages: data.Pages })}</span>
          {data.NextURL && (
            <LinkButton href={data.NextURL} rel="next" size="small">
              {t('pager.next')}
            </LinkButton>
          )}
        </nav>
      )}

      {!pick && (
        <HelpDetails summary={t('repos.helpSummary')}>
          <p>
            <Trans id="repos.syncHelp" tags={settingsTags} />
          </p>
          <p>
            <Trans id="repos.reconcileHelp" tags={settingsTags} />
          </p>
        </HelpDetails>
      )}

      {reconcileRepo !== null && (
        <ConfirmationDialog
          title={t('repos.reconcileConfirmTitle', { repo: reconcileRepo })}
          onClose={handleConfirmReconcile}
          confirmButtonContent={t('repos.reconcile')}
          cancelButtonContent={t('form.cancel')}
          confirmButtonType="primary"
          confirmButtonLoading={reconciling}
        >
          {t('repos.reconcileConfirmBody')}
        </ConfirmationDialog>
      )}
    </SettingsLayout>
  )
}

export default definePage(schema, SettingsRepos)
