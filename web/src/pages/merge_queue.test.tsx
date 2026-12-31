import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/merge_queue.json'
import emptyFixture from '../../dev/fixtures/merge_queue.empty.json'
import { liveSeconds } from '../app/live'
import { chineseLeft, envelope, rawStrings, renderPage, switchLocale, withData } from '../test/render'
import { enqueuedBy } from './merge_queue'

let requests: { url: string; method: string; body: string }[] = []

beforeEach(() => {
  requests = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = input instanceof Request ? input.url : String(input)
      requests.push({ url, method: init?.method ?? 'GET', body: init?.body instanceof URLSearchParams ? init.body.toString() : '' })
      const res = init?.method === 'POST' ? { Redirect: '/merge-queue?repo=acme%2Fkiln&flash=ok' } : fixture
      return Promise.resolve(new Response(JSON.stringify(res), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

const member = { Session: { Login: 'lin-design', Admin: false, ViaToken: false, Bound: false } }

describe('合并队列控制中心（Layer 1 & 排队泳道）', () => {
  it('展示 4 格 KPI、顶部异常收件箱与按目标分支拆分的排队泳道，折叠空闲仓库', async () => {
    vi.useFakeTimers({ now: Date.parse('2026-11-08T10:00:00-08:00'), shouldAdvanceTime: true })
    renderPage(envelope(fixture), '/merge-queue')

    expect(screen.getByRole('heading', { level: 1, name: '合并队列' })).toBeInTheDocument()
    const nav = screen.getByRole('navigation', { name: '主导航' })
    expect(within(nav).getByRole('link', { name: /合并队列/ })).toHaveAttribute('aria-current', 'page')
    expect(screen.queryByRole('form', { name: '加入合并队列' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '加入合并队列…' })).toBeInTheDocument()

    const kpi = within(screen.getByRole('region', { name: '合并队列概况' }))
    expect(kpi.getByRole('button', { name: /排队中 PR/ })).toHaveTextContent('3')
    expect(kpi.getByRole('button', { name: /排队中 PR/ })).toHaveTextContent('1 个仓库 · 2 条目标分支')
    expect(kpi.getByRole('button', { name: /需处理异常/ })).toHaveTextContent('4')
    expect(kpi.getByRole('button', { name: /自动打 tag/ })).toHaveTextContent('4')
    expect(kpi.getByRole('button', { name: /最近结果/ })).toHaveTextContent('7')

    const attention = within(screen.getByRole('region', { name: /需要处理的异常/ }))
    expect(attention.getByText('自动打 tag 失败')).toBeInTheDocument()
    expect(attention.getByText('关联 issue 异常')).toBeInTheDocument()
    expect(attention.getByRole('button', { name: '重试' })).toBeInTheDocument()
    expect(attention.getByRole('button', { name: '重试关闭' })).toBeInTheDocument()
    expect(attention.getByRole('button', { name: '标记已处理' })).toBeInTheDocument()

    const mainLane = within(screen.getByRole('list', { name: 'acme/kiln 目标分支 main 排队中的 PR' }))
    const mainRows = mainLane.getAllByRole('listitem')
    expect(mainRows).toHaveLength(1)
    const first = mainRows[0]
    if (!first) throw new Error('main 泳道应有 1 项')
    expect(within(first).getByLabelText('第 1 个')).toBeInTheDocument()
    expect(within(first).getByRole('link', { name: '#104' })).toHaveAttribute('href', 'https://github.com/acme/kiln/pull/104')
    expect(within(first).getByText('正在处理')).toBeInTheDocument()
    expect(within(first).getByText('等待验证：2/3 个 run 已结束')).toBeInTheDocument()
    expect(within(first).getByRole('link', { name: '9f2c4e1a7b3d' })).toHaveAttribute(
      'href',
      'https://github.com/acme/kiln/commit/9f2c4e1a7b3d5c6e8f0a1b2c3d4e5f6a7b8c9d0e',
    )
    expect(within(first).getByText(/由 octocat（加 label）/)).toHaveTextContent(/由 octocat（加 label） 于 .+前 入队/)

    const devLane = within(screen.getByRole('list', { name: 'acme/kiln 目标分支 dev 排队中的 PR' }))
    const devRows = devLane.getAllByRole('listitem')
    expect(devRows).toHaveLength(2)
    const [devHead, devSecond] = devRows
    if (!devHead || !devSecond) throw new Error('dev 泳道应有 2 项')
    expect(within(devHead).getByLabelText('第 1 个')).toBeInTheDocument()
    expect(within(devHead).getByText('正在处理')).toBeInTheDocument()
    expect(within(devSecond).getByLabelText('第 2 个')).toBeInTheDocument()
    expect(within(devSecond).queryByText('正在处理')).not.toBeInTheDocument()
    expect(within(devSecond).getByText('目标 dev · 排在第 2 个')).toBeInTheDocument()

    expect(screen.queryByRole('list', { name: '空闲仓库' })).not.toBeInTheDocument()
    const idleToggle = screen.getByRole('button', { name: /空闲仓库/ })
    expect(idleToggle).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(idleToggle)
    const idleList = within(screen.getByRole('list', { name: '空闲仓库' }))
    expect(idleList.getByRole('link', { name: 'acme/notes' })).toHaveAttribute('href', '/merge-queue?repo=acme%2Fnotes')
  })

  it('无异常时不渲染异常收件箱且 KPI 显示绿色一切正常', () => {
    const q = fixture.Data.Queues[0]
    if (!q) throw new Error('缺少 fixture')
    const healthy = {
      ...q,
      Recent: q.Recent.filter((e) => e.PR === 103),
      AutoTags: (q.AutoTags ?? []).filter((a) => a.State === 'planned'),
    }
    renderPage(withData(envelope(fixture), { Queues: [healthy] }), '/merge-queue')
    expect(screen.queryByRole('region', { name: /需要处理的异常/ })).not.toBeInTheDocument()
    const kpi = within(screen.getByRole('region', { name: '合并队列概况' }))
    expect(kpi.getByText('一切正常')).toBeInTheDocument()
    expect(kpi.getByText('无失败或冲突')).toBeInTheDocument()
  })

  it('异常收件箱内支持一键重试自动打 tag 与处理关联 issue 异常', async () => {
    renderPage(envelope(fixture), '/merge-queue')
    const attention = within(screen.getByRole('region', { name: /需要处理的异常/ }))

    await userEvent.click(attention.getByRole('button', { name: '重试关闭' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'POST')).toBe(true))
    const post = requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/merge-queue/issues/resolve')
    const body = new URLSearchParams(post?.body)
    expect(body.get('repo')).toBe('acme/kiln')
    expect(body.get('pr')).toBe('95')
    expect(body.get('action')).toBe('retry')
  })

  it('管理员确认后把 PR 移出合并队列；成员无任何写操作按钮', async () => {
    const { unmount } = renderPage(envelope(fixture), '/merge-queue')
    const devLane = within(screen.getByRole('list', { name: 'acme/kiln 目标分支 dev 排队中的 PR' }))
    const devHead = devLane.getAllByRole('listitem')[0]
    if (!devHead) throw new Error('缺少 dev 队首')
    await userEvent.click(within(devHead).getByRole('button', { name: '移出' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/去掉 PR 上的 label kiln:merge/)).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '移出合并队列' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'POST')).toBe(true))
    const post = requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/merge-queue/remove')
    const body = new URLSearchParams(post?.body)
    expect(body.get('repo')).toBe('acme/kiln')
    expect(body.get('pr')).toBe('107')
    unmount()

    renderPage(withData(envelope(fixture, member), { Repos: null }), '/merge-queue')
    expect(screen.queryByRole('button', { name: '加入合并队列…' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '移出' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重试关闭' })).not.toBeInTheDocument()
  })

  it('空队列提示引导与定时刷新自动加载新入队 PR', async () => {
    vi.useFakeTimers()
    renderPage(envelope(emptyFixture), '/merge-queue')
    expect(screen.getByText('合并队列是空的')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '加入合并队列…' })).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: '合并队列概况' })).not.toBeInTheDocument()

    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(screen.queryByText('合并队列是空的')).not.toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'acme/kiln 目标分支 main 排队中的 PR' })).toBeInTheDocument()
  })

  it('单仓库视图显示返回全部仓库链接且导出 enqueuedBy 兼容', () => {
    const kiln = fixture.Data.Queues[0]
    renderPage(withData(envelope(fixture), { Repo: 'acme/kiln', Queues: [kiln] }), '/merge-queue?repo=acme/kiln')
    expect(screen.getByRole('heading', { level: 1, name: 'acme/kiln 的合并队列' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '全部仓库' })).toHaveAttribute('href', '/merge-queue')
    expect(screen.queryByRole('button', { name: '按仓库筛选' })).not.toBeInTheDocument()
    expect(enqueuedBy('github:alice')).toBe('alice（加 label）')
  })
})

