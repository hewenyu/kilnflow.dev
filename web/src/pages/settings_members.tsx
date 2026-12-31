import { PeopleIcon, SearchIcon } from '@primer/octicons-react'
import { CounterLabel, Label, LinkButton } from '@primer/react'
import { useState } from 'react'
import { z } from 'zod'
import { definePage, type PageProps } from '../app/definePage'
import { Avatar } from '../components/Avatar'
import { Box, BoxHeader, BoxRow } from '../components/Box'
import { EmptyState } from '../components/EmptyState'
import { FilterToolbar } from '../components/FilterToolbar'
import { SettingsLayout } from '../components/SettingsLayout'
import { Subhead } from '../components/Subhead'
import { Ago } from '../components/Time'
import { Msg, Trans, useT, useText } from '../i18n/locale'
import { list, textSchema } from '../lib/envelope'
import { toDate } from '../lib/format'
import { HelpDetails, settingsTags, withLink } from './settings/common'
import css from './settings_people.module.css'

// 成员：谁能登录 Dashboard、是什么角色、最近一次登录。名单来自 Server 配置，这里只读。

const FILTER_THRESHOLD = 6

type RoleFilter = 'all' | 'admin' | 'user'

const memberSchema = z.object({
  /** GitHub 登录名；名单中写的是数字 ID 时为 ID。 */
  Login: z.string(),
  /** admin 或 user */
  Role: z.string(),
  /** 管理员绑定的账号。 */
  Bound: z.boolean(),
  /** 权限来自哪里（绑定的 GitHub 账号、KILN_ADMINS、KILN_USERS）。 */
  Source: textSchema,
  /** 最近一次登录的时间，从未登录时为零值。 */
  LastLogin: z.string(),
  /** 当前登录的用户。 */
  Me: z.boolean(),
})

const schema = z.object({
  Section: z.string(),
  Members: list(memberSchema),
  Admins: z.number(),
  Users: z.number(),
  /** 管理员已经绑定 GitHub 账号。 */
  Bound: z.boolean(),
})
type Data = z.infer<typeof schema>

const numTags = { ...settingsTags, b: (c: string) => <b className="num">{c}</b> }
const accountLink = withLink('/settings/account')

function Members({ data }: PageProps<Data>) {
  const t = useT()
  const text = useText()
  const [query, setQuery] = useState('')
  const [role, setRole] = useState<RoleFilter>('all')

  const showToolbar = data.Members.length >= FILTER_THRESHOLD
  const normalizedQuery = showToolbar ? query.trim().toLowerCase() : ''
  const activeRole: RoleFilter = showToolbar ? role : 'all'
  const hasFilters = normalizedQuery !== '' || activeRole !== 'all'

  const adminCount = data.Members.filter((m) => m.Role === 'admin').length
  const memberCount = data.Members.length - adminCount

  const filtered = data.Members.filter((m) => {
    if (activeRole === 'admin' && m.Role !== 'admin') return false
    if (activeRole === 'user' && m.Role === 'admin') return false
    if (normalizedQuery) {
      const sourceText = text(m.Source).toLowerCase()
      if (!m.Login.toLowerCase().includes(normalizedQuery) && !sourceText.includes(normalizedQuery)) return false
    }
    return true
  })

  const clearFilters = () => {
    setQuery('')
    setRole('all')
  }

  return (
    <SettingsLayout section={data.Section}>
      <Subhead description={<Trans id="membersPage.description" params={{ admins: data.Admins, users: data.Users }} tags={numTags} />}>
        {t('settingsNav.members')}
      </Subhead>

      {showToolbar && (
        <div className={css.filterWrap}>
          <FilterToolbar
            search={{
              value: query,
              onChange: setQuery,
              placeholder: t('membersPage.searchPlaceholder'),
            }}
            pills={[
              { value: 'all', label: t('membersPage.filterAll'), count: data.Members.length },
              { value: 'admin', label: t('role.admin'), count: adminCount },
              { value: 'user', label: t('role.member'), count: memberCount },
            ]}
            pillsLabel={t('membersPage.filterRoleLabel')}
            activePill={role}
            onPillChange={setRole}
            hasActiveFilters={hasFilters}
            onClear={clearFilters}
          />
        </div>
      )}

      <Box>
        {data.Members.length > 0 ? (
          <>
            <BoxHeader
              title={
                <span className={css.headerTitle}>
                  <span>{t('membersPage.listLabel')}</span>
                  <CounterLabel>{filtered.length}</CounterLabel>
                </span>
              }
            >
              <span className={`${css.muted} num`}>
                {t('membersPage.summary', { admins: data.Admins, users: data.Users })}
              </span>
            </BoxHeader>
            {filtered.length > 0 ? (
              <ul className={`${css.rows} ${css.members}`} aria-label={t('membersPage.listLabel')}>
                {filtered.map((m) => (
                  <BoxRow as="li" key={m.Login}>
                    <div className={css.person}>
                      <Avatar login={m.Login} size={32} />
                      <div>
                        <div className={css.personName}>
                          {m.Login}
                          {m.Me && <Label variant="accent">{t('membersPage.you')}</Label>}
                          {m.Role === 'admin' ? <Label variant="done">{t('role.admin')}</Label> : <Label>{t('role.member')}</Label>}
                        </div>
                        <p className={css.muted}>
                          {t('membersPage.from')} <Msg text={m.Source} />
                        </p>
                      </div>
                    </div>
                    <div className={css.cells}>
                      <span>
                        {toDate(m.LastLogin) ? (
                          <Trans id="membersPage.lastLogin" tags={{ ago: () => <Ago t={m.LastLogin} /> }} />
                        ) : (
                          t('membersPage.never')
                        )}
                      </span>
                      <span>
                        <LinkButton
                          size="small"
                          variant="invisible"
                          href={`/settings/activity?actor=${encodeURIComponent(m.Login)}`}
                          aria-label={t('membersPage.activityLabel', { login: m.Login })}
                        >
                          {t('membersPage.activity')}
                        </LinkButton>
                        <LinkButton
                          size="small"
                          variant="invisible"
                          href={`/runs?actor=${encodeURIComponent(m.Login)}`}
                          aria-label={t('membersPage.runsLabel', { login: m.Login })}
                        >
                          {t('membersPage.runs')}
                        </LinkButton>
                      </span>
                    </div>
                  </BoxRow>
                ))}
              </ul>
            ) : (
              <EmptyState
                icon={SearchIcon}
                title={t('membersPage.noMatchTitle')}
                secondary={{ label: t('ui.clearFilters'), onClick: clearFilters }}
              >
                {t('membersPage.noMatchText')}
              </EmptyState>
            )}
          </>
        ) : (
          <EmptyState icon={PeopleIcon} title={t('membersPage.emptyTitle')}>
            <Trans id="membersPage.emptyText" tags={accountLink} />
          </EmptyState>
        )}
      </Box>
      <HelpDetails summary={t('membersPage.help')}>
        <p>
          <Trans id={data.Bound ? 'membersPage.helpListBound' : 'membersPage.helpListUnbound'} tags={accountLink} />
        </p>
        <p>{t('membersPage.helpRemoved')}</p>
      </HelpDetails>
    </SettingsLayout>
  )
}

export default definePage(schema, Members)
