import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../../dev/fixtures/merge_queue.json'
import { liveSeconds } from '../../app/live'
import { envelope, renderPage, withData } from '../../test/render'
import { parseUIState, STORAGE_KEY } from './state'

let requests: { url: string; method: string; body: string }[] = []

beforeEach(() => {
  requests = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = input instanceof Request ? input.url : String(input)
      requests.push({ url, method: init?.method ?? 'GET', body: init?.body instanceof URLSearchParams ? init.body.toString() : '' })
      if (init?.method === 'POST') {
        return Promise.resolve(
          new Response(JSON.stringify({ Redirect: '/merge-queue?repo=acme%2Fkiln&flash=ok' }), {
            headers: { 'Content-Type': 'application/json' },
          }),
        )
      }
      if (url.includes('repo=acme%2Fkiln')) {
        const kiln = fixture.Data.Queues[0]
        return Promise.resolve(
          new Response(
            JSON.stringify({
              ...fixture,
              Data: { ...fixture.Data, Repo: 'acme/kiln', Queues: kiln ? [kiln] : [] },
            }),
            { headers: { 'Content-Type': 'application/json' } },
          ),
        )
      }
      return Promise.resolve(new Response(JSON.stringify(fixture), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('合并队列交互流：筛选、标签页、弹窗、422 自动打开与状态持久化', () => {
  it('仓库范围菜单与即时搜索跨标签生效，搜索时保持真实排位不误标队首', async () => {
    renderPage(envelope(fixture), '/merge-queue')

    const search = screen.getByPlaceholderText('搜索 PR 号、分支、tag、SHA 或仓库…')
    await userEvent.type(search, '108')

    const devLane = within(screen.getByRole('list', { name: 'acme/kiln 目标分支 dev 排队中的 PR' }))
    const rows = devLane.getAllByRole('listitem')
    expect(rows).toHaveLength(1)
    expect(devLane.getByLabelText('第 2 个')).toBeInTheDocument()
    expect(devLane.queryByText('正在处理')).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    await userEvent.click(screen.getByRole('button', { name: '按仓库筛选' }))
    await userEvent.click(await screen.findByRole('menuitemradio', { name: /acme\/notes/ }))

    expect(screen.getByText('当前没有排队中的 PR')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '查看最近记录' }))
    expect(screen.getByRole('tab', { name: /最近记录/ })).toHaveAttribute('aria-selected', 'true')
    const notesList = within(screen.getByRole('list', { name: 'acme/notes 最近结束的 PR' }))
    expect(notesList.getByText(/PR 已关闭/)).toBeInTheDocument()
  })

  it('最近记录标签页：快筛胶囊、多仓折叠分组与未知移出类型安全降级', async () => {
    renderPage(envelope(fixture), '/merge-queue')
    await userEvent.click(screen.getByRole('tab', { name: /最近记录/ }))

    expect(screen.getByRole('list', { name: 'acme/kiln 最近结束的 PR' })).toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'acme/notes 最近结束的 PR' })).toBeInTheDocument()

    const pills = within(screen.getByRole('group', { name: '按结果筛选' }))
    await userEvent.click(pills.getByRole('button', { name: /Issue 异常/ }))
    const kilnOnly = within(screen.getByRole('list', { name: 'acme/kiln 最近结束的 PR' }))
    expect(kilnOnly.getAllByRole('listitem')).toHaveLength(1)
    expect(kilnOnly.getByRole('link', { name: '#95' })).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'acme/notes 最近结束的 PR' })).not.toBeInTheDocument()
  })

  it.each(['toString', 'constructor', '__proto__'])('移出原因类别是 %s 时安全降级，页面照常渲染', async (removal) => {
    const q = fixture.Data.Queues[0]
    const first = q?.Recent[0]
    if (!q || !first) throw new Error('fixture 缺少记录')
    const recent = [{ ...first, State: 'removed', Removal: removal, MergeSHA: '' }]
    renderPage(withData(envelope(fixture), { Queues: [{ ...q, Recent: recent }] }), '/merge-queue')

    await userEvent.click(screen.getByRole('tab', { name: /最近记录/ }))
    expect(screen.queryByText(removal)).not.toBeInTheDocument()
    expect(screen.getByText('已移出')).toBeInTheDocument()
  })

  it('自动打 tag 标签页：按状态快筛、重试后跨 POST 重定向保持标签页与筛选', async () => {
    renderPage(envelope(fixture), '/merge-queue')

    const kpi = within(screen.getByRole('region', { name: '合并队列概况' }))
    await userEvent.click(kpi.getByRole('button', { name: /需处理异常/ }))

    expect(screen.getByRole('tab', { name: /自动打 tag/ })).toHaveAttribute('aria-selected', 'true')
    const failedPill = within(screen.getByRole('group', { name: '按自动打 tag 状态筛选' })).getByRole('button', { name: /失败/ })
    expect(failedPill).toHaveAttribute('aria-pressed', 'true')

    const tagList = within(screen.getByRole('list', { name: 'acme/kiln 自动打 tag 的记录' }))
    expect(tagList.getAllByRole('listitem')).toHaveLength(1)
    expect(tagList.getByText('v0.4.3')).toBeInTheDocument()

    await userEvent.click(tagList.getByRole('button', { name: '重试' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'POST')).toBe(true))
    const post = requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/merge-queue/autotag/retry')
    const body = new URLSearchParams(post?.body)
    expect(body.get('repo')).toBe('acme/kiln')
    expect(body.get('sha')).toBe('1a2b3c4d5e6f708192a3b4c5d6e7f80912345678')

    await waitFor(() => expect(screen.getByRole('heading', { level: 1, name: 'acme/kiln 的合并队列' })).toBeInTheDocument())
    expect(screen.getByRole('tab', { name: /自动打 tag/ })).toHaveAttribute('aria-selected', 'true')
    const rawPersisted: unknown = JSON.parse(window.sessionStorage.getItem(STORAGE_KEY) ?? '{}')
    const persisted = parseUIState(rawPersisted)
    expect(persisted?.tab).toBe('autotags')
    expect(persisted?.autoTagFilter).toBe('failed')
  })

  it('AddPRDialog 打开时锁定 5s 定时刷新，提交 /merge-queue/add 携带表单字段', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime })
    renderPage(envelope(fixture), '/merge-queue')

    await user.click(screen.getByRole('button', { name: '加入合并队列…' }))
    const dialog = await screen.findByRole('dialog')
    await user.selectOptions(within(dialog).getByLabelText(/仓库/), 'acme/notes')
    await user.type(within(dialog).getByLabelText(/PR 号/), '42')

    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 2000))
    expect(requests.filter((r) => r.method === 'GET')).toHaveLength(0)
    expect(within(dialog).getByLabelText(/PR 号/)).toHaveValue('42')

    await user.click(within(dialog).getByRole('button', { name: '加入合并队列' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'POST')).toBe(true))
    const post = requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/merge-queue/add')
    const body = new URLSearchParams(post?.body)
    expect(body.get('repo')).toBe('acme/notes')
    expect(body.get('pr')).toBe('42')
    expect(body.get('csrf')).toBe('preview')
  })

  it('服务端返回 422 Form.Failed 时自动打开 AddPRDialog 并回填字段与错误提示', async () => {
    const failedEnv = withData(envelope(fixture, { Status: 422 }), {
      Form: {
        Failed: true,
        Values: { repo: 'acme/notes', pr: 'abc' },
        Errors: { pr: { id: 'mergeQueue.addBadPR', params: { value: 'abc' } } },
      },
    })
    renderPage(failedEnv, '/merge-queue')

    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('无法加入合并队列')).toBeInTheDocument()
    expect(within(dialog).getByLabelText(/仓库/)).toHaveValue('acme/notes')
    expect(within(dialog).getByLabelText(/PR 号/)).toHaveValue('abc')
    expect(within(dialog).getByLabelText(/PR 号/)).toHaveAttribute('aria-invalid', 'true')
    expect(within(dialog).getAllByText(/PR 号“abc”无效/)).toHaveLength(2)

    await userEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('多仓库历史默认展开前 2 个与含异常仓库，其余折叠并在搜索时全部自动展开', async () => {
    const kiln = fixture.Data.Queues[0]
    const notes = fixture.Data.Queues[1]
    if (!kiln || !notes) throw new Error('fixture 缺少队列')
    const third = {
      ...notes,
      Repo: 'acme/docs',
      URL: '/merge-queue?repo=acme%2Fdocs',
      Recent: [{ ...notes.Recent[0], PR: 77 }],
    }
    const fourth = {
      ...notes,
      Repo: 'acme/ops',
      URL: '/merge-queue?repo=acme%2Fops',
      Recent: [{ ...kiln.Recent[5], PR: 88, IssuesFailed: true }],
    }

    renderPage(withData(envelope(fixture), { Queues: [kiln, notes, third, fourth] }), '/merge-queue')
    await userEvent.click(screen.getByRole('tab', { name: /最近记录/ }))

    expect(screen.getByRole('list', { name: 'acme/kiln 最近结束的 PR' })).toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'acme/notes 最近结束的 PR' })).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'acme/docs 最近结束的 PR' })).not.toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'acme/ops 最近结束的 PR' })).toBeInTheDocument()

    await userEvent.type(screen.getByPlaceholderText('搜索 PR 号、分支、tag、SHA 或仓库…'), '77')
    expect(screen.getByRole('list', { name: 'acme/docs 最近结束的 PR' })).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    const pills = within(screen.getByRole('group', { name: '按结果筛选' }))
    await userEvent.click(pills.getByRole('button', { name: /已移出/ }))
    expect(screen.getByRole('list', { name: 'acme/docs 最近结束的 PR' })).toBeInTheDocument()
    const docsToggle = screen.getByRole('button', { name: /acme\/docs/ })
    await userEvent.click(docsToggle)
    expect(docsToggle).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByRole('list', { name: 'acme/docs 最近结束的 PR' })).not.toBeInTheDocument()
  })
})
