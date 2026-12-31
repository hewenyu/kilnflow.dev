import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/runner_cache.json'
import noneFixture from '../../dev/fixtures/runner_cache.none.json'
import previewFixture from '../../dev/fixtures/runner_cache.preview.json'
import { json, stubFetch } from '../test/fetch'
import { chineseLeft, envelope, renderPage, switchLocale, withData } from '../test/render'
import { CACHE_STORAGE_KEY, diskMetrics } from './runner_cache/state'

let requests: { url: string; method: string; body: string }[] = []

beforeEach(() => {
  window.sessionStorage.clear()
  requests = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = input instanceof Request ? input.url : String(input)
      requests.push({
        url,
        method: init?.method ?? 'GET',
        body: init?.body instanceof URLSearchParams ? init.body.toString() : '',
      })
      const res = init?.method === 'POST' ? { Redirect: '/runners/cache/mini-01?flash=ok' } : fixture
      return Promise.resolve(new Response(JSON.stringify(res), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
})

const member = { Session: { Login: 'lin-design', Admin: false, ViaToken: false, Bound: false } }

describe('定时刷新（审计）', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('有还没完成的清理时每 5 秒刷新；都完成之后不再轮询', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const calls = stubFetch(() => json(envelope(fixture)))
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    await act(() => vi.advanceTimersByTimeAsync(5000))
    expect(calls.map((c) => c.url)).toEqual(['/runners/cache/mini-01'])
  })

  it('没有待完成的清理时不轮询', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const done = withData(envelope(fixture), { Purges: fixture.Data.Purges.filter((p) => p.State !== 'pending') })
    const calls = stubFetch(() => json(done))
    renderPage(done, '/runners/cache/mini-01')
    await act(() => vi.advanceTimersByTimeAsync(15_000))
    expect(calls).toHaveLength(0)
  })
})

describe('diskMetrics 告警阈值', () => {
  it('剩余空间 <15% 变 warn，<5% 变 danger，其余为 ok', () => {
    expect(diskMetrics(20, 100).tone).toBe('ok')
    expect(diskMetrics(14, 100).tone).toBe('warn')
    expect(diskMetrics(4, 100).tone).toBe('danger')
  })
})

