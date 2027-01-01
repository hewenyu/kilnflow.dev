import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  baseTemplate,
  makeAutoscalingPage,
  makeMultiCloudPage,
  openAutoscalingTab,
  stubAutoscalingFetch,
  type CapturedPost,
} from '../../test/autoscaling'
import { chineseLeft, renderPage, switchLocale } from '../../test/render'

let posts: CapturedPost[] = []

beforeEach(() => {
  posts = []
  window.sessionStorage.clear()
  stubAutoscalingFetch(posts)
})

afterEach(() => {
  window.sessionStorage.clear()
  vi.unstubAllGlobals()
})

describe('弹性云算力 · 概览、多云范围与状态持久化', () => {
  it('默认进入概览页，展示全局控制条、4 格核心 KPI、快捷实例与多云概览', async () => {
    renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    expect(screen.getByRole('heading', { level: 1, name: '弹性云算力' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /概览/ })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByText('关闭后不再触发新扩容，任务将排队等待常驻 Runner；已开弹性机照常空闲回收。')).toBeInTheDocument()
    expect(screen.getAllByText('$1.42').length).toBeGreaterThanOrEqual(2)
    expect(screen.getByText('80.0%')).toBeInTheDocument()
    expect(screen.getByText('运行正常')).toBeInTheDocument()
    expect(screen.queryByText('需要关注')).not.toBeInTheDocument()
    expect(screen.getByText('kiln-gcp-linux-101')).toBeInTheDocument()
    expect(screen.getByText('gcp-main')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '关闭全局扩容' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/global')
    expect(new URLSearchParams(posts[0]?.body).get('enabled')).toBe('false')
    expect(new URLSearchParams(posts[0]?.body).get('csrf')).toBe('csrf-token')
  })

  it('未配置 KILN_MASTER_KEY 时提示并禁用开启全局开关与添加云账号，但已开启时仍允许关闭', async () => {
    const first = renderPage(makeAutoscalingPage({ Configured: false, GlobalEnabled: false, Providers: [], Templates: [], Instances: [] }), '/settings/autoscaling')
    expect(screen.getByText('需要先配置加密主密钥')).toBeInTheDocument()
    expect(screen.getByText(/KILN_MASTER_KEY/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '开启全局扩容' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '添加云账号' })).toBeDisabled()

    await openAutoscalingTab(/云账号/)
    expect(screen.getByRole('button', { name: '添加云账号' })).toBeDisabled()
    first.unmount()

    window.sessionStorage.clear()
    renderPage(makeAutoscalingPage({ Configured: false, GlobalEnabled: true, Providers: [], Templates: [], Instances: [] }), '/settings/autoscaling')
    expect(screen.getByRole('button', { name: '关闭全局扩容' })).toBeEnabled()
  })

  it('中英文切换无残留中文且不再渲染三档扩容策略区', async () => {
    const { container } = renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    expect(screen.queryByRole('group', { name: '切换全局弹性扩容策略' })).not.toBeInTheDocument()

    await switchLocale('English')
    expect(screen.queryByRole('group', { name: 'Switch global autoscaling policy' })).not.toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })

  it('存在异常或冷却时展示健康告警与待关注面板，并支持一键跳转至目标标签与账号范围', async () => {
    const future = new Date(Date.now() + 10 * 60 * 1000).toISOString()
    renderPage(
      makeMultiCloudPage({
        Templates: [
          { ...baseTemplate, ID: 11, ProviderID: 1, ProviderName: 'gcp-prod', ProviderKind: 'gcp', Name: 'tpl-cool', Platforms: ['linux/arm64'], CooldownUntil: future },
          { ...baseTemplate, ID: 21, ProviderID: 2, ProviderName: 'aws-build', ProviderKind: 'aws', Name: 'tpl-err', Platforms: ['linux/amd64'], LastError: 'quota exceeded' },
        ],
        CacheDisks: [
          {
            ID: 502,
            Name: 'disk-warn',
            ProviderName: 'gcp-prod',
            ProviderKind: 'gcp',
            TemplateName: 'tpl-cool',
            Zone: 'us-central1-a',
            SizeGB: 80,
            DiskType: 'pd-balanced',
            State: 'idle',
            AttachedInstanceName: '',
            BootFailures: 2,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T01:20:00Z',
            CreatedAt: '2026-11-03T10:00:00Z',
            DeletedAt: null,
            LastError: '',
          },
        ],
      }),
      '/settings/autoscaling',
    )

    expect(screen.getByText('3 项待关注')).toBeInTheDocument()
    const fleetBox = screen.getByRole('heading', { name: /多云算力概览/ }).closest('section')
    if (!fleetBox) throw new Error('missing fleet panel')
    // gcp-prod 含 1 模板冷却 + 1 缓存盘启动失败 = 2 项异常；aws-build 含 1 模板错误 = 1 项异常
    expect(within(fleetBox).getByText('2 项异常')).toBeInTheDocument()
    expect(within(fleetBox).getByText('1 项异常')).toBeInTheDocument()

    const attentionBox = screen.getByRole('heading', { name: /需要关注/ }).closest('section')
    if (!attentionBox) throw new Error('missing attention panel')
    expect(within(attentionBox).getByText('tpl-cool')).toBeInTheDocument()
    expect(within(attentionBox).getByText('tpl-err')).toBeInTheDocument()
    expect(within(attentionBox).getByText('disk-warn')).toBeInTheDocument()

    // 一键跳转至冷却模板：自动切到弹性模板、限定云账号并展开该平台簇
    const coolRow = within(attentionBox).getByText('tpl-cool').closest('div[class]')
    if (!coolRow) throw new Error('missing cool row')
    const inspectBtns = within(attentionBox).getAllByRole('button', { name: '查看' })
    const firstInspect = inspectBtns[0]
    if (!firstInspect) throw new Error('missing inspect button')
    await userEvent.click(firstInspect)
    expect(screen.getByRole('tab', { name: /弹性模板/ })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByRole('button', { name: 'tpl-cool' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '清除范围' })).toBeInTheDocument()
  })

  it('双层多云范围筛选控制全部 5 个视图，单云时不显示冗余云厂商切换条', async () => {
    const single = renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    expect(screen.queryByRole('group', { name: '按云厂商筛选' })).not.toBeInTheDocument()
    single.unmount()

    renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    const kindGroup = screen.getByRole('group', { name: '按云厂商筛选' })
    expect(within(kindGroup).getByRole('button', { name: '全部' })).toHaveAttribute('aria-pressed', 'true')
    expect(within(kindGroup).getByRole('button', { name: /GCP/ })).toBeInTheDocument()
    expect(within(kindGroup).getByRole('button', { name: /AWS/ })).toBeInTheDocument()

    // 切到 AWS：KPI（含 booting 计入 ActiveInstances=1）、实例、舰队概览与其余标签同步过滤
    await userEvent.click(within(kindGroup).getByRole('button', { name: /AWS/ }))
    const activeKpi = screen.getByRole('button', { name: /活跃实例/ })
    expect(within(activeKpi).getByText('1')).toBeInTheDocument()
    expect(within(activeKpi).getByText('1 启动中 · 本月启动 8 次')).toBeInTheDocument()
    expect(screen.getByText('kiln-aws-201')).toBeInTheDocument()
    expect(screen.queryByText('kiln-gcp-101')).not.toBeInTheDocument()
    expect(screen.getAllByText('$1.00').length).toBeGreaterThanOrEqual(2)

    await openAutoscalingTab(/云账号/)
    expect(screen.getByRole('heading', { level: 3, name: 'aws-build' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'gcp-prod' })).not.toBeInTheDocument()

    // 清除范围恢复全量
    await userEvent.click(screen.getByRole('button', { name: '清除范围' }))
    expect(screen.getByRole('heading', { level: 3, name: 'gcp-prod' })).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'aws-build' })).toBeInTheDocument()

    // 使用分组云账号下拉菜单选定 gcp-prod
    await userEvent.click(screen.getByRole('button', { name: '选择云账号范围' }))
    await userEvent.click(await screen.findByRole('menuitemradio', { name: /gcp-prod/ }))
    expect(screen.getByRole('heading', { level: 3, name: 'gcp-prod' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { level: 3, name: 'aws-build' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '清除范围' }))

    // 从概览舰队卡片点击「查看模板」自动限定到该账号并切到弹性模板
    await openAutoscalingTab(/概览/)
    const viewButtons = screen.getAllByRole('button', { name: '查看模板' })
    const secondView = viewButtons[1]
    if (!secondView) throw new Error('missing view templates button')
    await userEvent.click(secondView)
    expect(screen.getByRole('tab', { name: /弹性模板/ })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByRole('button', { name: /darwin\/arm64/ })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /windows\/amd64/ })).not.toBeInTheDocument()
  })

  it('KPI 卡片可下钻到实例与成本标签，且操作后页面重挂载时保留标签、范围与展开状态', async () => {
    const first = renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    await userEvent.click(screen.getByRole('button', { name: /预估费用/ }))
    expect(screen.getByRole('tab', { name: /成本与用量/ })).toHaveAttribute('aria-selected', 'true')

    await userEvent.selectOptions(screen.getByRole('combobox', { name: '选择统计月份' }), '2026-10')
    await openAutoscalingTab(/弹性模板/)
    const armBtn = screen.getAllByRole('button', { name: /linux\/arm64/ })[0]
    if (!armBtn) throw new Error('missing linux/arm64 cluster button')
    await userEvent.click(armBtn)
    expect(screen.getByRole('button', { name: 'gcp-arm-2c' })).toBeInTheDocument()
    first.unmount()

    // 模拟 POST 重定向导致 App.tsx 变更 view.seq 重新挂载
    renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    expect(screen.getByRole('tab', { name: /弹性模板/ })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByRole('button', { name: 'gcp-arm-2c' })).toBeInTheDocument()

    await openAutoscalingTab(/成本与用量/)
    expect(screen.getByRole('combobox', { name: '选择统计月份' })).toHaveValue('2026-10')
  })

  it('概览活跃实例快捷区最多显示 5 条并支持终止确认与查看全部入口', async () => {
    const manyInstances = Array.from({ length: 6 }, (_, idx) => ({
      ID: 100 + idx,
      Name: `kiln-inst-${idx + 1}`,
      ProviderName: 'gcp-main',
      ProviderKind: 'gcp',
      TemplateName: 'linux-spot-4c',
      Zone: 'us-central1-a',
      CacheDiskName: '',
      State: 'online',
      Spot: true,
      TriggerReason: 'overflow',
      TerminationReason: '',
      JobsExecuted: idx,
      CreatedAt: '2026-11-05T04:30:00Z',
      BootedAt: '2026-11-05T04:31:00Z',
      LastError: '',
    }))
    renderPage(makeAutoscalingPage({ Instances: manyInstances }), '/settings/autoscaling')
    expect(screen.getByRole('button', { name: '查看全部 6 个实例' })).toBeInTheDocument()
    expect(screen.queryByText('kiln-inst-1')).not.toBeInTheDocument()
    expect(screen.getByText('kiln-inst-6')).toBeInTheDocument()

    const firstTerminate = screen.getAllByRole('button', { name: '终止' })[0]
    if (!firstTerminate) throw new Error('missing terminate button')
    await userEvent.click(firstTerminate)
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText('终止弹性实例 kiln-inst-6？')).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '确认终止 kiln-inst-6' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/instances/105/terminate')
  })

  it('支持在全局控制区设置与清除跨账号空闲缓存盘上限，且中英文切换无残留中文', async () => {
    const { container } = renderPage(
      makeAutoscalingPage({
        GlobalMaxIdleCacheDisks: 4,
        IdleCacheDisks: 2,
      }),
      '/settings/autoscaling',
    )
    expect(screen.getByText('当前闲置 2 / 全局上限 4')).toBeInTheDocument()

    const budgetForm = screen.getByRole('form', { name: '设置全局空闲缓存盘总量上限' })
    const input = within(budgetForm).getByRole('spinbutton', { name: '全局空闲缓存盘上限' })
    expect(input).toHaveValue(4)
    await userEvent.clear(input)
    await userEvent.type(input, '6')
    await userEvent.click(within(budgetForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/disk-budget')
    expect(new URLSearchParams(posts[0]?.body).get('max_idle_cache_disks')).toBe('6')

    await userEvent.click(screen.getByRole('button', { name: '清除上限' }))
    await waitFor(() => expect(posts).toHaveLength(2))
    expect(posts[1]?.url).toBe('/settings/autoscaling/disk-budget')
    expect(new URLSearchParams(posts[1]?.body).get('max_idle_cache_disks')).toBe('')

    await switchLocale('English')
    expect(screen.getByText('Idle 2 / Global cap 4')).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })
})
