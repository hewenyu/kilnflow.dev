import { act, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_ops.json'
import emptyFixture from '../../dev/fixtures/settings_ops.empty.json'
import { json, stubFetch } from '../test/fetch'
import { envelope, renderPage, withData } from '../test/render'

let posts: string[] = []

beforeEach(() => {
  posts = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST') posts.push(input instanceof Request ? input.url : String(input))
      return Promise.resolve(new Response(JSON.stringify({ Redirect: '/settings/ops' }), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('定时刷新（审计）', () => {
  it('有还没发送的请求时每 5 秒刷新并显示自动更新提示', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const calls = stubFetch(() => json(envelope(fixture)))
    renderPage(envelope(fixture), '/settings/ops')
    expect(screen.getByText('每 5 秒自动更新')).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(5000))
    expect(calls.map((c) => c.url)).toEqual(['/settings/ops'])
  })

  it('没有待发送的请求时不轮询且不显示自动更新提示', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const done = withData(envelope(fixture), { Outbox: fixture.Data.Outbox.filter((o) => o.State !== 'pending') })
    const calls = stubFetch(() => json(done))
    renderPage(done, '/settings/ops')
    expect(screen.queryByText('每 5 秒自动更新')).not.toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(15_000))
    expect(calls).toHaveLength(0)
  })
})

describe('运维', () => {
  it('展示健康标签、Server 信息与一键复制按钮', async () => {
    const writeText = vi.fn(() => Promise.resolve())
    vi.stubGlobal('navigator', { clipboard: { writeText } })

    renderPage(envelope(fixture), '/settings/ops')
    expect(screen.getByText('有失败请求')).toBeInTheDocument()
    const info = screen.getByRole('region', { name: 'Server 信息' })
    expect(within(info).getByText('v0.4.2')).toBeInTheDocument()
    expect(within(info).getByText('kiln-demo')).toBeInTheDocument()
    expect(within(info).getByText('https://kiln.example.com')).toBeInTheDocument()

    await userEvent.click(within(info).getByRole('button', { name: '复制版本号' }))
    expect(writeText).toHaveBeenCalledWith('v0.4.2')
    await userEvent.click(within(info).getByRole('button', { name: '复制公网地址' }))
    expect(writeText).toHaveBeenCalledWith('https://kiln.example.com')
  })

  it('Outbox 强制将 dead 排在 pending 之前，只有 dead 可重试，且可展开复制完整错误', async () => {
    const writeText = vi.fn(() => Promise.resolve())
    vi.stubGlobal('navigator', { clipboard: { writeText } })

    renderPage(envelope(fixture), '/settings/ops')
    const list = screen.getByRole('list', { name: /Outbox/ })
    const items = within(list).getAllByRole('listitem')
    expect(items).toHaveLength(2)

    const [deadRow, pendingRow] = items
    if (!deadRow || !pendingRow) throw new Error('Outbox 条目不足')

    // dead (#5790) 排在第一位，pending (#5821) 排在第二位
    expect(within(deadRow).getByText('#5790')).toBeInTheDocument()
    expect(within(deadRow).getByText('Job Check Run')).toBeInTheDocument()
    expect(within(pendingRow).getByText('#5821')).toBeInTheDocument()
    expect(within(pendingRow).queryByRole('button', { name: '重试' })).not.toBeInTheDocument()

    // 展开完整错误详情并复制
    await userEvent.click(within(deadRow).getByRole('button', { name: '展开错误详情' }))
    await userEvent.click(within(deadRow).getByRole('button', { name: '复制完整错误' }))
    expect(writeText).toHaveBeenCalledWith(
      'PATCH https://api.github.com/repos/acme/notes-app/check-runs/2871: 422 Unprocessable Entity',
    )

    // 仅 dead 行可以提交重试
    await userEvent.click(within(deadRow).getByRole('button', { name: '重试' }))
    expect(posts).toEqual(['/outbox/5790/retry'])
  })

  it('支持按状态胶囊、KPI 卡片与关键词筛选，并跨重挂载保留筛选态', async () => {
    const first = renderPage(envelope(fixture), '/settings/ops')

    // 点击 dead KPI 卡片筛选
    const kpi = screen.getByRole('region', { name: '运维态势指标' })
    await userEvent.click(within(kpi).getByRole('button', { name: /死信请求/ }))
    expect(within(screen.getByRole('list', { name: /Outbox/ })).getAllByRole('listitem')).toHaveLength(1)
    expect(within(screen.getByRole('list', { name: /Outbox/ })).getByText('#5790')).toBeInTheDocument()

    // 模拟重试后重定向重挂载，筛选态保留
    first.unmount()
    renderPage(envelope(fixture), '/settings/ops')
    expect(within(screen.getByRole('list', { name: /Outbox/ })).getAllByRole('listitem')).toHaveLength(1)

    // 搜索无结果时展示 EmptyState 并支持一键清空
    await userEvent.type(screen.getByPlaceholderText('搜索 key、类型或错误信息…'), 'no-such-key')
    expect(screen.getByText('没有符合条件的请求')).toBeInTheDocument()
    const clearBtns = screen.getAllByRole('button', { name: '清空筛选' })
    const emptyClear = clearBtns[clearBtns.length - 1]
    if (!emptyClear) throw new Error('缺少清空筛选按钮')
    await userEvent.click(emptyClear)
    expect(within(screen.getByRole('list', { name: /Outbox/ })).getAllByRole('listitem')).toHaveLength(2)
  })

  it('没有待发送请求时显示系统正常、全部已送达 EmptyState 且 GitHub App 未连接', () => {
    renderPage(envelope(emptyFixture), '/settings/ops')
    expect(screen.getByText('系统正常')).toBeInTheDocument()
    expect(screen.getByText('全部已送达')).toBeInTheDocument()
    expect(screen.getAllByText('未连接').length).toBeGreaterThanOrEqual(1)
    expect(screen.queryByPlaceholderText('搜索 key、类型或错误信息…')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument()
  })

  it('尚未出错的 pending 请求使用通用展开/收起详情文案而非错误详情文案', async () => {
    const cleanPending = withData(envelope(fixture), {
      Outbox: [{ ...fixture.Data.Outbox[0], LastError: '' }],
    })
    renderPage(cleanPending, '/settings/ops')
    expect(screen.queryByRole('button', { name: '展开错误详情' })).not.toBeInTheDocument()
    const toggle = screen.getByRole('button', { name: '展开详情' })
    await userEvent.click(toggle)
    expect(screen.getByRole('button', { name: '收起详情' })).toBeInTheDocument()
  })
})