describe('Runner 本地缓存（分层重构）', () => {
  it('Layer 1 展示面包屑、页头、顶部异常聚合、4 格 KPI 与分类占比条', () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    expect(screen.getByRole('heading', { level: 1, name: 'mini-01 的本地缓存' })).toBeInTheDocument()

    const crumbs = screen.getByRole('navigation', { name: '位置' })
    expect(within(crumbs).getByRole('link', { name: 'Runner' })).toHaveAttribute('href', '/runners')
    expect(within(crumbs).getByRole('link', { name: 'mini-01' })).toHaveAttribute('href', '/runners/detail/mini-01')

    expect(screen.getByRole('link', { name: 'Runner 详情' })).toHaveAttribute('href', '/runners/detail/mini-01')
    expect(screen.getByRole('button', { name: '清理缓存' })).toBeInTheDocument()

    // 异常区直接置顶暴露待清理任务与 GC 失败，无需滚到长表下方
    const attention = screen.getByRole('region', { name: /需要关注/ })
    expect(within(attention).getByText('待清理')).toBeInTheDocument()
    expect(within(attention).getByText('GC 失败')).toBeInTheDocument()
    expect(within(attention).getByText(/permission denied/)).toBeInTheDocument()

    // 4 格 KPI
    const kpi = screen.getByRole('region', { name: '缓存概览' })
    expect(within(kpi).getByText('3.1 GiB')).toBeInTheDocument()
    expect(within(kpi).getByText('122.1 GiB')).toBeInTheDocument()
    expect(within(kpi).getByText('剩余 27% · 共 460.4 GiB')).toBeInTheDocument()
    expect(within(kpi).getByText('toolcache')).toBeInTheDocument()
    expect(within(kpi).getByText('1 项待清理')).toBeInTheDocument()

    // 分类占比条存在
    expect(screen.getByRole('region', { name: '按缓存类别占用比例' })).toBeInTheDocument()
  })

  it('清单默认按大小降序排列，精简为 5 列数据并支持搜索、筛选、分组、展开完整路径与快捷清理', async () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    const table = screen.getByRole('table', { name: '缓存清单' })
    const rows = within(table).getAllByRole('row')
    expect(rows).toHaveLength(11)

    // 第一行应为最大项 gocache（1.1 GiB）
    expect(rows[1]).toHaveTextContent('gocache')
    const gocache = within(table).getByText('gocache')
    expect(gocache).toHaveAttribute('title', 'toolcache/host/88123/darwin-arm64/gocache')

    // 展开路径 DisclosurePanel 可查看完整相对路径与平台/执行身份
    const firstRow = rows[1]
    expect(firstRow).toBeDefined()
    if (!firstRow) return
    await userEvent.click(within(firstRow).getByRole('button', { name: '路径' }))
    expect(within(firstRow).getByText('toolcache/host/88123/darwin-arm64/gocache')).toBeInTheDocument()

    // 点击分类占比条直接筛选清单
    const breakdown = screen.getByRole('region', { name: '按缓存类别占用比例' })
    await userEvent.click(within(breakdown).getByRole('button', { name: /git 镜像/ }))
    const filteredTable = screen.getByRole('table', { name: '缓存清单' })
    expect(within(filteredTable).getAllByRole('row')).toHaveLength(3)

    // 清空筛选后测试搜索与分组
    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    expect(within(screen.getByRole('table', { name: '缓存清单' })).getAllByRole('row')).toHaveLength(11)

    await userEvent.type(screen.getByPlaceholderText('搜索名称、路径或仓库…'), 'pnpm-store')
    expect(within(screen.getByRole('table', { name: '缓存清单' })).getAllByRole('row')).toHaveLength(2)
    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))

    await userEvent.selectOptions(screen.getByLabelText('分组方式'), 'repo')
    expect(screen.getByRole('button', { name: /acme\/kiln/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /共享/ })).toBeInTheDocument()

    // 行内快捷「按此范围清理」跳转至清理标签页并预填表单
    await userEvent.selectOptions(screen.getByLabelText('分组方式'), 'flat')
    const purgeBtn = screen.getByRole('button', { name: '按此范围清理（pnpm-store）' })
    await userEvent.click(purgeBtn)
    const form = screen.getByRole('form', { name: '清理范围' })
    expect(within(form).getByLabelText('仓库')).toHaveValue('acme/notes')
    expect(within(form).getByLabelText('toolcache')).toBeChecked()
    expect(within(form).getByLabelText('执行身份')).toHaveValue('host')
  })

  it('GC 与清理记录标签页展示自动清理结果、失败详情与历史清理请求', async () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    await userEvent.click(screen.getByRole('tab', { name: /GC 与清理记录/ }))

    const gc = screen.getByRole('region', { name: '上一次自动清理' })
    expect(within(gc).getByText(/删除 4 项（1\.7 GiB）/)).toBeInTheDocument()
    expect(within(gc).getByRole('list', { name: '自动清理失败的对象' })).toHaveTextContent('permission denied')

    const purges = screen.getByRole('list', { name: '清理请求' })
    expect(within(purges).getByText('仓库 acme/notes，类别 toolcache，全部执行身份')).toBeInTheDocument()
    expect(within(purges).getByText('等待 Runner 空闲后执行')).toBeInTheDocument()
    expect(within(purges).getByText('已完成')).toBeInTheDocument()
    expect(within(purges).getByText(/删除 5 项（1\.3 GiB）/)).toBeInTheDocument()
  })

  it('点击页头「清理缓存」切到清理标签页，预览按所选范围发 GET preview=1', async () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    await userEvent.click(screen.getByRole('button', { name: '清理缓存' }))

    const form = screen.getByRole('form', { name: '清理范围' })
    await userEvent.selectOptions(within(form).getByLabelText('仓库'), 'acme/kiln')
    await userEvent.click(within(form).getByLabelText('toolcache'))
    await userEvent.click(within(form).getByLabelText('git 镜像'))
    await userEvent.click(within(form).getByRole('button', { name: '预览' }))

    await waitFor(() => expect(requests.length).toBeGreaterThan(0))
    expect(requests.every((r) => r.method === 'GET')).toBe(true)
    const u = new URL(requests[0]?.url ?? '', 'http://x')
    expect(u.pathname).toBe('/runners/cache/mini-01')
    expect(u.searchParams.get('preview')).toBe('1')
    expect(u.searchParams.get('repo')).toBe('acme/kiln')
    expect(u.searchParams.getAll('kind')).toEqual(['toolcache', 'git'])
  })

  it('带 Preview 数据时自动激活「清理与预览」标签页，共享缓存默认折叠，确认后提交 POST', async () => {
    // 即使 sessionStorage 之前记住的是 inventory，带 Preview 打开也必须自动切到 purge
    window.sessionStorage.setItem(
      CACHE_STORAGE_KEY,
      JSON.stringify({ tab: 'inventory', search: '', kind: '', repo: '', sortBy: 'size', groupBy: 'flat' }),
    )
    renderPage(envelope(previewFixture), '/runners/cache/mini-01?repo=acme/kiln&kind=toolcache&kind=git&preview=1')

    expect(screen.getByRole('tab', { name: /清理与预览/ })).toHaveAttribute('aria-selected', 'true')

    const preview = screen.getByRole('region', { name: '预览' })
    expect(within(preview).getByText(/仓库 acme\/kiln，类别 toolcache、git 镜像，全部执行身份：将删除/)).toHaveTextContent(
      '将删除 4 项，共 2.3 GiB',
    )
    expect(within(within(preview).getByRole('table', { name: '将删除的缓存' })).getAllByRole('row')).toHaveLength(5)
    expect(within(preview).getByRole('list', { name: '预览说明' })).toHaveTextContent('执行时以 Runner 上的实际内容为准')

    // 保留的共享缓存默认折叠进 CollapsibleGroup
    expect(screen.queryByRole('table', { name: '继续保留的共享缓存' })).not.toBeInTheDocument()
    const sharedToggle = screen.getByRole('button', { name: /保留 4 项共用缓存/ })
    expect(sharedToggle).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(sharedToggle)
    expect(sharedToggle).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('table', { name: '继续保留的共享缓存' })).toBeInTheDocument()

    // 表单保留服务端回填的范围
    const form = screen.getByRole('form', { name: '清理范围' })
    expect(within(form).getByLabelText('仓库')).toHaveValue('acme/kiln')
    expect(within(form).getByLabelText('git 镜像')).toBeChecked()
    expect(within(form).getByLabelText('runtime')).not.toBeChecked()

    await userEvent.click(within(preview).getByRole('button', { name: '清理…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/会删除 4 项（2\.3 GiB）/)).toBeInTheDocument()
    expect(within(dialog).getByText(/在没有正在执行的 job 时执行清理/)).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '确认清理' }))
    await waitFor(() => expect(requests.some((r) => r.method === 'POST')).toBe(true))
    const post = requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/runners/cache/mini-01/purge')
    const body = new URLSearchParams(post?.body)
    expect(body.get('repo')).toBe('acme/kiln')
    expect(body.get('kind')).toBe('toolcache,git')
    expect(body.get('domain')).toBe('')
    expect(body.get('csrf')).toBe('preview')
  })

  it('预览失败时自动激活清理标签页并说明原因', () => {
    const env = withData(envelope(previewFixture), {
      Preview: { Matched: null, MatchedBytes: 0, Shared: null, Notes: null, Error: '没有仓库 acme/ghost' },
    })
    renderPage(env, '/runners/cache/mini-01?repo=acme/ghost&preview=1')
    expect(screen.getByRole('tab', { name: /清理与预览/ })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByText('无法预览')).toBeInTheDocument()
    expect(screen.getByText('没有仓库 acme/ghost')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '清理…' })).not.toBeInTheDocument()
  })

  it('成员只能查看清单和记录，没有清理标签页和快捷清理按钮', () => {
    renderPage(envelope(fixture, member), '/runners/cache/mini-01')
    expect(screen.getByRole('table', { name: '缓存清单' })).toBeInTheDocument()
    expect(screen.queryByRole('tab', { name: /清理与预览/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '清理缓存' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /按此范围清理/ })).not.toBeInTheDocument()
    expect(screen.getByText('清理缓存需要管理员。')).toBeInTheDocument()
  })

  it('没有上报过清单且已吊销的 Runner 正确显示空态与吊销提示', async () => {
    renderPage(envelope(noneFixture), '/runners/cache/mac-02')
    expect(screen.getByText('还没有上报缓存清单')).toBeInTheDocument()
    expect(screen.getByText('已吊销')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('tab', { name: /GC 与清理记录/ }))
    expect(screen.getByRole('region', { name: '上一次自动清理' })).toHaveTextContent('还没有记录')
    expect(screen.getByRole('region', { name: '清理请求' })).toHaveTextContent('还没有清理请求。')
  })

  it('筛选、排序和标签页状态通过 sessionStorage 跨重挂载保留', async () => {
    const first = renderPage(envelope(fixture), '/runners/cache/mini-01')
    await userEvent.selectOptions(screen.getByLabelText('排序方式'), 'name')
    await userEvent.selectOptions(screen.getByLabelText('按仓库筛选'), 'acme/notes')
    first.unmount()

    renderPage(envelope(fixture), '/runners/cache/mini-01')
    expect(screen.getByLabelText('排序方式')).toHaveValue('name')
    expect(screen.getByLabelText('按仓库筛选')).toHaveValue('acme/notes')
    expect(within(screen.getByRole('table', { name: '缓存清单' })).getAllByRole('row')).toHaveLength(3)
  })

  it('分组视图在筛选状态下仍可手动折叠分组，切换筛选时重新展开命中分组', async () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    await userEvent.selectOptions(screen.getByLabelText('分组方式'), 'repo')
    await userEvent.type(screen.getByPlaceholderText('搜索名称、路径或仓库…'), 'gomod')

    const groupToggle = screen.getByRole('button', { name: /acme\/kiln/ })
    expect(groupToggle).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('table', { name: 'acme/kiln' })).toBeInTheDocument()

    // 筛选状态下点击分组头可手动折叠
    await userEvent.click(groupToggle)
    expect(groupToggle).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByRole('table', { name: 'acme/kiln' })).not.toBeInTheDocument()

    // 修改筛选词后命中分组自动重新展开
    await userEvent.clear(screen.getByPlaceholderText('搜索名称、路径或仓库…'))
    await userEvent.type(screen.getByPlaceholderText('搜索名称、路径或仓库…'), 'gocache')
    expect(screen.getByRole('button', { name: /acme\/kiln/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('table', { name: 'acme/kiln' })).toBeInTheDocument()
  })

  it('筛选无结果时只使用次要清空按钮，不与页头绿色主按钮冲突', async () => {
    renderPage(envelope(fixture), '/runners/cache/mini-01')
    await userEvent.type(screen.getByPlaceholderText('搜索名称、路径或仓库…'), 'no-such-cache-entry')
    expect(screen.getByText('没有符合条件的缓存')).toBeInTheDocument()
    const clearButtons = screen.getAllByRole('button', { name: '清空筛选' })
    expect(clearButtons.length).toBeGreaterThanOrEqual(2)
    for (const btn of clearButtons) {
      expect(btn).not.toHaveAttribute('data-variant', 'primary')
    }
    const lastClear = clearButtons[clearButtons.length - 1]
    expect(lastClear).toBeDefined()
    if (!lastClear) return
    await userEvent.click(lastClear)
    expect(screen.getByRole('table', { name: '缓存清单' })).toBeInTheDocument()
  })

  it('清理请求包含失败对象时在顶部异常区直接暴露并可跳转记录页', async () => {
    const failedPurge = {
      ...fixture.Data.Purges[1],
      Failures: [{ Kind: 'runtime', Path: 'rt/dead', Error: 'device busy' }],
    }
    const env = withData(envelope(fixture), {
      GC: null,
      Purges: [failedPurge],
    })
    renderPage(env, '/runners/cache/mini-01')
    const attention = screen.getByRole('region', { name: /需要关注/ })
    expect(within(attention).getByText('清理失败')).toBeInTheDocument()
    expect(within(attention).getByText(/device busy/)).toBeInTheDocument()
    await userEvent.click(within(attention).getByRole('button', { name: '查看记录' }))
    expect(screen.getByRole('tab', { name: /GC 与清理记录/ })).toHaveAttribute('aria-selected', 'true')
  })
})

