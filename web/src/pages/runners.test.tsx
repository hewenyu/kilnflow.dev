import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/runners.json'
import emptyFixture from '../../dev/fixtures/runners.empty.json'
import noAcceptFixture from '../../dev/fixtures/runners.noaccept.json'
import offlineFixture from '../../dev/fixtures/runners.offline.json'
import { chineseLeft, envelope, renderPage, switchLocale, tFor, withData } from '../test/render'
import { filteredText, runnersURL } from './runners'
import { parseRunnersUIState, RUNNERS_UI_STORAGE_KEY } from './runners/state'

let posts: { url: string; body: string }[] = []
let gets: string[] = []

beforeEach(() => {
  posts = []
  gets = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = input instanceof Request ? input.url : String(input)
      if (init?.method === 'POST') {
        posts.push({ url, body: init.body instanceof URLSearchParams ? init.body.toString() : '' })
        return Promise.resolve(new Response(JSON.stringify({ Redirect: '/runners?flash=ok' }), { headers: { 'Content-Type': 'application/json' } }))
      }
      gets.push(url)
      return Promise.resolve(new Response(JSON.stringify(envelope(fixture)), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

const row = (name: string) => {
  const h = screen.getByRole('heading', { level: 3, name })
  const li = h.closest('li')
  if (!li) throw new Error(`没有 ${name} 的行`)
  return within(li)
}

describe('Runner 控制中心（/runners）', () => {
  it('展示 PageHeader、4 格 KPI 卡片与条件异常区，默认隐藏已吊销且按 pool 分组', () => {
    renderPage(envelope(fixture), '/runners')
    expect(screen.getByText('执行 job 的机器（kiln-runner），只向 Server 发出站连接。')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Runner 升级' })).toHaveAttribute('href', '/settings/runner-upgrade')
    expect(screen.getByRole('link', { name: '注册新的 Runner' })).toHaveAttribute('href', '/runners/new')
    expect(screen.getByRole('button', { name: '状态、各列和操作是什么意思' })).toBeInTheDocument()
    // 顶部不再直接铺开 12 项 <details> 术语表
    expect(document.querySelector('details')).toBeNull()

    const kpi = within(screen.getByRole('region', { name: 'Runner 态势概览' }))
    expect(kpi.getByText('1 / 3')).toBeInTheDocument()
    expect(kpi.getByText('3')).toBeInTheDocument()
    expect(kpi.getByText(/已分配 3 \/ 18 核/)).toBeInTheDocument()

    // 异常区自动置顶升级失败（mini-02）与离线（linux-01）
    const attn = within(screen.getByRole('region', { name: /需立即关注/ }))
    expect(attn.getByRole('link', { name: 'mini-02' })).toHaveAttribute('href', '/runners/detail/mini-02')
    expect(attn.getByText('0.4.3 连续 3 次启动后没有连上 Server，已回滚到 0.4.2')).toBeInTheDocument()
    expect(attn.getByRole('link', { name: 'linux-01' })).toHaveAttribute('href', '/runners/detail/linux-01')

    // 默认范围「活跃」隐藏已吊销的 mac-02；按 pool 分组时行内不重复 pool 标签
    expect(screen.queryByRole('heading', { level: 3, name: 'mac-02' })).not.toBeInTheDocument()
    const mini = row('mini-01')
    expect(mini.getByRole('link', { name: 'mini-01' })).toHaveAttribute('href', '/runners/detail/mini-01')
    expect(mini.getByText('接单中')).toBeInTheDocument()
    expect(mini.queryByText('default')).not.toBeInTheDocument()
    expect(mini.getByRole('link', { name: 'build (darwin/arm64)' })).toHaveAttribute('href', '/jobs/9812')
    expect(mini.getByText('+1 个任务')).toBeInTheDocument()
    expect(mini.getByRole('link', { name: 'mini-01 的本地缓存' })).toHaveTextContent('缓存 3.2 GiB')
    expect(mini.getByRole('link', { name: 'mini-01 的升级：正在下载：0.4.3' })).toHaveAttribute('href', '/runners/detail/mini-01')
    expect(screen.getByText(/共 4 台，更新于/)).toHaveTextContent(/共 4 台，更新于 \d\d:\d\d:\d\d，每 5 秒自动更新。/)
  })

  it('全部健康时需关注 KPI 显示绿勾「一切正常」，不渲染异常区', () => {
    const healthy = fixture.Data.Runners.slice(0, 1).map((r) => ({
      ...r,
      Upgrade: { ...r.Upgrade, State: 'idle', Request: null, CanUpgrade: false, Latest: '0.4.2', Reason: '' },
    }))
    const counts = { Total: 1, Online: 1, Accepting: 1, Paused: 0, Offline: 0, Revoked: 0, Jobs: 0 }
    renderPage(withData(envelope(fixture), { Runners: healthy, Counts: counts, Pools: ['default'] }), '/runners')
    expect(screen.getByText('一切正常')).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: /需立即关注/ })).not.toBeInTheDocument()
  })

  it('客户端即时搜索（含运行中任务与仓库）、范围胶囊、平台/类型/分组筛选可用', async () => {
    renderPage(envelope(fixture), '/runners')
    const search = screen.getByRole('textbox', { name: /搜索名称/ })
    await userEvent.type(search, 'notes-app')
    expect(screen.getByRole('heading', { level: 3, name: 'mini-02' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'mini-01' })).not.toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'linux-01' })).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    expect(screen.getByRole('heading', { level: 3, name: 'mini-01' })).toBeInTheDocument()

    // 切到「已吊销」胶囊可看到 mac-02
    const scopeGroup = within(screen.getByRole('group', { name: '按状态范围筛选' }))
    await userEvent.click(scopeGroup.getByRole('button', { name: /已吊销/ }))
    expect(screen.getByRole('heading', { level: 3, name: 'mac-02' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'mini-01' })).not.toBeInTheDocument()

    // 切到「平铺列表」后行内显示 pool 标签
    await userEvent.click(scopeGroup.getByRole('button', { name: /活跃/ }))
    await userEvent.selectOptions(screen.getByRole('combobox', { name: '分组方式' }), 'flat')
    expect(row('mini-01').getByText('default')).toBeInTheDocument()

    // 切到「按平台分组」
    await userEvent.selectOptions(screen.getByRole('combobox', { name: '分组方式' }), 'platform')
    expect(screen.getByRole('region', { name: 'darwin/arm64, linux/arm64' })).toBeInTheDocument()
  })

  it('超过 3 个 pool 时自动折叠空闲健康 pool，搜索时自动展开命中分组，一键展开/折叠生效', async () => {
    const base = fixture.Data.Runners[0]
    if (!base) throw new Error('缺少基准 fixture runner')
    const healthyUpgrade = { ...base.Upgrade, State: 'idle', Request: null, CanUpgrade: false, Latest: '0.4.2', Reason: '' }
    const runners = [
      { ...base, ID: 1, Name: 'busy-1', Pool: 'p-busy', Upgrade: healthyUpgrade },
      { ...base, ID: 2, Name: 'off-1', Pool: 'p-off', Online: false, Accepting: false, Jobs: [], Upgrade: healthyUpgrade },
      { ...base, ID: 3, Name: 'idle-a', Pool: 'p-idle-a', Jobs: [], Upgrade: healthyUpgrade },
      { ...base, ID: 4, Name: 'idle-b', Pool: 'p-idle-b', Jobs: [], Upgrade: healthyUpgrade },
    ]
    const counts = { Total: 4, Online: 3, Accepting: 3, Paused: 0, Offline: 1, Revoked: 0, Jobs: 2 }
    renderPage(
      withData(envelope(fixture), {
        Runners: runners,
        Counts: counts,
        Pools: ['p-busy', 'p-off', 'p-idle-a', 'p-idle-b'],
      }),
      '/runners',
    )

    expect(screen.getByRole('heading', { level: 3, name: 'busy-1' })).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'off-1' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'idle-a' })).not.toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'idle-b' })).not.toBeInTheDocument()

    // 搜索命中折叠中的 pool 自动展开，且筛选状态下仍可手动折叠
    const search = screen.getByRole('textbox', { name: /搜索名称/ })
    await userEvent.type(search, 'idle-a')
    expect(screen.getByRole('heading', { level: 3, name: 'idle-a' })).toBeInTheDocument()
    const idleToggle = within(screen.getByRole('region', { name: 'p-idle-a' })).getByRole('button', { name: /p-idle-a/ })
    await userEvent.click(idleToggle)
    expect(screen.queryByRole('heading', { level: 3, name: 'idle-a' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    expect(screen.queryByRole('heading', { level: 3, name: 'idle-a' })).not.toBeInTheDocument()

    // 一键全部展开与全部折叠
    await userEvent.click(screen.getByRole('button', { name: '全部展开' }))
    expect(screen.getByRole('heading', { level: 3, name: 'idle-a' })).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'idle-b' })).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '全部折叠' }))
    expect(screen.queryByRole('heading', { level: 3, name: 'busy-1' })).not.toBeInTheDocument()
  })

  it('行尾检查器弹窗展示完整规格、进度条、limits、完整版本号复制、运行中任务与升级诊断，打开时暂停自动刷新', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    renderPage(envelope(fixture), '/runners')

    await userEvent.click(row('mini-01').getByRole('button', { name: '查看 mini-01 详情面板' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('10 核 / 16.0 GiB')).toBeInTheDocument()
    expect(within(dialog).getByText('2 核 / 4.0 GiB')).toBeInTheDocument()
    expect(within(dialog).getByText('8 核 / 12.0 GiB')).toBeInTheDocument()
    expect(within(dialog).getByText('oci 上限 8 核 / 7.7 GiB')).toBeInTheDocument()
    expect(within(dialog).getByRole('progressbar', { name: 'CPU 已分配 25%' })).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: '复制 mini-01 的完整版本号' })).toBeInTheDocument()
    expect(within(dialog).getByRole('link', { name: 'build (darwin/arm64)' })).toHaveAttribute('href', '/jobs/9812')
    expect(within(dialog).getByRole('link', { name: 'test' })).toHaveAttribute('href', '/jobs/9815')

    // 弹窗打开期间暂停 5 秒自动刷新
    await act(() => vi.advanceTimersByTimeAsync(10_000))
    expect(gets).toHaveLength(0)

    await userEvent.click(within(dialog).getByRole('button', { name: '关闭' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('点击问号图标打开 12 项术语帮助弹窗', async () => {
    renderPage(envelope(fixture), '/runners')
    await userEvent.click(screen.getByRole('button', { name: '状态、各列和操作是什么意思' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('状态、各列和操作是什么意思')).toBeInTheDocument()
    expect(dialog).toHaveTextContent('这是静态规格，不是实时占用')
    expect(dialog).toHaveTextContent('调度按声明的资源记账')
    expect(dialog).toHaveTextContent('点击查看清单、上一次清理的结果')
  })

  it('行尾 ... 菜单中的暂停、吊销与删除保留完整确认对话框语义，暂停节点提供快捷恢复按钮', async () => {
    renderPage(envelope(fixture), '/runners')

    // 暂停接单先确认
    await userEvent.click(row('mini-01').getByRole('button', { name: 'mini-01 的更多操作' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: '暂停接单…' }))
    const drainDialog = await screen.findByRole('alertdialog')
    expect(within(drainDialog).getByText('暂停 mini-01 接收新任务？')).toBeInTheDocument()
    expect(within(drainDialog).getByText('正在执行的 2 个任务继续执行到结束，不会被中断。')).toBeInTheDocument()
    await userEvent.click(within(drainDialog).getByRole('button', { name: '取消' }))
    expect(posts).toHaveLength(0)

    // 快捷恢复接单直接提交
    await userEvent.click(row('mini-02').getByRole('button', { name: '恢复接单' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/runners/mini-02/undrain')

    // 吊销先确认并带上筛选字段
    await userEvent.click(row('mini-01').getByRole('button', { name: 'mini-01 的更多操作' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: '吊销…' }))
    const revokeDialog = await screen.findByRole('alertdialog')
    expect(within(revokeDialog).getByText('吊销 mini-01？')).toBeInTheDocument()
    expect(within(revokeDialog).getByText(/正在执行的 2 个任务（build \(darwin\/arm64\)、test）会被中断/)).toBeInTheDocument()
    await userEvent.click(within(revokeDialog).getByRole('button', { name: '确认吊销 mini-01' }))
    await waitFor(() => expect(posts).toHaveLength(2))
    expect(posts[1]?.url).toBe('/runners/mini-01/revoke')
    const body = new URLSearchParams(posts[1]?.body)
    expect(body.get('state')).toBe('')
    expect(body.get('pool')).toBe('')
    expect(body.get('csrf')).toBe('preview')
  })

  it('已吊销节点只能重新注册或删除', async () => {
    renderPage(envelope(fixture), '/runners')
    const scopeGroup = within(screen.getByRole('group', { name: '按状态范围筛选' }))
    await userEvent.click(scopeGroup.getByRole('button', { name: /已吊销/ }))

    await userEvent.click(row('mac-02').getByRole('button', { name: 'mac-02 的更多操作' }))
    expect(await screen.findByRole('menuitem', { name: '重新注册…' })).toHaveAttribute('href', '/runners/new?name=mac-02&pool=default')
    await userEvent.click(screen.getByRole('menuitem', { name: '删除…' }))
    const delDialog = await screen.findByRole('alertdialog')
    expect(within(delDialog).getByText('删除 mac-02？')).toBeInTheDocument()
    await userEvent.click(within(delDialog).getByRole('button', { name: '确认删除 mac-02' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/runners/mac-02/delete')
  })

  it('已吊销但仍有未结束任务的节点禁用删除并说明原因', async () => {
    const busyRevoked = fixture.Data.Runners.map((r) => (r.Name === 'mac-02' ? { ...r, Jobs: fixture.Data.Runners[0]?.Jobs ?? [] } : r))
    renderPage(withData(envelope(fixture), { Runners: busyRevoked }), '/runners')
    const scopeGroup = within(screen.getByRole('group', { name: '按状态范围筛选' }))
    await userEvent.click(scopeGroup.getByRole('button', { name: /已吊销/ }))
    await userEvent.click(row('mac-02').getByRole('button', { name: 'mac-02 的更多操作' }))
    expect(await screen.findByRole('menuitem', { name: '2 个任务结束后可以删除' })).toHaveAttribute('aria-disabled', 'true')
  })

  it('成员看不到注册入口、升级设置和管理菜单，但仍可使用检查器与帮助弹窗', () => {
    const env = envelope(fixture, { Session: { Login: 'lin-design', Admin: false, ViaToken: false, Bound: false } })
    renderPage(env, '/runners')
    expect(screen.queryByRole('link', { name: /注册新的 Runner/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Runner 升级' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /更多操作|恢复接单/ })).not.toBeInTheDocument()
    expect(row('mini-01').getByRole('button', { name: '查看 mini-01 详情面板' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '状态、各列和操作是什么意思' })).toBeInTheDocument()
  })

  it('sessionStorage 持久化状态并在失效筛选条件出现时自动对账恢复，避免落入静默空态', () => {
    window.sessionStorage.setItem(
      RUNNERS_UI_STORAGE_KEY,
      JSON.stringify({
        scope: 'revoked',
        search: '',
        pool: 'nonexistent-pool',
        platform: 'windows/amd64',
        kind: 'ephemeral',
        groupBy: 'flat',
        expandedGroups: {},
      }),
    )
    const noRevoked = fixture.Data.Runners.filter((r) => !r.Revoked)
    const counts = { ...fixture.Data.Counts, Total: noRevoked.length, Revoked: 0 }
    renderPage(withData(envelope(fixture), { Runners: noRevoked, Counts: counts }), '/runners')
    // 自动对账后回退到 active 并清除无效 pool/platform/kind，保留有效的 groupBy=flat
    expect(screen.getByRole('heading', { level: 3, name: 'mini-01' })).toBeInTheDocument()
    expect(screen.getByRole('combobox', { name: '分组方式' })).toHaveValue('flat')
  })

  it('兼容 URL 书签（?state=offline）：胶囊计数同口径、不污染 sessionStorage 中的 platform/kind、空态清空筛选同步清状态并跳转', async () => {
    window.sessionStorage.setItem(
      RUNNERS_UI_STORAGE_KEY,
      JSON.stringify({
        scope: 'active',
        search: '',
        pool: '',
        platform: 'darwin/arm64',
        kind: 'ephemeral',
        groupBy: 'pool',
        expandedGroups: {},
      }),
    )
    renderPage(envelope(offlineFixture), '/runners?state=offline')
    expect(screen.getByText('已筛选，状态：离线；显示 1 台。')).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'linux-01' })).toBeInTheDocument()
    expect(screen.getAllByText('清空筛选')).toHaveLength(1)

    // 胶囊「活跃」与「全部」同口径（均为 1，不会出现 活跃 3 > 全部 1）
    const scopeGroup = within(screen.getByRole('group', { name: '按状态范围筛选' }))
    expect(scopeGroup.getByRole('button', { name: /活跃/ })).toHaveTextContent('活跃1')
    expect(scopeGroup.getByRole('button', { name: /全部/ })).toHaveTextContent('全部1')

    // sessionStorage 中的 platform/kind 未被 URL 子集抹除
    const stored = parseRunnersUIState(JSON.parse(window.sessionStorage.getItem(RUNNERS_UI_STORAGE_KEY) ?? 'null'))
    expect(stored?.platform).toBe('darwin/arm64')
    expect(stored?.kind).toBe('ephemeral')

    // 叠加无匹配搜索后点击空态「清空筛选」按钮，同步重置 sessionStorage 并跳转 /runners
    await userEvent.type(screen.getByRole('textbox', { name: /搜索名称/ }), 'no-such-runner')
    expect(screen.getByText('没有符合筛选条件的 Runner')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    await waitFor(() => expect(gets.some((u) => u.endsWith('/runners'))).toBe(true))
    const afterClear = parseRunnersUIState(JSON.parse(window.sessionStorage.getItem(RUNNERS_UI_STORAGE_KEY) ?? 'null'))
    expect(afterClear?.search).toBe('')
    expect(afterClear?.platform).toBe('')
    expect(afterClear?.kind).toBe('all')
  })

  it('升级失败原文在 u.Request.Error 为空时兜底展示 u.Error（异常区与检查器）', async () => {
    const runners = fixture.Data.Runners.map((r) =>
      r.Name === 'mini-02'
        ? {
            ...r,
            Upgrade: {
              ...r.Upgrade,
              Error: 'fallback rollback error from runner',
              Request: { ...r.Upgrade.Request, Error: '' },
            },
          }
        : r,
    )
    renderPage(withData(envelope(fixture), { Runners: runners }), '/runners')
    expect(within(screen.getByRole('region', { name: /需立即关注/ })).getByText('fallback rollback error from runner')).toBeInTheDocument()

    await userEvent.click(row('mini-02').getByRole('button', { name: '查看 mini-02 详情面板' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('fallback rollback error from runner')).toBeInTheDocument()
  })

  it('无接单告警在异常区提示', () => {
    renderPage(envelope(noAcceptFixture), '/runners')
    expect(screen.getByText('没有在线并接单的 Runner')).toBeInTheDocument()
    expect(screen.getByText('新的任务会一直排队，直到有 Runner 上线或恢复接单。')).toBeInTheDocument()
  })

  it('空列表展示引导注册空态', () => {
    renderPage(envelope(emptyFixture), '/runners')
    expect(screen.getByText('还没有 Runner')).toBeInTheDocument()
  })

  it('弹性、Spot、标称套餐与启动中弹性节点展示完整', async () => {
    const epRunners = fixture.Data.Runners.map((r, i) =>
      i === 0
        ? {
            ...r,
            Name: 'kiln-ep-4c8g',
            Ephemeral: true,
            Spot: true,
            Capacity: {
              Machine: { CPU: '4', Memory: '7.8 GiB' },
              Reserved: { CPU: '0', Memory: '0 MiB' },
              Allocatable: { CPU: '4', Memory: '7.8 GiB' },
              Allocated: { CPU: '0', Memory: '0 MiB' },
              Nominal: { CPU: '4', Memory: '8.0 GiB' },
              Limits: [],
              MaxJobs: 1,
            },
          }
        : r,
    )
    const booting = [
      {
        ID: 7,
        Name: 'kiln-gcp-linux-07',
        TemplateName: 'linux-spot-4c',
        ProviderKind: 'gcp',
        Zone: 'us-central1-a',
        State: 'booting',
        Spot: true,
        CreatedAt: '2026-11-05T04:54:00-08:00',
      },
    ]
    renderPage(withData(envelope(fixture), { Runners: epRunners, BootingElastic: booting }), '/runners')
    expect(row('kiln-ep-4c8g').getByText('弹性 · Spot')).toBeInTheDocument()
    expect(screen.getByText('kiln-gcp-linux-07')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '前往弹性云算力设置查看详情' })).toHaveAttribute('href', '/settings/autoscaling')

    // 检查器展示标称套餐与实测规格
    await userEvent.click(row('kiln-ep-4c8g').getByRole('button', { name: '查看 kiln-ep-4c8g 详情面板' }))
    const dlg = await screen.findByRole('dialog')
    expect(within(dlg).getByText('标称套餐').nextElementSibling).toHaveTextContent('4 核 / 8.0 GiB')
    expect(within(dlg).getByText('实测规格').nextElementSibling).toHaveTextContent('4 核 / 7.8 GiB')
  })

  it('runnersURL 与 filteredText 辅助函数保持与服务端一致', () => {
    expect(runnersURL('', '')).toBe('/runners')
    expect(runnersURL('offline', 'linux')).toBe('/runners?state=offline&pool=linux')
    const data = { Pool: 'linux', Runners: [] }
    expect(filteredText(data, tFor('zh-CN'), '离线')).toBe('已筛选，状态：离线，pool：linux；显示 0 台。')
    expect(filteredText(data, tFor('en'), 'Offline')).toBe('Filtered, state: Offline, pool: linux; showing 0 runners.')
  })
})

describe('Runner 控制中心（英文与语言切换）', () => {
  const rawZH = ['0.4.3 连续 3 次启动后没有连上 Server，已回滚到 0.4.2']

  it('英文界面无残留中文且单复数语法正确', async () => {
    renderPage(envelope(fixture), '/runners', { locale: 'en' })
    const kpi = within(screen.getByRole('region', { name: 'Runner fleet overview' }))
    expect(kpi.getByText('Accepting / active')).toBeInTheDocument()
    expect(kpi.getByText('Needs attention')).toBeInTheDocument()
    expect(screen.getByText(/0 online · 0 jobs/)).toBeInTheDocument()
    expect(screen.queryByText(/\b1 jobs\b/)).not.toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])

    // 打开检查器确认英文完整无残留
    await userEvent.click(row('mini-01').getByRole('button', { name: 'Inspect mini-01' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('10 CPU / 16.0 GiB')).toBeInTheDocument()
    expect(within(dialog).getByText(/oci limit 8 CPU \/ 7\.7 GiB/)).toBeInTheDocument()
    expect(chineseLeft(dialog, rawZH)).toEqual([])
  })

  it('吊销确认框打开时切换语言保持打开并立即更新文字', async () => {
    renderPage(envelope(fixture), '/runners', { locale: 'en' })
    await userEvent.click(row('mini-01').getByRole('button', { name: 'More actions for mini-01' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Revoke…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText('Revoke mini-01?')).toBeInTheDocument()
    expect(within(dialog).getByText(/Its 2 running jobs \(build \(darwin\/arm64\), test\) are interrupted/)).toBeInTheDocument()

    await switchLocale('简体中文')
    expect(screen.getByRole('alertdialog')).toBe(dialog)
    expect(within(dialog).getByText('吊销 mini-01？')).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: '确认吊销 mini-01' })).toBeInTheDocument()
    expect(chineseLeft(dialog)).not.toEqual([])
  })
})
