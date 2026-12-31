import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/overview.json'
import emptyFixture from '../../dev/fixtures/overview.empty.json'
import setupFixture from '../../dev/fixtures/overview.setup.json'
import { chineseLeft, envelope, renderPage, switchLocale, withData } from '../test/render'

beforeEach(() => {
  window.sessionStorage.clear()
})

describe('总览', () => {
  it('展示 4 格 KPI、条件 Runner 离线告警、进行中列表与双标签最近构建（默认最近失败并去重）', async () => {
    renderPage(envelope(fixture))
    expect(screen.getByText('octocat，现在有 2 个构建在运行，1 个在排队。')).toBeInTheDocument()

    // 4 格 KPI
    const kpi = screen.getByRole('region', { name: '系统态势概览' })
    expect(within(kpi).getByText('进行中与排队')).toBeInTheDocument()
    expect(within(kpi).getByText('2 运行中 · 1 排队')).toBeInTheDocument()
    expect(within(kpi).getByText('24 小时成功率')).toBeInTheDocument()
    expect(within(kpi).getByText('80%')).toBeInTheDocument()
    expect(within(kpi).getByText('24 小时失败')).toBeInTheDocument()
    expect(within(kpi).getByText('在线 Runner')).toBeInTheDocument()
    expect(within(kpi).getByText('2 / 3')).toBeInTheDocument()

    // 有离线 Runner 时在首屏给出告警横幅
    expect(screen.getByText('1 台 Runner 离线')).toBeInTheDocument()

    // 正在进行列表（3 条）且带有 job 进度条
    const activeList = screen.getByRole('list', { name: '正在进行' })
    expect(within(activeList).getAllByRole('listitem')).toHaveLength(3)
    expect(within(activeList).getByText('1/4')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '查看全部' })).toHaveAttribute('href', '/runs?state=active')

    // 单 Box 双标签：有失败时默认落「最近失败」
    const failTab = screen.getByRole('tab', { name: /最近失败/ })
    const mineTab = screen.getByRole('tab', { name: /我发起的/ })
    expect(failTab).toHaveAttribute('aria-selected', 'true')
    expect(mineTab).toHaveAttribute('aria-selected', 'false')
    expect(screen.getByRole('link', { name: '全部失败' })).toHaveAttribute('href', '/runs?state=failed')
    expect(within(screen.getByRole('list', { name: '最近失败' })).getAllByRole('listitem')).toHaveLength(2)

    // 切到「我发起的」：已从正在进行中去重 #413（原始 3 条 -> 去重后 2 条）
    await userEvent.click(mineTab)
    expect(mineTab).toHaveAttribute('aria-selected', 'true')
    const mineList = screen.getByRole('list', { name: '我发起的' })
    expect(within(mineList).getAllByRole('listitem')).toHaveLength(2)
    expect(within(mineList).queryByRole('link', { name: /#413/ })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: '全部' })).toHaveAttribute('href', '/runs?actor=octocat')
    expect(screen.queryByText('完成初始设置')).not.toBeInTheDocument()
  })

  it('无失败时双标签默认落「我发起的」，且标签切换通过 sessionStorage 保留', async () => {
    const noFail = withData(envelope(fixture), { Failures: [] })
    const first = renderPage(noFail)
    expect(screen.getByRole('tab', { name: /我发起的/ })).toHaveAttribute('aria-selected', 'true')
    await userEvent.click(screen.getByRole('tab', { name: /最近失败/ }))
    expect(within(screen.getByRole('tabpanel')).getByText('最近没有失败的构建')).toBeInTheDocument()
    first.unmount()

    renderPage(noFail)
    expect(screen.getByRole('tab', { name: /最近失败/ })).toHaveAttribute('aria-selected', 'true')
  })

  it('我发起的构建全部在进行中时，去重后显示温和单行说明而非重复渲染', async () => {
    const onlyActiveMine = withData(envelope(fixture), {
      Mine: [fixture.Data.Running[0]],
    })
    renderPage(onlyActiveMine)
    await userEvent.click(screen.getByRole('tab', { name: /我发起的/ }))
    expect(screen.getByText('你最近发起的构建当前都在上方「正在进行」中显示。')).toBeInTheDocument()
  })

  it('右侧栏显示 24 小时统计，Runner 按异常/忙碌优先排序并直链详情页', () => {
    renderPage(envelope(fixture))
    const aside = screen.getByRole('complementary', { name: '统计和 Runner' })
    expect(within(aside).getByText('80%').parentElement).toHaveTextContent('成功率 80% · 共 23 个构建')
    expect(within(aside).getByRole('link', { name: /失败\s*3/ })).toHaveAttribute('href', '/runs?state=failed')
    expect(within(aside).getByText('2 在线，1 离线，3 个任务')).toBeInTheDocument()

    // 排序：离线 linux-01 -> 暂停 mini-02 -> 忙碌 mini-01
    const runnerLinks = within(aside)
      .getAllByRole('link')
      .filter((a) => (a.getAttribute('href') ?? '').startsWith('/runners/detail/'))
    expect(runnerLinks.map((a) => a.textContent)).toEqual(['linux-01', 'mini-02', 'mini-01'])
    expect(runnerLinks[0]).toHaveAttribute('href', '/runners/detail/linux-01')
    expect(runnerLinks[2]).toHaveAttribute('href', '/runners/detail/mini-01')
  })

  it('无接单 Runner 或全部已吊销时展示告警横幅；全健康时不显示 Runner 告警', () => {
    const noAccept = withData(envelope(fixture), {
      RunnerCounts: { Total: 2, Online: 1, Accepting: 0, Paused: 1, Offline: 1, Revoked: 0, Jobs: 0 },
    })
    const first = renderPage(noAccept)
    expect(screen.getByText('当前没有接单中的 Runner')).toBeInTheDocument()
    expect(screen.getByText('1 台离线，1 台已暂停接单；新的构建会排队等待。')).toBeInTheDocument()
    first.unmount()

    const allRevoked = withData(envelope(fixture), {
      Queued: [],
      RunnerCounts: { Total: 2, Online: 0, Accepting: 0, Paused: 0, Offline: 0, Revoked: 2, Jobs: 0 },
    })
    const second = renderPage(allRevoked)
    expect(screen.getByText('当前没有接单中的 Runner')).toBeInTheDocument()
    expect(screen.getByText('还没有可用的 Runner；注册一台后才能执行构建。')).toBeInTheDocument()
    second.unmount()

    const healthy = withData(envelope(fixture), {
      RunnerCounts: { Total: 2, Online: 2, Accepting: 2, Paused: 0, Offline: 0, Revoked: 0, Jobs: 1 },
    })
    renderPage(healthy)
    expect(screen.queryByText('当前没有接单中的 Runner')).not.toBeInTheDocument()
    expect(screen.queryByText(/台 Runner 离线/)).not.toBeInTheDocument()
  })

  it('24 小时失败为 0 但存在更早的最近失败记录时，KPI 副文案与下方列表一致', () => {
    const oldFailuresOnly = withData(envelope(fixture), {
      Stats: { ...fixture.Data.Stats, Failed: 0 },
    })
    renderPage(oldFailuresOnly)
    const kpi = screen.getByRole('region', { name: '系统态势概览' })
    expect(within(kpi).getByText('下方列出最近 2 次失败')).toBeInTheDocument()
    expect(within(kpi).queryByText('最近没有失败的构建')).not.toBeInTheDocument()
  })

  it('管理员看到初始设置清单和进度', () => {
    renderPage(envelope(setupFixture))
    expect(screen.getByRole('heading', { name: '完成初始设置' })).toBeInTheDocument()
    expect(screen.getAllByText('已完成 2 / 4').length).toBeGreaterThan(0)
    expect(screen.getAllByLabelText('已完成')).toHaveLength(2)
    expect(screen.getAllByLabelText('未完成')).toHaveLength(2)
  })

  it('没有数据时进行中区块折叠为单行安静状态，无 Me 时不显示我发起的标签页', () => {
    renderPage(envelope(emptyFixture))
    expect(screen.getByText('现在没有正在运行的构建。')).toBeInTheDocument()
    expect(screen.getByText('现在没有构建在跑')).toBeInTheDocument()
    expect(screen.queryByRole('tab', { name: /我发起的/ })).not.toBeInTheDocument()
    expect(screen.getAllByText('过去 24 小时没有构建。').length).toBeGreaterThan(0)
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
  it('英文：说明、KPI、Runner 告警、双标签、统计和初始设置清单都按英文显示，无中文残留', () => {
    renderPage(envelope(setupFixture), '/', { locale: 'en' })
    expect(document.title).toBe('Overview · Kiln')
    expect(screen.getByRole('heading', { name: 'Finish setting up' })).toBeInTheDocument()
    expect(screen.getAllByText('2 of 4 done').length).toBeGreaterThan(0)
    expect(screen.getByText('Turn off admin token sign-in')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Turn off' })).toHaveAttribute('href', '/settings/account')
    expect(screen.getByRole('heading', { name: 'Last 24 hours' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Start a build' })).toHaveAttribute('href', '/runs/new')
    expect(screen.getByText('1 runner is offline')).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Recent failures/ })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /Started by me/ })).toBeInTheDocument()
    expect(chineseLeft(document.body)).toEqual([])
  })

  it('切换语言后立即更新，统计和 Runner 摘要的复数正确', async () => {
    renderPage(envelope(fixture))
    await switchLocale('English')
    expect(screen.getByText('Hi octocat. Builds right now: 2 running, 1 queued.')).toBeInTheDocument()
    const aside = screen.getByRole('complementary', { name: 'Statistics and runners' })
    expect(within(aside).getByText('80%').parentElement).toHaveTextContent('Success rate 80% · 23 builds')
    expect(within(aside).getByText('2 online, 1 offline, 3 jobs')).toBeInTheDocument()
    expect(within(aside).getByRole('link', { name: /Failed\s*3/ })).toHaveAttribute('href', '/runs?state=failed')
    expect(screen.getByText('1 accepting · 3 jobs')).toBeInTheDocument()
    expect(document.title).toBe('Overview · Kiln')
    expect(chineseLeft(document.body)).toEqual([])
  })
})
