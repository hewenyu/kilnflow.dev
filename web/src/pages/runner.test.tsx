import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/runner.json'
import failed from '../../dev/fixtures/runner.failed.json'
import { chineseLeft, envelope, renderPage, switchLocale, withData } from '../test/render'
import { json, stubFetch } from '../test/fetch'
import { stubSubmit } from './settings/testing'

afterEach(() => {
  vi.unstubAllGlobals()
})

const section = (name: string) => within(screen.getByRole('region', { name }))
const member = { Session: { Login: 'lin-design', Admin: false, ViaToken: false, Bound: false } }

describe('定时刷新（审计）', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('有正在执行的 job 时每 5 秒刷新', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const calls = stubFetch(() => json(envelope(fixture)))
    renderPage(envelope(fixture), '/runners/detail/mini-01')
    await act(() => vi.advanceTimersByTimeAsync(5000))
    expect(calls.map((c) => c.url)).toEqual(['/runners/detail/mini-01'])
  })

  it('没有正在执行的 job、没有升级时不轮询', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const idle = withData(envelope(fixture), { Runner: { ...fixture.Data.Runner, Jobs: [], Upgrade: null } })
    const calls = stubFetch(() => json(idle))
    renderPage(idle, '/runners/detail/mini-01')
    await act(() => vi.advanceTimersByTimeAsync(15_000))
    expect(calls).toHaveLength(0)
  })
})

