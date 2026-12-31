import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_activity.json'
import emptyFixture from '../../dev/fixtures/settings_activity.empty.json'
import { envelope, renderPage, withData } from '../test/render'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('活动', () => {
  it('按日历日分组展示分类活动、带链接操作与游标翻页，并支持展开 Detail 与复制', async () => {
    const writeText = vi.fn(() => Promise.resolve())
    vi.stubGlobal('navigator', { clipboard: { writeText } })

    renderPage(envelope(fixture), '/settings/activity')
    expect(screen.getByText('本页 6 条')).toBeInTheDocument()

    const feed = screen.getByRole('region', { name: '活动' })
    const dayLists = within(feed).getAllByRole('list')
    expect(dayLists).toHaveLength(2)
    expect(within(feed).getAllByRole('listitem')).toHaveLength(6)

    const [first] = within(feed).getAllByRole('listitem')
    if (!first) throw new Error('没有活动')
    expect(within(first).getByText('运行')).toBeInTheDocument()
    expect(within(first).getByRole('link', { name: '重跑了 run #409（第 1 次重跑）' })).toHaveAttribute('href', '/runs/409')

    // 展开 Detail 面板查看原始 Action、#ID 与 Detail 键值并复制
    await userEvent.click(within(first).getByRole('button', { name: '详情' }))
    expect(within(first).getByText('run.rerun')).toBeInTheDocument()
    expect(within(first).getByText('#208')).toBeInTheDocument()
    expect(within(first).getByText('failed')).toBeInTheDocument()

    await userEvent.click(within(first).getByRole('button', { name: '复制操作名' }))
    expect(writeText).toHaveBeenCalledWith('run.rerun')
    await userEvent.click(within(first).getByRole('button', { name: '复制详情 JSON' }))
    expect(writeText).toHaveBeenCalledWith(JSON.stringify({ run_id: 409, rerun: 1, mode: 'failed' }, null, 2))

    expect(screen.getByRole('link', { name: '更早的活动' })).toHaveAttribute('href', '/settings/activity?before=203')
    expect(screen.queryByRole('link', { name: '回到最新' })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: '清空筛选' })).not.toBeInTheDocument()
  })

  it('今天与昨天的活动使用相对日期标题分组', () => {
    const now = new Date()
    const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1, 12, 0, 0)
    const entries = [
      { ...fixture.Data.Entries[0], ID: 301, At: now.toISOString() },
      { ...fixture.Data.Entries[1], ID: 300, At: yesterday.toISOString() },
    ]
    renderPage(withData(envelope(fixture), { Entries: entries }), '/settings/activity')
    expect(screen.getByRole('list', { name: '今天' })).toBeInTheDocument()
    expect(screen.getByRole('list', { name: '昨天' })).toBeInTheDocument()
  })

  it('支持客户端分类胶囊、关键词搜索与 sessionStorage 持久化', async () => {
    const first = renderPage(envelope(fixture), '/settings/activity')
    const catGroup = screen.getByRole('group', { name: '按分类筛选' })

    await userEvent.click(within(catGroup).getByRole('button', { name: /配置与密钥/ }))
    const feed = screen.getByRole('region', { name: '活动' })
    expect(within(feed).getAllByRole('listitem')).toHaveLength(1)
    expect(screen.getByText('显示 1 / 6 条')).toBeInTheDocument()

    // 重新挂载后分类筛选保持
    first.unmount()
    renderPage(envelope(fixture), '/settings/activity')
    expect(within(screen.getByRole('region', { name: '活动' })).getAllByRole('listitem')).toHaveLength(1)

    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    expect(within(screen.getByRole('region', { name: '活动' })).getAllByRole('listitem')).toHaveLength(6)

    // 按 Detail 关键词搜索（NPM_TOKEN）
    const search = screen.getByPlaceholderText('搜索操作者、说明或详情…')
    await userEvent.type(search, 'NPM_TOKEN')
    expect(within(screen.getByRole('region', { name: '活动' })).getAllByRole('listitem')).toHaveLength(1)

    await userEvent.clear(search)
    await userEvent.type(search, 'no-such-activity')
    expect(screen.getByText('没有符合条件的活动')).toBeInTheDocument()
    const clearBtns = screen.getAllByRole('button', { name: '清空筛选' })
    const emptyClear = clearBtns[clearBtns.length - 1]
    if (!emptyClear) throw new Error('缺少清空筛选按钮')
    await userEvent.click(emptyClear)
    expect(within(screen.getByRole('region', { name: '活动' })).getAllByRole('listitem')).toHaveLength(6)
  })

  it('按操作者筛选：按钮显示当前操作者，菜单中选中它；英文界面单复数正确', async () => {
    renderPage(envelope(emptyFixture), '/settings/activity?actor=lin-design')
    expect(screen.getByText('lin-design 还没有记录在案的操作。')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '清空筛选' })).toHaveAttribute('href', '/settings/activity')
    await userEvent.click(screen.getByRole('button', { name: '操作者：lin-design' }))
    const menu = await screen.findByRole('menu')
    expect(within(menu).getByRole('menuitemradio', { name: 'lin-design' })).toBeChecked()
    expect(within(menu).getByRole('menuitemradio', { name: '全部' })).not.toBeChecked()

    // 英文单数校验：1 event on this page
    const oneEntry = withData(envelope(fixture), { Entries: [fixture.Data.Entries[0]] })
    renderPage(oneEntry, '/settings/activity', { locale: 'en' })
    expect(screen.getByText('1 event on this page')).toBeInTheDocument()
  })

  it('同时存在服务端 Actor 与客户端筛选（含空列表）时不出现重复清空筛选按钮，点击一并重置客户端筛选', async () => {
    window.sessionStorage.setItem('kiln.settings.activity.ui.v1', JSON.stringify({ category: 'config', query: 'NPM' }))

    const emptyView = renderPage(envelope(emptyFixture), '/settings/activity?actor=lin-design')
    expect(screen.getAllByText('清空筛选')).toHaveLength(1)
    expect(screen.getByRole('link', { name: '清空筛选' })).toHaveAttribute('href', '/settings/activity')
    emptyView.unmount()

    renderPage(withData(envelope(fixture), { Actor: 'octocat' }), '/settings/activity?actor=octocat')
    expect(screen.getAllByText('清空筛选')).toHaveLength(1)
    const clearLink = screen.getByRole('link', { name: '清空筛选' })
    clearLink.addEventListener('click', (e) => e.preventDefault())
    await userEvent.click(clearLink)
    expect(window.sessionStorage.getItem('kiln.settings.activity.ui.v1')).toBe(JSON.stringify({ category: 'all', query: '' }))
  })
})