describe('Runner 本地缓存（英文与切换语言）', () => {
  const rawZH = [
    'unlinkat gocache/00/0a1b-d: permission denied；用清理容器删除也失败：docker run busybox:1.37：exit status 125：Cannot connect to the Docker daemon',
  ]

  it('英文：KPI、占比条、清单、预览说明和共享折叠组均按英文显示，无残留中文', async () => {
    renderPage(envelope(previewFixture), '/runners/cache/mini-01?preview=1', { locale: 'en' })
    expect(screen.getAllByText('git mirror').length).toBeGreaterThan(0)
    const notes = within(screen.getByRole('list', { name: 'Preview notes' }))
    expect(
      notes.getByText(/^The preview uses the inventory reported at .+; the purge acts on what is actually on the runner$/),
    ).toBeInTheDocument()
    expect(screen.getByRole('table', { name: 'Caches to be removed' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Purge…' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /4 shared caches kept/ })).toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])

    // 切到清单标签页也无中文残留
    await userEvent.click(screen.getByRole('tab', { name: /Cache inventory/ }))
    expect(screen.getByRole('table', { name: 'Cache inventory' })).toBeInTheDocument()
    expect(chineseLeft(document.body, rawZH)).toEqual([])
  })

  it('预览失败的原因是服务端的消息，切换语言后立即更新', async () => {
    const p = previewFixture.Data.Preview
    const error = { id: 'runnerCache.errRepoNotFound', params: { repo: 'acme/ghost' } }
    renderPage(withData(envelope(previewFixture), { Preview: { ...p, Error: error } }), '/runners/cache/mini-01?preview=1')
    expect(screen.getByText('仓库 acme/ghost 不在 Kiln 中，不能预览。')).toBeInTheDocument()
    await switchLocale('English')
    expect(screen.getByText("Can't preview")).toBeInTheDocument()
    expect(screen.getByText('Repository acme/ghost is not in Kiln, so there is nothing to preview.')).toBeInTheDocument()
  })

  it('清理确认对话框打开时切换语言：对话框保持打开，范围的文字立即切换', async () => {
    renderPage(envelope(previewFixture), '/runners/cache/mini-01?preview=1')
    await userEvent.click(screen.getByRole('button', { name: '清理…' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/^范围：/)).toBeInTheDocument()
    await switchLocale('English')
    expect(screen.getByRole('alertdialog')).toBe(dialog)
    expect(within(dialog).getByText(/^Scope: /)).toBeInTheDocument()
    expect(within(dialog).getByRole('button', { name: 'Purge' })).toBeInTheDocument()
  })
})