describe('Runner 详情页控制闭环与 3 层布局', () => {
  it('页头直接提供暂停接单与 ... 吊销操作（携带 return_to=detail），消除回列表页死胡同', async () => {
    const calls = stubSubmit('/runners/detail/mini-01')
    renderPage(envelope(fixture), '/runners/detail/mini-01')
    expect(screen.getByRole('heading', { level: 1, name: 'mini-01' })).toBeInTheDocument()
    expect(screen.queryByText(/在 Runner 列表中操作/)).not.toBeInTheDocument()

    // 4 格 KPI
    const kpi = within(screen.getByRole('region', { name: 'Runner 核心指标' }))
    expect(kpi.getByText('2 / 4')).toBeInTheDocument()
    expect(kpi.getByText('2 / 8 核')).toBeInTheDocument()
    expect(kpi.getByRole('link', { name: /本地缓存/ })).toHaveAttribute('href', '/runners/cache/mini-01')

    // 页头暂停接单提交 return_to=detail
    await userEvent.click(screen.getByRole('button', { name: '暂停接单…' }))
    const drainDialog = await screen.findByRole('alertdialog')
    expect(within(drainDialog).getByText('暂停 mini-01 接收新任务？')).toBeInTheDocument()
    await userEvent.click(within(drainDialog).getByRole('button', { name: '确认暂停接单' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const drainPost = calls.find((c) => c.method === 'POST')
    expect(drainPost?.url).toBe('/runners/mini-01/drain')
    expect(drainPost?.body.get('return_to')).toBe('detail')

    // 页头 ... 菜单吊销提交 return_to=detail 并带上 LeaseTTL 文案
    await userEvent.click(screen.getByRole('button', { name: 'mini-01 的更多操作' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: '吊销…' }))
    const revokeDialog = await screen.findByRole('alertdialog')
    expect(within(revokeDialog).getByText('吊销 mini-01？')).toBeInTheDocument()
    expect(within(revokeDialog).getByText(/约 1 分钟后/)).toBeInTheDocument()
    await userEvent.click(within(revokeDialog).getByRole('button', { name: '确认吊销 mini-01' }))
    await waitFor(() => expect(calls.filter((c) => c.method === 'POST')).toHaveLength(2))
    const revokePost = calls.filter((c) => c.method === 'POST')[1]
    expect(revokePost?.url).toBe('/runners/mini-01/revoke')
    expect(revokePost?.body.get('return_to')).toBe('detail')
  })

  it('已暂停节点在页头提供恢复接单（return_to=detail）', async () => {
    const calls = stubSubmit('/runners/detail/mini-02')
    renderPage(envelope(failed), '/runners/detail/mini-02')
    await userEvent.click(screen.getByRole('button', { name: '恢复接单' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/runners/mini-02/undrain')
    expect(post?.body.get('return_to')).toBe('detail')
  })

  it('已吊销节点删除时不带 return_to=detail', async () => {
    const delCalls = stubSubmit('/runners')
    const revokedRunner = { ...fixture.Data.Runner, Revoked: true, Online: false, Accepting: false, Jobs: [] }
    renderPage(withData(envelope(fixture), { Runner: revokedRunner }), '/runners/detail/mini-01')
    await userEvent.click(screen.getByRole('button', { name: 'mini-01 的更多操作' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: '删除…' }))
    const dialog = await screen.findByRole('alertdialog')
    await userEvent.click(within(dialog).getByRole('button', { name: '确认删除 mini-01' }))
    await waitFor(() => expect(delCalls.some((c) => c.method === 'POST')).toBe(true))
    const delPost = delCalls.find((c) => c.method === 'POST')
    expect(delPost?.url).toBe('/runners/mini-01/delete')
    expect(delPost?.body.get('return_to')).toBeNull()
  })

  it('展示运行中任务卡片、进行中升级与取消操作；低层升级诊断默认折叠并可按需展开', async () => {
    const calls = stubSubmit('/runners/detail/mini-01')
    renderPage(envelope(fixture), '/runners/detail/mini-01')

    expect(section('运行中任务').getByRole('link', { name: 'build (darwin/arm64)' })).toHaveAttribute('href', '/jobs/9812')

    const up = section('升级')
    expect(up.getByText('正在下载：0.4.3')).toBeInTheDocument()
    expect(up.getByText(/请求从 0.4.2 升级到 0.4.3/)).toBeInTheDocument()
    // 正常升级中默认折叠包名/registry/启动器 6 项诊断字段
    expect(up.queryByText('@yuebanlaosiji/kilnflow-runner-darwin-arm64')).not.toBeInTheDocument()
    await userEvent.click(up.getByRole('button', { name: /展开升级诊断信息/ }))
    expect(up.getByText('@yuebanlaosiji/kilnflow-runner-darwin-arm64')).toBeInTheDocument()
    expect(up.getByText('https://registry.npmjs.org/')).toBeInTheDocument()
    expect(up.getByText('（官方）')).toBeInTheDocument()

    await userEvent.click(up.getByRole('button', { name: '取消升级…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText('取消 mini-01 升级到 0.4.3？')).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '取消升级' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.url).toBe('/runners/upgrade/mini-01/cancel')

    // 有 pending 记录时升级历史自动展开
    const history = within(screen.getByRole('table', { name: '升级记录' }))
    expect(history.getByText('0.4.2 → 0.4.3')).toBeInTheDocument()
    expect(history.getByText('进行中')).toBeInTheDocument()
  })

  it('上一次升级失败时自动展开升级诊断与升级记录，确认后重新升级到最新版本', async () => {
    const calls = stubSubmit('/runners/detail/mini-02')
    renderPage(envelope(failed), '/runners/detail/mini-02')
    const up = section('升级')
    expect(up.getByText('升级到 0.4.3 失败')).toBeInTheDocument()
    expect(up.getByText('0.4.3 连续 3 次启动后没有连上 Server，已回滚到 0.4.2')).toBeInTheDocument()
    // 失败时诊断面板自动展开
    expect(up.getByText('@yuebanlaosiji/kilnflow-runner-darwin-arm64')).toBeInTheDocument()

    await userEvent.click(up.getByRole('button', { name: '升级到 0.4.3…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/等正在执行的 1 个任务结束后切换/)).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '升级' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/runners/upgrade/mini-02/start')
    expect(post?.body.get('version')).toBe('0.4.3')

    const history = within(screen.getByRole('table', { name: '升级记录' }))
    expect(history.getByText('失败')).toBeInTheDocument()
    expect(history.getByText('已完成')).toBeInTheDocument()
  })

  it('升级失败原文在 u.Request.Error 为空时兜底展示 u.Error', () => {
    const r = failed.Data.Runner
    renderPage(
      withData(envelope(failed), {
        Runner: {
          ...r,
          Upgrade: {
            ...r.Upgrade,
            Error: 'runner-reported rollback failure',
            Request: { ...r.Upgrade.Request, Error: '' },
          },
        },
      }),
      '/runners/detail/mini-02',
    )
    expect(screen.getAllByText('runner-reported rollback failure').length).toBeGreaterThanOrEqual(2)
  })

  it('升级记录全部成功且无 pending 时默认折叠为单行摘要，点击可展开', async () => {
    const succeededOnly = failed.Data.History.filter((h) => h.State === 'succeeded')
    renderPage(withData(envelope(failed), { History: succeededOnly }), '/runners/detail/mini-02')
    expect(screen.queryByRole('table', { name: '升级记录' })).not.toBeInTheDocument()
    expect(screen.getByText('最近：0.4.1 → 0.4.2（已完成）')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: /升级记录/ }))
    const tableEl = screen.getByRole('table', { name: '升级记录' })
    expect(within(tableEl).getByText('0.4.1 → 0.4.2')).toBeInTheDocument()
  })

  it('检查更新直接提交', async () => {
    const calls = stubSubmit('/runners/detail/mini-02')
    renderPage(envelope(failed), '/runners/detail/mini-02')
    await userEvent.click(section('升级').getByRole('button', { name: '检查更新' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.url).toBe('/runners/upgrade/mini-02/check')
  })

  it('等待检查时按钮不可用', () => {
    const r = failed.Data.Runner
    renderPage(withData(envelope(failed), { Runner: { ...r, Upgrade: { ...r.Upgrade, CheckPending: true } } }), '/runners/detail/mini-02')
    expect(screen.getByRole('button', { name: '检查更新' })).toBeDisabled()
  })

  it('成员看不到管理与升级操作，不能升级时说明原因', () => {
    const r = failed.Data.Runner
    const reason = { id: 'upgradeReason.noLauncher', params: { program: 'kiln-runner' } }
    renderPage(
      withData(envelope(failed, member), {
        Runner: { ...r, Upgrade: { ...r.Upgrade, Launcher: false, CanUpgrade: false, Reason: reason, Request: null } },
        History: [],
      }),
      '/runners/detail/mini-02',
    )
    expect(screen.queryByRole('button', { name: /暂停接单|恢复接单|更多操作|升级到|检查更新/ })).not.toBeInTheDocument()
    expect(section('升级').getByText('升级需要管理员。')).toBeInTheDocument()
    expect(screen.getByText('还没有升级过。')).toBeInTheDocument()
  })
})

describe('Runner 详情页（英文与切换语言）', () => {
  const rawZH = ['0.4.3 连续 3 次启动后没有连上 Server，已回滚到 0.4.2']

  it('英文：KPI、概况、升级与历史均按英文显示且无残留中文', () => {
    renderPage(envelope(failed), '/runners/detail/mini-02', { locale: 'en' })
    const up = section('Upgrade')
    expect(up.getByText('Upgrade to 0.4.3 failed')).toBeInTheDocument()
    expect(up.getByRole('button', { name: 'Upgrade to 0.4.3…' })).toBeInTheDocument()
    const history = within(screen.getByRole('table', { name: 'Upgrade history' }))
    expect(history.getByRole('columnheader', { name: 'Requested by' })).toBeInTheDocument()
    expect(history.getByText('Failed')).toBeInTheDocument()
    expect(history.getAllByText('Failed')[0]?.closest('td')).toHaveAttribute('data-label', 'State')
    expect(chineseLeft(document.body, rawZH)).toEqual([])
  })

  it('升级确认对话框打开时切换语言保持打开并切换文字', async () => {
    renderPage(envelope(failed), '/runners/detail/mini-02')
    await userEvent.click(section('升级').getByRole('button', { name: '升级到 0.4.3…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/等正在执行的 1 个任务结束后切换/)).toBeInTheDocument()
    await switchLocale('English')
    expect(screen.getByRole('alertdialog')).toBe(dialog)
    expect(within(dialog).getByText(/It switches after its 1 running job finishes/)).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: 'Upgrade' })).toBeInTheDocument()
  })
})
