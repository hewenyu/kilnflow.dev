import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/settings_members.json'
import emptyFixture from '../../dev/fixtures/settings_members.empty.json'
import { envelope, renderPage, withData } from '../test/render'

const manyMembers = [
  { Login: 'octocat', Role: 'admin', Bound: true, Source: { id: 'members.sourceBound' }, LastLogin: '2026-11-05T04:52:46-08:00', Me: true },
  { Login: 'ops-admin', Role: 'admin', Bound: false, Source: 'KILN_ADMINS', LastLogin: '2026-11-03T22:55:46-08:00', Me: false },
  { Login: 'alice-dev', Role: 'user', Bound: false, Source: 'KILN_USERS', LastLogin: '2026-11-02T10:00:00Z', Me: false },
  { Login: 'bob-qa', Role: 'user', Bound: false, Source: 'KILN_USERS', LastLogin: '0001-01-01T00:00:00Z', Me: false },
  { Login: 'carol-fe', Role: 'user', Bound: false, Source: 'KILN_USERS', LastLogin: '0001-01-01T00:00:00Z', Me: false },
  { Login: 'dave-be', Role: 'user', Bound: false, Source: 'KILN_USERS', LastLogin: '0001-01-01T00:00:00Z', Me: false },
]

describe('成员', () => {
  it('成员少于 6 人时不显示筛选工具栏，但展示 BoxHeader 摘要和每个成员信息', () => {
    renderPage(envelope(fixture), '/settings/members')
    expect(screen.queryByPlaceholderText('搜索成员登录名或来源…')).not.toBeInTheDocument()
    expect(screen.getByText('2 管理员 · 1 成员')).toBeInTheDocument()

    const rows = within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')
    expect(rows).toHaveLength(3)
    const [me, admin, user] = rows
    if (!me || !admin || !user) throw new Error('成员不足 3 个')
    expect(within(me).getByText('你')).toBeInTheDocument()
    expect(within(me).getByText('管理员')).toBeInTheDocument()
    expect(within(me).getByText('来自 绑定的 GitHub 账号')).toBeInTheDocument()
    expect(within(admin).getByText('来自 KILN_ADMINS')).toBeInTheDocument()
    expect(within(user).getByText('成员')).toBeInTheDocument()
    expect(within(user).getByText('从未登录')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'lin-design 的活动' })).toHaveAttribute('href', '/settings/activity?actor=lin-design')
    expect(screen.getByRole('link', { name: 'lin-design 发起的运行' })).toHaveAttribute('href', '/runs?actor=lin-design')
  })

  it('成员达到 6 人时显示搜索与角色筛选，无匹配时提供按钮一键清空', async () => {
    renderPage(withData(envelope(fixture), { Members: manyMembers, Admins: 2, Users: 4 }), '/settings/members')

    const search = screen.getByPlaceholderText('搜索成员登录名或来源…')
    expect(search).toBeInTheDocument()
    expect(within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')).toHaveLength(6)

    const roleGroup = screen.getByRole('group', { name: '按角色筛选' })
    await userEvent.click(within(roleGroup).getByRole('button', { name: /管理员/ }))
    expect(within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')).toHaveLength(2)

    await userEvent.click(within(roleGroup).getByRole('button', { name: /成员/ }))
    expect(within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')).toHaveLength(4)

    await userEvent.type(search, 'alice')
    expect(within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')).toHaveLength(1)
    expect(screen.getByText('alice-dev')).toBeInTheDocument()

    await userEvent.clear(search)
    await userEvent.type(search, 'nobody-here')
    expect(screen.getByText('没有符合条件的成员')).toBeInTheDocument()

    const clearButtons = screen.getAllByRole('button', { name: '清空筛选' })
    const clearBtn = clearButtons[clearButtons.length - 1]
    if (!clearBtn) throw new Error('缺少清空筛选按钮')
    await userEvent.click(clearBtn)
    expect(within(screen.getByRole('list', { name: '成员' })).getAllByRole('listitem')).toHaveLength(6)
  })

  it('没有成员时引导去绑定 GitHub 账号', () => {
    renderPage(envelope(emptyFixture), '/settings/members')
    expect(screen.getByText('还没有成员')).toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: '登录与身份' })[0]).toHaveAttribute('href', '/settings/account')
  })
})