describe('合并队列（英文、单复数语法与中途切换语言）', () => {
  const rawZH = rawStrings(fixture.Data)
  const labelSelector = '[data-component="Label"]'

  it('英文界面无残留中文，正确呈现单复数语法与三个标签页', async () => {
    vi.useFakeTimers({ now: Date.parse('2026-11-08T10:00:00-08:00'), shouldAdvanceTime: true })
    renderPage(envelope(fixture), '/merge-queue', { locale: 'en' })
    expect(screen.getByRole('heading', { level: 1, name: 'Merge queue' })).toBeInTheDocument()
    expect(document.title).toMatch(/^Merge queue/)

    const kpi = within(screen.getByRole('region', { name: 'Merge queue overview' }))
    expect(kpi.getByText('1 repository · 2 target branches')).toBeInTheDocument()
    expect(kpi.getByText('1 auto-tag failed · 1 issue error · 2 conflicts')).toBeInTheDocument()
    expect(kpi.getByText('1 in progress · 1 planned')).toBeInTheDocument()
    expect(kpi.getByText('3 merged · 4 removed')).toBeInTheDocument()

    const mainLane = within(screen.getByRole('list', { name: 'Queued PRs in acme/kiln for branch main' }))
    expect(mainLane.getByLabelText('Position 1')).toBeInTheDocument()
    expect(mainLane.getByText('Processing')).toBeInTheDocument()
    expect(mainLane.getByText('Waiting for checks: 2/3 runs finished')).toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])

    await userEvent.click(screen.getByRole('tab', { name: /Recent/ }))
    const recent = within(screen.getByRole('list', { name: 'Recently finished PRs in acme/kiln' }))
    expect(recent.getAllByText('Merged', { selector: labelSelector })).toHaveLength(3)
    expect(recent.getAllByText('Conflict: waiting for the author')).toHaveLength(2)
    expect(recent.getByText(/Couldn't close linked issues after 5 attempts; gave up: 403/)).toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])

    await userEvent.click(screen.getByRole('tab', { name: /Auto-tag/ }))
    const tags = within(screen.getByRole('list', { name: 'Auto-tag records for acme/kiln' }))
    const [tagging, failed, planned, skipped] = tags.getAllByRole('listitem')
    if (!tagging || !failed || !planned || !skipped) throw new Error('应有 4 条自动打 tag 记录')
    expect(within(tagging).getByText('Tagging')).toBeInTheDocument()
    expect(within(failed).getByText('Failed')).toBeInTheDocument()
    expect(within(failed).getByText(/Merged outside queue/)).toHaveTextContent(', 3 attempts')
    expect(within(planned).getByText(/Merged via queue/)).toHaveTextContent('(kiln[bot], bot)')
    expect(within(skipped).getByText('Skipped')).toBeInTheDocument()
    expect(within(skipped).getByText('Version not decided yet')).toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])
  })

  it('打开加入队列弹窗或移出确认框时切换语言：对话框不关闭且表单输入保留', async () => {
    renderPage(envelope(fixture), '/merge-queue')
    await userEvent.click(screen.getByRole('button', { name: '加入合并队列…' }))
    const addDialog = await screen.findByRole('dialog')
    await userEvent.type(within(addDialog).getByLabelText(/PR 号/), '42')

    await switchLocale('English')
    expect(screen.getByRole('dialog')).toBe(addDialog)
    expect(within(addDialog).getByRole('heading', { name: 'Add PR to merge queue' })).toBeInTheDocument()
    expect(within(addDialog).getByLabelText(/PR number/)).toHaveValue('42')
  })
})
