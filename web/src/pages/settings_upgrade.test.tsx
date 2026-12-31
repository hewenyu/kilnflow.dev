import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_upgrade.json'
import invalid from '../../dev/fixtures/settings_upgrade.invalid.json'
import { liveSeconds } from '../app/live'
import { json, stubFetch } from '../test/fetch'
import { envelope, renderPage, switchLocale, tFor, withData } from '../test/render'
import { stubSubmit } from './settings/testing'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('设置 · Runner 升级', () => {
  it('默认以舰队态势优先展示：顶部 4 格 KPI、异常回滚原因聚合、按紧急程度排序并隐藏 Registry 弹窗', async () => {
    renderPage(envelope(fixture), '/settings/runner-upgrade')
    expect(screen.getByRole('heading', { level: 1, name: 'Runner 升级' })).toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: 'Runner 升级' }).some((a) => a.getAttribute('aria-current') === 'page')).toBe(true)

    // Registry 表单默认折叠在弹窗中，不占据首屏
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(screen.getByText('npm.example.com')).toBeInTheDocument()
    expect(screen.getByText('每 5 秒自动更新')).toBeInTheDocument()

    // AttentionBox 显式展示 mini-02 的回滚原因与跳转链接
    const attn = screen.getByRole('region', { name: /需要关注的升级异常/ })
    expect(within(attn).getByText('mini-02')).toBeInTheDocument()
    expect(within(attn).getByText(/0\.4\.3 连续 3 次启动后没有连上 Server，已回滚到 0\.4\.2/)).toBeInTheDocument()
    expect(within(attn).getByRole('link', { name: '查看并重试' })).toHaveAttribute('href', '/runners/detail/mini-02')

    // 舰队列表按紧急程度排序：失败(mini-02) -> 进行中(mini-01) -> 不支持(linux-01)
    const list = screen.getByRole('list', { name: '各 Runner' })
    const items = within(list).getAllByRole('listitem')
    expect(items).toHaveLength(3)
    const names = items.map((li) => within(li).getAllByRole('link')[0]?.textContent)
    expect(names).toEqual(['mini-02', 'mini-01', 'linux-01'])

    const [failedRow, runningRow, unsupportedRow] = items
    if (!failedRow || !runningRow || !unsupportedRow) throw new Error('Runner 数量不足')
    expect(within(failedRow).getByText('升级到 0.4.3 失败')).toBeInTheDocument()
    expect(within(failedRow).getByRole('link', { name: '排查失败' })).toHaveAttribute('href', '/runners/detail/mini-02')
    expect(within(runningRow).getByText('正在下载：0.4.3')).toBeInTheDocument()
    expect(within(runningRow).getByRole('link', { name: '查看进度' })).toHaveAttribute('href', '/runners/detail/mini-01')
    expect(within(unsupportedRow).getByText('不能按台升级')).toBeInTheDocument()
    expect(within(unsupportedRow).getByText(/没有经过启动器运行/)).toBeInTheDocument()

    // 展开行内升级元数据（Package、Previous、Request）
    await userEvent.click(within(runningRow).getByRole('button', { name: '展开升级元数据' }))
    expect(within(runningRow).getByText('@yuebanlaosiji/kilnflow-runner-darwin-arm64')).toBeInTheDocument()
    expect(within(runningRow).getByText('0.4.1')).toBeInTheDocument()
    expect(within(runningRow).getByText(/#1003/)).toBeInTheDocument()
  })

  it('支持状态胶囊、pool 下拉、关键词筛选与 sessionStorage 跨重挂载保留', async () => {
    const first = renderPage(envelope(fixture), '/settings/runner-upgrade')
    const statusGroup = screen.getByRole('group', { name: '按升级状态筛选' })

    await userEvent.click(within(statusGroup).getByRole('button', { name: /进行中/ }))
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getAllByRole('listitem')).toHaveLength(1)
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getByText('mini-01')).toBeInTheDocument()

    // 模拟 POST 重定向后重挂载：筛选态应从 sessionStorage 恢复
    first.unmount()
    renderPage(envelope(fixture), '/settings/runner-upgrade')
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getAllByRole('listitem')).toHaveLength(1)

    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getAllByRole('listitem')).toHaveLength(3)

    // 按 pool 筛选
    await userEvent.selectOptions(screen.getByLabelText('按 pool 筛选'), 'linux')
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getAllByRole('listitem')).toHaveLength(1)
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getByText('linux-01')).toBeInTheDocument()

    // 搜索无结果时展示 EmptyState 并可一键清空
    await userEvent.type(screen.getByPlaceholderText('搜索 Runner 名称、pool、平台或版本…'), 'no-such-runner')
    expect(screen.getByText('没有符合条件的 Runner')).toBeInTheDocument()
    const clearBtns = screen.getAllByRole('button', { name: '清空筛选' })
    const emptyClear = clearBtns[clearBtns.length - 1]
    if (!emptyClear) throw new Error('缺少清空筛选按钮')
    await userEvent.click(emptyClear)
    expect(within(screen.getByRole('list', { name: '各 Runner' })).getAllByRole('listitem')).toHaveLength(3)
  })

  it('点击配置 Registry 打开弹窗，保存表单并自动暂停定时刷新', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const calls = stubSubmit('/settings/runner-upgrade')
    renderPage(envelope(fixture), '/settings/runner-upgrade')

    await userEvent.click(screen.getByRole('button', { name: '配置 Registry' }))
    const dialog = await screen.findByRole('dialog', { name: 'npm registry' })
    const form = within(dialog).getByRole('form', { name: 'npm registry' })
    const input = within(form).getByRole('textbox', { name: /registry 地址/ })
    expect(input).toHaveValue('https://npm.example.com/')

    // 弹窗打开期间不触发定时刷新
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000 * 2))
    expect(calls.filter((c) => c.method === 'GET')).toHaveLength(0)

    await userEvent.clear(input)
    await userEvent.click(within(form).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/settings/runner-upgrade/registry')
    expect(post?.body.get('registry')).toBe('')
  })

  it('顶部全部检查更新直接提交 POST 请求', async () => {
    const calls = stubSubmit('/settings/runner-upgrade')
    renderPage(envelope(fixture), '/settings/runner-upgrade')
    await userEvent.click(screen.getByRole('button', { name: '全部检查更新' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.url).toBe('/settings/runner-upgrade/check')
  })

  it('校验失败（422）时自动打开 Registry 弹窗并展示字段错误与官方源提示', () => {
    renderPage(envelope(invalid), '/settings/runner-upgrade')
    const dialog = screen.getByRole('dialog', { name: 'npm registry' })
    const form = within(dialog).getByRole('form', { name: 'npm registry' })
    expect(within(form).getByText('没有保存。')).toBeInTheDocument()
    const input = within(form).getByRole('textbox', { name: /registry 地址/ })
    expect(input).toHaveValue('http://npm.example.com/')
    expect(input).toHaveAttribute('aria-invalid', 'true')
    expect(within(form).getByText('地址 http://npm.example.com/ 必须是 https（只有本机地址可以用 http）')).toBeInTheDocument()
    expect(within(dialog).getByText(/当前使用/)).toHaveTextContent('当前使用：https://registry.npmjs.org/（官方）')
  })

  it('字段错误按语言显示：英文界面是英文，中途切换语言保持弹窗打开并切换文案', async () => {
    const zh = '地址 http://npm.example.com/ 必须是 https（只有本机地址可以用 http）'
    const en = tFor('en')('settingsErr.urlScheme', { value: 'http://npm.example.com/' })
    renderPage(envelope(invalid), '/settings/runner-upgrade', { locale: 'en' })
    expect(screen.getByText(en)).toBeInTheDocument()
    expect(screen.queryByText(zh)).not.toBeInTheDocument()
    await switchLocale('简体中文')
    expect(screen.getByText(zh)).toBeInTheDocument()
    await switchLocale('English')
    expect(screen.getByText(en)).toBeInTheDocument()
    expect(screen.queryByText(zh)).not.toBeInTheDocument()
  })

  it('全部检查更新的结果：等待时长按语言格式化，无 Runner 时显示空态', async () => {
    const flash = { id: 'settingsUpgrade.checkRequested', params: { count: 2, poll: 20 } }
    renderPage(envelope(fixture, { Flash: flash }), '/settings/runner-upgrade')
    expect(screen.getByText('已请求 2 台 Runner 查询最新版本：在线的 Runner 下一次连接 Server 时查询（最长约 20 秒）。')).toBeInTheDocument()
    await switchLocale('English')
    const text = tFor('en')('settingsUpgrade.checkRequested', { count: 2, poll: 20 })
    expect(text).toContain('20')
    expect(screen.getByText(text)).toBeInTheDocument()

    stubFetch(() => json(withData(envelope(fixture), { Runners: [] })))
    renderPage(withData(envelope(fixture), { Runners: [] }), '/settings/runner-upgrade')
    expect(screen.getByText('还没有 Runner')).toBeInTheDocument()
  })
})
