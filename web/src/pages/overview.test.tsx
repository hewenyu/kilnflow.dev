import { screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/overview.json'
import emptyFixture from '../../dev/fixtures/overview.empty.json'
import setupFixture from '../../dev/fixtures/overview.setup.json'
import { envelope, renderPage, switchLocale, withData } from '../test/render'

describe('总览', () => {
  it('按区块列出进行中、我发起的和失败的 run', () => {
    renderPage(envelope(fixture))
    expect(screen.getByText('octocat，现在有 2 个构建在运行，1 个在排队。')).toBeInTheDocument()
    for (const name of ['正在进行', '我最近发起的', '最近失败', '过去 24 小时']) {
      expect(screen.getByRole('heading', { name })).toBeInTheDocument()
    }
    expect(within(screen.getByRole('list', { name: '正在进行' })).getAllByRole('listitem')).toHaveLength(3)
    expect(screen.getByRole('link', { name: '查看全部' })).toHaveAttribute('href', '/runs?state=active')
    expect(screen.getByRole('link', { name: '全部失败' })).toHaveAttribute('href', '/runs?state=failed')
    expect(screen.queryByText('完成初始设置')).not.toBeInTheDocument()
  })

  it('右侧栏显示 24 小时统计和 Runner 摘要', () => {
    renderPage(envelope(fixture))
    expect(screen.getByText('80%')).toBeInTheDocument()
    expect(screen.getByText('80%').parentElement).toHaveTextContent('成功率 80% · 共 23 个构建')
    expect(screen.getByRole('link', { name: /失败\s*3/ })).toHaveAttribute('href', '/runs?state=failed')
    expect(screen.getByText('2 在线，1 离线，3 个任务')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'mini-01' })).toHaveAttribute('href', expect.stringMatching(/^\/runners#r-\d+$/))
  })

  it('管理员看到初始设置清单和进度', () => {
    renderPage(envelope(setupFixture))
    expect(screen.getByRole('heading', { name: '完成初始设置' })).toBeInTheDocument()
    expect(screen.getAllByText('已完成 2 / 4').length).toBeGreaterThan(0)
    expect(screen.getAllByLabelText('已完成')).toHaveLength(2)
    expect(screen.getAllByLabelText('未完成')).toHaveLength(2)
  })

  it('没有数据时显示空状态', () => {
    renderPage(envelope(emptyFixture))
    expect(screen.getByText('现在没有正在运行的构建。')).toBeInTheDocument()
    expect(screen.getByText('现在没有构建在跑')).toBeInTheDocument()
    expect(screen.queryByRole('heading', { name: '我最近发起的' })).not.toBeInTheDocument()
    expect(screen.getByText('过去 24 小时没有构建。')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '注册一台' })).toHaveAttribute('href', '/runners/new')
  })

  it('非管理员没有 Runner 时请管理员注册', () => {
    const env = envelope(emptyFixture)
    renderPage(withData({ ...env, Session: env.Session && { ...env.Session, Admin: false } }, { Setup: [] }))
    expect(screen.getByText(/请管理员注册一台/)).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: '注册一台' })).not.toBeInTheDocument()
  })

  it('存在 dead outbox 时仅管理员看到告警横幅', () => {
    const env = envelope(setupFixture)
    const { unmount } = renderPage(withData(env, { OutboxDead: 3 }))
    expect(screen.getByText('有 3 条 Outbox 投递失败（dead）')).toBeInTheDocument()
    const links = screen.getAllByRole('link', { name: '查看运维页' })
    expect(links.length).toBeGreaterThan(0)
    expect(links[0]).toHaveAttribute('href', '/settings/ops')
    unmount()

    renderPage(withData({ ...env, Session: env.Session && { ...env.Session, Admin: false } }, { OutboxDead: 3 }))
    expect(screen.queryByText('有 3 条 Outbox 投递失败（dead）')).not.toBeInTheDocument()
  })
})

describe('总览的语言', () => {
  it('英文：说明、区块、统计、Runner 摘要和服务端给的初始设置清单都按英文显示', () => {
    renderPage(envelope(setupFixture), '/', { locale: 'en' })
    expect(document.title).toBe('Overview · Kiln')
    expect(screen.getByRole('heading', { name: 'Finish setting up' })).toBeInTheDocument()
    expect(screen.getAllByText('2 of 4 done').length).toBeGreaterThan(0)
    expect(screen.getByText('Turn off admin token sign-in')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Turn off' })).toHaveAttribute('href', '/settings/account')
    expect(screen.getByRole('heading', { name: 'Last 24 hours' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Start a build' })).toHaveAttribute('href', '/runs/new')
  })

  it('切换语言后立即更新，统计和 Runner 摘要的复数正确', async () => {
    renderPage(envelope(fixture))
    await switchLocale('English')
    expect(screen.getByText('Hi octocat. Builds right now: 2 running, 1 queued.')).toBeInTheDocument()
    expect(screen.getByText('80%').parentElement).toHaveTextContent('Success rate 80% · 23 builds')
    expect(screen.getByText('2 online, 1 offline, 3 jobs')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Failed\s*3/ })).toHaveAttribute('href', '/runs?state=failed')
    expect(document.title).toBe('Overview · Kiln')
  })
})
