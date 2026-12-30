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

describe('弹性云算力 · 弹性模板三层披露、检视器与表单契约', () => {
  it('按云账号与动态平台簇三层披露：默认折叠平台簇、搜索/筛选自动展开、支持按平台跨云分组与全部展开收起', async () => {
    renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    await openAutoscalingTab(/弹性模板/)

    // 平台簇默认折叠，摘要行展示平台名、模板数、规格区间、模式汇总
    const armCluster = screen.getAllByRole('button', { name: /linux\/arm64/ })[0]
    if (!armCluster) throw new Error('missing linux/arm64 cluster')
    expect(armCluster).toHaveAttribute('aria-expanded', 'false')
    expect(within(armCluster).getByText('2 个模板')).toBeInTheDocument()
    expect(within(armCluster).getByText('2C4G–8C16G')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'gcp-arm-2c' })).not.toBeInTheDocument()

    // 平台下拉自动包含动态平台 darwin/arm64
    const platformSelect = screen.getByRole('combobox', { name: '按平台筛选' })
    expect(within(platformSelect).getByRole('option', { name: 'darwin/arm64' })).toBeInTheDocument()

    // 搜索自动展开匹配簇
    const searchInput = screen.getByRole('textbox', { name: /搜索模板名/ })
    await userEvent.type(searchInput, 'mac2.metal')
    expect(screen.getByRole('button', { name: 'aws-mac-m2' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'gcp-arm-2c' })).not.toBeInTheDocument()

    await userEvent.clear(searchInput)
    expect(screen.queryByRole('button', { name: 'aws-mac-m2' })).not.toBeInTheDocument()

    // 全部展开 / 全部收起
    await userEvent.click(screen.getByRole('button', { name: '全部展开' }))
    expect(screen.getByRole('button', { name: 'gcp-arm-2c' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'aws-mac-m2' })).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: '全部收起' }))
    expect(screen.queryByRole('button', { name: 'gcp-arm-2c' })).not.toBeInTheDocument()

    // 切换按平台跨云分组
    await userEvent.click(screen.getByRole('button', { name: '按平台' }))
    const crossArm = screen.getByRole('button', { name: /linux\/arm64/ })
    expect(within(crossArm).getByText('3 个模板')).toBeInTheDocument()
    await userEvent.click(crossArm)
    expect(screen.getByRole('button', { name: 'gcp-arm-2c' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'aws-arm-4c' })).toBeInTheDocument()

    // 选中仅 GCP 存在的平台筛选后切换云范围至 AWS：失效平台筛选自动回退为全部平台，不误清空列表
    await userEvent.selectOptions(platformSelect, 'windows/amd64')
    expect(screen.getByRole('button', { name: 'gcp-win-4c' })).toBeInTheDocument()
    await userEvent.click(within(screen.getByRole('group', { name: '按云厂商筛选' })).getByRole('button', { name: /AWS/ }))
    expect(platformSelect).toHaveValue('')
    expect(screen.getByRole('button', { name: /darwin\/arm64/ })).toBeInTheDocument()
  })

  it('超过 3 个云账号时默认折叠首个之后的无异常账号，有告警账号保持展开', async () => {
    const providers = [1, 2, 3, 4].map((id) => ({
      ID: id,
      Name: `acct-${id}`,
      Kind: 'gcp',
      Enabled: true,
      MaxInstances: 4,
      ProjectID: `proj-${id}`,
      Network: 'default',
      Subnetwork: '',
      ClusterTag: '',
      CredentialsHint: 'sa',
      HasCredentials: true,
      LastError: '',
      LastCheckedAt: null,
    }))
    const templates = [
      { ...baseTemplate, ID: 1, ProviderID: 1, ProviderName: 'acct-1', Name: 't1' },
      { ...baseTemplate, ID: 2, ProviderID: 2, ProviderName: 'acct-2', Name: 't2' },
      { ...baseTemplate, ID: 3, ProviderID: 3, ProviderName: 'acct-3', Name: 't3', LastError: 'zone full' },
      { ...baseTemplate, ID: 4, ProviderID: 4, ProviderName: 'acct-4', Name: 't4' },
    ]
    renderPage(makeAutoscalingPage({ Providers: providers, Templates: templates }), '/settings/autoscaling')
    await openAutoscalingTab(/弹性模板/)

    expect(screen.getByRole('button', { name: /acct-1/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('button', { name: /acct-2/ })).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByRole('button', { name: /acct-3/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('button', { name: /acct-4/ })).toHaveAttribute('aria-expanded', 'false')
  })

  it('模板行支持三态扩容模式切换、未来冷却展示，点击进入检视器展示全部 4 组参数与标称套餐', async () => {
    const future = new Date(Date.now() + 10 * 60 * 1000).toISOString()
    const past = new Date(Date.now() - 10 * 60 * 1000).toISOString()
    const { container } = renderPage(
      makeAutoscalingPage({
        Templates: [
          {
            ...baseTemplate,
            ID: 21,
            Name: 'linux-arm64-4c8g',
            Platforms: ['linux/arm64'],
            CPU: 4,
            MemoryGiB: 8,
            SchedulableMemoryGiB: 7.5,
            MaxJobs: 1,
            NominalCapacity: true,
            OSLicensePerVCPUHourlyUSD: 0.046,
            DiskGBMonthlyUSD: 0.1,
            EphemeralIPHourlyUSD: 0.005,
            MinBillingSeconds: 120,
            FastIdleTimeoutSeconds: 45,
            NetworkTier: 'PREMIUM',
            CooldownUntil: future,
          },
          {
            ...baseTemplate,
            ID: 22,
            Name: 'linux-arm64-past',
            Platforms: ['linux/arm64'],
            CooldownUntil: past,
          },
        ],
      }),
      '/settings/autoscaling',
    )
    await openAutoscalingTab(/弹性模板/)
    await userEvent.click(screen.getByRole('button', { name: /linux\/arm64/ }))

    // 仅未来冷却显示
    expect(screen.getAllByText(/冷却中，持续至/)).toHaveLength(1)

    // 快速三态模式切换
    const modeGroup = screen.getByRole('group', { name: '切换模板 linux-arm64-4c8g 的扩容模式' })
    expect(within(modeGroup).getByRole('button', { name: '自动' })).toHaveAttribute('aria-pressed', 'true')
    await userEvent.click(within(modeGroup).getByRole('button', { name: '仅缺口' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/templates/21/mode')
    expect(new URLSearchParams(posts[0]?.body).get('scale_mode')).toBe('missing_only')

    // 打开检视器 Dialog 查看 4 组完整技术参数
    await userEvent.click(screen.getByRole('button', { name: 'linux-arm64-4c8g' }))
    const inspector = screen.getByRole('dialog')
    expect(within(inspector).getByText('4 核 / 8 GiB（4C8G · 独占套餐，最多 1 并发）')).toBeInTheDocument()
    expect(within(inspector).getByText('7.5 GiB（严格模式基线）')).toBeInTheDocument()
    expect(within(inspector).getByText('$0.0460/vCPU·小时')).toBeInTheDocument()
    expect(within(inspector).getByText('$0.1000/GB·月')).toBeInTheDocument()
    expect(within(inspector).getByText('120s')).toBeInTheDocument()
    expect(within(inspector).getByText('45s')).toBeInTheDocument()
    expect(within(inspector).getByText('PREMIUM')).toBeInTheDocument()

    await switchLocale('English')
    expect(within(inspector).getByText('4 CPU / 8 GiB (4C8G · nominal exclusive, max 1 job)')).toBeInTheDocument()
    expect(within(inspector).getByText('7.5 GiB (strict-mode baseline)')).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])

    // 从检视器一键进入编辑对话框
    await userEvent.click(within(inspector).getByRole('button', { name: 'Edit template' }))
    expect(screen.getByRole('form', { name: 'Edit elastic template linux-arm64-4c8g' })).toBeInTheDocument()
  })

  it('新建与编辑模板对话框保留全部默认值、标称独占逻辑、缓存盘开关与高级折叠区提交契约', async () => {
    renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    await openAutoscalingTab(/弹性模板/)

    await userEvent.click(screen.getByRole('button', { name: '添加模板' }))
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })

    // 默认 max_jobs=2 时标称开关禁用；改为 1 后启用
    const nominalCheck = within(addForm).getByRole('checkbox', { name: '按标称套餐匹配容量（独占弹性机）' })
    expect(nominalCheck).toBeDisabled()
    const maxJobsInput = within(addForm).getByLabelText(/单机最大并发 job/)
    await userEvent.clear(maxJobsInput)
    await userEvent.type(maxJobsInput, '1')
    expect(nominalCheck).toBeEnabled()
    await userEvent.click(nominalCheck)

    const memInput = within(addForm).getByLabelText(/套餐标称内存/)
    await userEvent.clear(memInput)
    await userEvent.type(memInput, '8')
    expect(within(addForm).getByText(/严格内存请求（strict: true）将按保守实测基线 7\.5 GiB 规划/)).toBeInTheDocument()

    // 启用缓存盘：默认 60 GiB
    const cacheBox = within(addForm).getByRole('checkbox', { name: '启用持久化缓存盘' })
    await userEvent.click(cacheBox)
    const cacheSize = within(addForm).getByLabelText(/缓存盘容量（GiB）/)
    expect(cacheSize).toHaveValue(60)
    await userEvent.clear(cacheSize)
    await userEvent.type(cacheSize, '100')
    await userEvent.type(within(addForm).getByLabelText(/缓存盘类型/), 'hyperdisk-balanced')

    await userEvent.type(within(addForm).getByLabelText(/模板名称/), 'tier-4c8g')
    await userEvent.type(within(addForm).getByLabelText(/机型/), 'e2-custom-4-8192')
    await userEvent.type(within(addForm).getByLabelText(/可用区/), 'us-central1-a')
    await userEvent.type(within(addForm).getByLabelText(/镜像/), 'projects/p/global/images/linux')
    await userEvent.click(within(addForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/templates')
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('name')).toBe('tier-4c8g')
    expect(body.get('max_jobs')).toBe('1')
    expect(body.get('nominal_capacity')).toBe('true')
    expect(body.get('cache_disk_enabled')).toBe('true')
    expect(body.get('cache_disk_size_gb')).toBe('100')
    expect(body.get('cache_disk_type')).toBe('hyperdisk-balanced')
    expect(body.get('idle_timeout_seconds')).toBe('600')
    expect(body.get('first_idle_timeout_seconds')).toBe('300')
    expect(body.get('fast_idle_timeout_seconds')).toBe('')
    expect(body.get('max_lifetime_seconds')).toBe('21600')
    expect(body.get('network_tier')).toBe('STANDARD')
  })

  it('编辑模板支持展开高级折叠区修改拆项单价、快速空闲回收、网络层级与关闭缓存盘', async () => {
    renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    await openAutoscalingTab(/弹性模板/)
    await userEvent.click(screen.getByRole('button', { name: /linux\/amd64/ }))
    await userEvent.click(screen.getByRole('button', { name: '编辑' }))

    const editForm = screen.getByRole('form', { name: '编辑弹性模板 linux-spot-4c' })
    await userEvent.click(within(editForm).getByText('计费拆项与优先级'))
    const diskCost = within(editForm).getByLabelText(/磁盘月费/)
    await userEvent.clear(diskCost)
    await userEvent.type(diskCost, '0.17')
    const minBill = within(editForm).getByLabelText(/最低计费时长/)
    await userEvent.clear(minBill)
    await userEvent.type(minBill, '90')

    await userEvent.click(within(editForm).getByText('超时回收与网络层级'))
    const fastIdle = within(editForm).getByLabelText(/快速空闲回收（秒）/)
    await userEvent.clear(fastIdle)
    await userEvent.type(fastIdle, '0')
    await userEvent.selectOptions(within(editForm).getByLabelText(/公网网络层级/), 'PREMIUM')

    await userEvent.click(within(editForm).getByRole('checkbox', { name: '启用持久化缓存盘' }))
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('id')).toBe('11')
    expect(body.get('disk_gb_monthly_usd')).toBe('0.17')
    expect(body.get('min_billing_seconds')).toBe('90')
    expect(body.get('fast_idle_timeout_seconds')).toBe('0')
    expect(body.get('network_tier')).toBe('PREMIUM')
    expect(body.get('cache_disk_enabled')).toBe('false')
  })

  it('422 编辑与高级区校验失败时自动切到模板标签、打开对话框并自动展开含错误的折叠区', () => {
    // 1. 编辑模板 cpu 错误
    const r1 = renderPage(
      makeAutoscalingPage({
        Form: {
          Failed: true,
          Values: { form_kind: 'template', id: '11', name: 'linux-spot-4c', cpu: '0' },
          Errors: { cpu: 'CPU 必须大于 0' },
        },
      }),
      '/settings/autoscaling',
    )
    expect(screen.getByRole('tab', { name: /弹性模板/ })).toHaveAttribute('aria-selected', 'true')
    const editForm = screen.getByRole('form', { name: '编辑弹性模板 linux-spot-4c' })
    expect(within(editForm).getByLabelText(/CPU（核）/)).toHaveValue(0)
    expect(within(editForm).getByText('CPU 必须大于 0')).toBeInTheDocument()
    r1.unmount()

    // 2. 高级折叠区（超时与网络 + 缓存盘）422 自动展开
    renderPage(
      makeAutoscalingPage({
        Form: {
          Failed: true,
          Values: {
            form_kind: 'template',
            id: '',
            cache_disk_enabled: 'true',
            cache_disk_size_gb: '5',
            fast_idle_timeout_seconds: '5',
            network_tier: 'ULTRA',
            disk_gb_monthly_usd: '-1',
          },
          Errors: {
            cache_disk_size_gb: { id: 'settingsAutoscaling.errCacheDiskSize', params: { min: 10, max: 65536 } },
            fast_idle_timeout_seconds: { id: 'settingsAutoscaling.errFastIdle', params: { min: 15, max: 600 } },
            network_tier: { id: 'settingsAutoscaling.errNetworkTier' },
            disk_gb_monthly_usd: { id: 'settingsAutoscaling.errNonNeg', params: { name: 'disk_gb_monthly_usd' } },
          },
        },
      }),
      '/settings/autoscaling',
    )
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    const billingDetails = within(addForm).getByText('计费拆项与优先级').closest('details')
    const timeoutsDetails = within(addForm).getByText('超时回收与网络层级').closest('details')
    expect(billingDetails).toHaveAttribute('open')
    expect(timeoutsDetails).toHaveAttribute('open')
    expect(within(addForm).getByText(/缓存盘容量必须在 10 到 65,536 GiB 之间/)).toBeInTheDocument()
    expect(within(addForm).getByText(/快速空闲回收必须为 0（关闭）或在 15 到 600 秒之间/)).toBeInTheDocument()
    expect(within(addForm).getByText('网络层级必须是 STANDARD 或 PREMIUM')).toBeInTheDocument()
  })
})
