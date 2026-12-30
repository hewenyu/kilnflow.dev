import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { chineseLeft, envelope, renderPage, switchLocale } from '../test/render'

let posts: { url: string; body: string }[] = []

beforeEach(() => {
  posts = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = input instanceof Request ? input.url : String(input)
      if (init?.method === 'POST') posts.push({ url, body: init.body instanceof URLSearchParams ? init.body.toString() : '' })
      return Promise.resolve(new Response(JSON.stringify({ Redirect: '/settings/autoscaling' }), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
})

const baseTemplate = {
  ID: 11,
  ProviderID: 1,
  ProviderName: 'gcp-main',
  ProviderKind: 'gcp',
  Name: 'linux-spot-4c',
  Pool: 'default',
  ScaleMode: 'auto',
  Platforms: ['linux/amd64'],
  Executors: ['host', 'oci'],
  CPU: 4,
  MemoryGiB: 16,
  MaxJobs: 2,
  Spot: true,
  HourlyCostUSD: 0.045,
  Priority: 100,
  MaxInstances: 6,
  QueueGraceSeconds: 60,
  IdleTimeoutSeconds: 600,
  FirstIdleTimeoutSeconds: 300,
  FastIdleTimeoutSeconds: 60,
  MaxLifetimeSeconds: 21600,
  MachineType: 'c3d-standard-4',
  Image: 'projects/kiln-ci-prod/global/images/family/kiln-linux',
  DiskSizeGB: 50,
  DiskType: 'pd-balanced',
  CacheDiskEnabled: true,
  CacheDiskSizeGB: 80,
  CacheDiskType: 'hyperdisk-balanced',
  Zones: ['us-central1-a', 'us-central1-b'],
  ExternalIP: true,
  NetworkTier: 'STANDARD',
  RunnerDownloadURL: 'https://downloads.example.com/kiln-runner',
  CooldownUntil: null,
  LastError: '',
}

function makePage(overrides: Record<string, unknown> = {}) {
  return envelope({
    Page: 'settings_autoscaling',
    Title: { id: 'settings.titleAutoscaling' },
    Nav: 'settings',
    Status: 200,
    Session: { Login: 'octocat', Admin: true, ViaToken: false, Bound: true },
    CSRF: 'csrf-token',
    OAuth: true,
    Active: 0,
    Flash: '',
    Data: {
      Section: 'autoscaling',
      Configured: true,
      GlobalEnabled: true,
      SupportedKinds: ['gcp'],
      Providers: [
        {
          ID: 1,
          Name: 'gcp-main',
          Kind: 'gcp',
          Enabled: true,
          MaxInstances: 10,
          ProjectID: 'kiln-ci-prod',
          Network: 'default',
          Subnetwork: 'regions/us-central1/subnetworks/default',
          ClusterTag: 'kiln-prod',
          CredentialsHint: 'kiln-sa@kiln-ci-prod.iam.gserviceaccount.com (…a1b2)',
          HasCredentials: true,
          LastError: '',
          LastCheckedAt: '2026-11-05T04:50:00Z',
        },
      ],
      Templates: [baseTemplate],
      Instances: [
        {
          ID: 101,
          Name: 'kiln-gcp-linux-101',
          ProviderName: 'gcp-main',
          ProviderKind: 'gcp',
          TemplateName: 'linux-spot-4c',
          Zone: 'us-central1-a',
          CacheDiskName: 'kiln-cache-t11-a1',
          State: 'online',
          Spot: true,
          TriggerReason: 'overflow',
          TerminationReason: '',
          JobsExecuted: 3,
          CreatedAt: '2026-11-05T04:30:00Z',
          BootedAt: '2026-11-05T04:31:00Z',
          LastError: '',
        },
      ],
      CacheDisks: [
        {
          ID: 501,
          Name: 'kiln-cache-t11-a1',
          ProviderName: 'gcp-main',
          ProviderKind: 'gcp',
          TemplateName: 'linux-spot-4c',
          Zone: 'us-central1-a',
          SizeGB: 80,
          DiskType: 'hyperdisk-balanced',
          State: 'attached',
          AttachedInstanceName: 'kiln-gcp-linux-101',
          BootFailures: 0,
          CooldownUntil: null,
          LastUsedAt: '2026-11-05T04:35:00Z',
          CreatedAt: '2026-11-04T02:00:00Z',
          DeletedAt: null,
          LastError: '',
        },
        {
          ID: 502,
          Name: 'kiln-cache-t11-b2',
          ProviderName: 'gcp-main',
          ProviderKind: 'gcp',
          TemplateName: 'linux-spot-4c',
          Zone: 'us-central1-b',
          SizeGB: 80,
          DiskType: 'hyperdisk-balanced',
          State: 'idle',
          AttachedInstanceName: '',
          BootFailures: 1,
          CooldownUntil: null,
          LastUsedAt: '2026-11-05T01:20:00Z',
          CreatedAt: '2026-11-03T10:00:00Z',
          DeletedAt: null,
          LastError: '',
        },
      ],
      MonthlyUsage: [
        {
          Month: '2026-11',
          ProviderKind: 'gcp',
          ProviderName: 'gcp-main',
          TemplateName: 'linux-spot-4c',
          Spot: true,
          Launches: 18,
          Failures: 1,
          Preemptions: 2,
          JobsExecuted: 64,
          RuntimeSeconds: 7500,
          EstimatedCostUSD: 1.42,
        },
      ],
      CurrentMonth: {
        Month: '2026-11',
        ActiveInstances: 1,
        BootingInstances: 0,
        Launches: 18,
        Preemptions: 2,
        RuntimeSeconds: 7500,
        EstimatedCostUSD: 1.42,
      },
      Form: null,
      ...overrides,
    },
  })
}

describe('设置 · 弹性云算力', () => {
  it('渲染 L0 全局控制与本月 KPI、L1 云账号、L2 弹性模板、活跃实例与月度汇总', () => {
    renderPage(makePage(), '/settings/autoscaling')
    expect(screen.getByRole('heading', { level: 1, name: '弹性云算力' })).toBeInTheDocument()
    expect(screen.getByText('关闭后不再触发新扩容，任务将排队等待常驻 Runner；已开弹性机照常空闲回收。')).toBeInTheDocument()
    expect(screen.getAllByText('$1.42').length).toBeGreaterThanOrEqual(2)
    expect(screen.getByText('gcp-main')).toBeInTheDocument()
    expect(screen.getByText('kiln-sa@kiln-ci-prod.iam.gserviceaccount.com (…a1b2)')).toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'linux-spot-4c' })).toBeInTheDocument()
    expect(screen.getAllByText('kiln-gcp-linux-101').length).toBeGreaterThanOrEqual(2)
    expect(screen.getAllByText('kiln-cache-t11-a1').length).toBeGreaterThanOrEqual(2)
    expect(screen.getByText('kiln-cache-t11-b2')).toBeInTheDocument()
    expect(screen.getByText('2026-11')).toBeInTheDocument()
  })

  it('未配置 KILN_MASTER_KEY 时提示并禁用开启全局开关与添加云账号，但已开启时仍允许关闭', () => {
    renderPage(makePage({ Configured: false, GlobalEnabled: false, Providers: [], Templates: [], Instances: [] }), '/settings/autoscaling')
    expect(screen.getByText('需要先配置加密主密钥')).toBeInTheDocument()
    expect(screen.getByText(/KILN_MASTER_KEY/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '开启全局扩容' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '添加云账号' })).toBeDisabled()

    renderPage(makePage({ Configured: false, GlobalEnabled: true, Providers: [], Templates: [], Instances: [] }), '/settings/autoscaling')
    expect(screen.getByRole('button', { name: '关闭全局扩容' })).toBeEnabled()
  })

  it('422 字段校验失败时自动展开对应表单、回填非敏感值、绝不回填凭据并完整展示错误', () => {
    renderPage(
      makePage({
        Form: {
          Failed: true,
          Values: {
            form_kind: 'provider',
            id: '',
            name: 'gcp-main',
            kind: 'gcp',
            project_id: 'dup-proj',
            max_instances: '12',
            enabled: 'false',
            credentials_json: 'SHOULD_NEVER_FILL',
          },
          Errors: {
            name: '云账号名称已存在',
          },
        },
      }),
      '/settings/autoscaling',
    )
    const addForm = screen.getByRole('form', { name: '添加云账号表单' })
    expect(within(addForm).getByDisplayValue('dup-proj')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('12')).toBeInTheDocument()
    expect(within(addForm).getByLabelText(/服务账号凭据 JSON/)).toHaveValue('')
    expect(within(addForm).getByText('云账号名称已存在')).toBeInTheDocument()
    expect(screen.getAllByText('云账号名称已存在').length).toBeGreaterThanOrEqual(2)
  })

  it('422 编辑模板校验失败时自动展开对应模板编辑表单并展示字段错误', () => {
    renderPage(
      makePage({
        Form: {
          Failed: true,
          Values: {
            form_kind: 'template',
            id: '11',
            name: 'linux-spot-4c',
            cpu: '0',
          },
          Errors: {
            cpu: 'CPU 必须大于 0',
          },
        },
      }),
      '/settings/autoscaling',
    )
    const editForm = screen.getByRole('form', { name: '编辑弹性模板 linux-spot-4c' })
    expect(within(editForm).getByLabelText(/CPU（核）/)).toHaveValue(0)
    expect(within(editForm).getByText('CPU 必须大于 0')).toBeInTheDocument()
  })

  it('仅对 booting 和 online 实例显示终止按钮，creating 和 draining 不显示', () => {
    renderPage(
      makePage({
        Instances: [
          {
            ID: 201,
            Name: 'inst-creating',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: '',
            State: 'creating',
            Spot: true,
            TriggerReason: 'hard_gap',
            TerminationReason: '',
            JobsExecuted: 0,
            CreatedAt: '2026-11-05T04:50:00Z',
            BootedAt: null,
            LastError: '',
          },
          {
            ID: 202,
            Name: 'inst-booting',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-a',
            State: 'booting',
            Spot: true,
            TriggerReason: 'hard_gap',
            TerminationReason: '',
            JobsExecuted: 0,
            CreatedAt: '2026-11-05T04:50:00Z',
            BootedAt: null,
            LastError: '',
          },
          {
            ID: 203,
            Name: 'inst-draining',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-a',
            State: 'draining',
            Spot: true,
            TriggerReason: 'overflow',
            TerminationReason: 'manual',
            JobsExecuted: 1,
            CreatedAt: '2026-11-05T04:40:00Z',
            BootedAt: '2026-11-05T04:41:00Z',
            LastError: '',
          },
        ],
      }),
      '/settings/autoscaling',
    )
    const creatingRow = screen.getByText('inst-creating').closest('tr')
    const bootingRow = screen.getByText('inst-booting').closest('tr')
    const drainingRow = screen.getByText('inst-draining').closest('tr')
    if (!creatingRow || !bootingRow || !drainingRow) throw new Error('missing instance rows')
    expect(within(creatingRow).queryByRole('button', { name: '终止' })).not.toBeInTheDocument()
    expect(within(bootingRow).getByRole('button', { name: '终止' })).toBeInTheDocument()
    expect(within(drainingRow).queryByRole('button', { name: '终止' })).not.toBeInTheDocument()
  })

  it('模板 CooldownUntil 仅在未来时显示截止时间，已过期时不显示冷却中', () => {
    const future = new Date(Date.now() + 10 * 60 * 1000).toISOString()
    const past = new Date(Date.now() - 10 * 60 * 1000).toISOString()
    renderPage(
      makePage({
        Templates: [
          { ...baseTemplate, ID: 21, Name: 'tpl-future', CooldownUntil: future },
          { ...baseTemplate, ID: 22, Name: 'tpl-past', CooldownUntil: past },
        ],
      }),
      '/settings/autoscaling',
    )
    expect(screen.getByText(/冷却中，持续至/)).toBeInTheDocument()
    expect(screen.queryByText(/0 秒前/)).not.toBeInTheDocument()
    expect(screen.getAllByText(/冷却中，持续至/)).toHaveLength(1)
  })

  it('切换全局扩容开关提交到 /settings/autoscaling/global', async () => {
    renderPage(makePage(), '/settings/autoscaling')
    await userEvent.click(screen.getByRole('button', { name: '关闭全局扩容' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/global')
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('enabled')).toBe('false')
    expect(body.get('csrf')).toBe('csrf-token')
  })

  it('云账号支持启停、测试连接、编辑轮换密钥、删除与新增', async () => {
    renderPage(makePage(), '/settings/autoscaling')

    await userEvent.click(screen.getByRole('button', { name: '停用' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/providers/1/toggle')
    expect(new URLSearchParams(posts[0]?.body).get('enabled')).toBe('false')

    await userEvent.click(screen.getByRole('button', { name: '测试连接' }))
    await waitFor(() => expect(posts).toHaveLength(2))
    expect(posts[1]?.url).toBe('/settings/autoscaling/providers/1/test')

    await userEvent.click(screen.getByRole('button', { name: '编辑 / 轮换密钥' }))
    const editForm = screen.getByRole('form', { name: '编辑云账号 gcp-main' })
    expect(within(editForm).getByDisplayValue('kiln-ci-prod')).toBeInTheDocument()
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(3))
    expect(posts[2]?.url).toBe('/settings/autoscaling/providers')
    const editBody = new URLSearchParams(posts[2]?.body)
    expect(editBody.get('id')).toBe('1')
    expect(editBody.get('kind')).toBe('gcp')
    expect(editBody.get('enabled')).toBe('true')

    await userEvent.click(screen.getByRole('button', { name: '添加云账号' }))
    const addForm = screen.getByRole('form', { name: '添加云账号表单' })
    await userEvent.type(within(addForm).getByLabelText(/名称/), 'gcp-backup')
    await userEvent.type(within(addForm).getByLabelText(/项目 ID/), 'kiln-backup-proj')
    await userEvent.type(within(addForm).getByLabelText(/服务账号凭据 JSON/), '{{"type":"service_account"}}')
    await userEvent.click(within(addForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(4))
    expect(posts[3]?.url).toBe('/settings/autoscaling/providers')
    const addBody = new URLSearchParams(posts[3]?.body)
    expect(addBody.get('id')).toBe('')
    expect(addBody.get('name')).toBe('gcp-backup')
    expect(addBody.get('project_id')).toBe('kiln-backup-proj')
  })

  it('模板支持三态扩容模式切换、编辑、新增默认值提交与删除确认', async () => {
    renderPage(makePage(), '/settings/autoscaling')
    const modeGroup = screen.getByRole('group', { name: '切换模板 linux-spot-4c 的扩容模式' })
    expect(within(modeGroup).getByRole('button', { name: '自动' })).toHaveAttribute('aria-pressed', 'true')

    await userEvent.click(within(modeGroup).getByRole('button', { name: '仅缺口' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/templates/11/mode')
    expect(new URLSearchParams(posts[0]?.body).get('scale_mode')).toBe('missing_only')

    await userEvent.click(screen.getByRole('button', { name: '添加模板' }))
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    expect(within(addForm).getByDisplayValue('default')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('600')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('300')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('21600')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('pd-balanced')).toBeInTheDocument()

    await userEvent.type(within(addForm).getByLabelText(/模板名称/), 'win-spot-8c')
    await userEvent.type(within(addForm).getByLabelText(/机型/), 'c3d-standard-8')
    await userEvent.type(within(addForm).getByLabelText(/可用区/), 'us-central1-a')
    await userEvent.type(within(addForm).getByLabelText(/镜像/), 'projects/p/global/images/win')
    await userEvent.click(within(addForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(2))
    expect(posts[1]?.url).toBe('/settings/autoscaling/templates')
    const tplBody = new URLSearchParams(posts[1]?.body)
    expect(tplBody.get('name')).toBe('win-spot-8c')
    expect(tplBody.get('pool')).toBe('default')
    expect(tplBody.get('scale_mode')).toBe('auto')
    expect(tplBody.get('spot')).toBe('true')
    expect(tplBody.get('idle_timeout_seconds')).toBe('600')
    expect(tplBody.get('first_idle_timeout_seconds')).toBe('300')
    expect(tplBody.get('fast_idle_timeout_seconds')).toBe('')
    expect(tplBody.get('max_lifetime_seconds')).toBe('21600')
    expect(tplBody.get('network_tier')).toBe('STANDARD')
    expect(tplBody.get('disk_size_gb')).toBe('50')
    expect(tplBody.get('disk_type')).toBe('pd-balanced')
    expect(tplBody.get('cache_disk_enabled')).toBe('false')
  })

  it('模板卡片显示缓存盘摘要，新建与编辑表单支持开启、默认 60 GiB、清空盘类型与关闭开关', async () => {
    renderPage(
      makePage({
        Templates: [
          baseTemplate,
          { ...baseTemplate, ID: 12, Name: 'linux-inherit', CacheDiskEnabled: true, CacheDiskSizeGB: 60, CacheDiskType: '' },
          { ...baseTemplate, ID: 13, Name: 'linux-no-cache', CacheDiskEnabled: false, CacheDiskSizeGB: 0, CacheDiskType: '' },
        ],
      }),
      '/settings/autoscaling',
    )

    expect(screen.getAllByText('80 GiB · hyperdisk-balanced').length).toBeGreaterThanOrEqual(1)
    expect(screen.getByText('60 GiB · 继承 pd-balanced')).toBeInTheDocument()
    expect(screen.getByText('未启用')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '添加模板' }))
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    const enableBox = within(addForm).getByRole('checkbox', { name: '启用持久化缓存盘' })
    expect(enableBox).not.toBeChecked()
    await userEvent.click(enableBox)
    const sizeInput = within(addForm).getByLabelText(/缓存盘容量（GiB）/)
    const typeInput = within(addForm).getByLabelText(/缓存盘类型/)
    expect(sizeInput).toHaveValue(60)
    expect(typeInput).toHaveAttribute('placeholder', expect.stringContaining('hyperdisk-balanced'))
    expect(typeInput).toHaveAttribute('placeholder', expect.stringContaining('pd-balanced'))

    await userEvent.type(within(addForm).getByLabelText(/模板名称/), 'linux-cache-new')
    await userEvent.type(within(addForm).getByLabelText(/机型/), 'c4a-standard-4')
    await userEvent.type(within(addForm).getByLabelText(/可用区/), 'us-central1-a')
    await userEvent.type(within(addForm).getByLabelText(/镜像/), 'projects/p/global/images/linux')
    await userEvent.clear(sizeInput)
    await userEvent.type(sizeInput, '100')
    await userEvent.type(typeInput, 'hyperdisk-balanced')
    await userEvent.click(within(addForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/templates')
    const createBody = new URLSearchParams(posts[0]?.body)
    expect(createBody.get('cache_disk_enabled')).toBe('true')
    expect(createBody.get('cache_disk_size_gb')).toBe('100')
    expect(createBody.get('cache_disk_type')).toBe('hyperdisk-balanced')

    const editButton = screen.getAllByRole('button', { name: '编辑' })[0]
    if (!editButton) throw new Error('missing edit button')
    await userEvent.click(editButton)
    const editForm = screen.getByRole('form', { name: '编辑弹性模板 linux-spot-4c' })
    const editType = within(editForm).getByLabelText(/缓存盘类型/)
    expect(editType).toHaveValue('hyperdisk-balanced')
    await userEvent.clear(editType)
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(2))
    const clearTypeBody = new URLSearchParams(posts[1]?.body)
    expect(clearTypeBody.get('id')).toBe('11')
    expect(clearTypeBody.get('cache_disk_enabled')).toBe('true')
    expect(clearTypeBody.get('cache_disk_size_gb')).toBe('80')
    expect(clearTypeBody.get('cache_disk_type')).toBe('')

    await userEvent.click(within(editForm).getByRole('checkbox', { name: '启用持久化缓存盘' }))
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(3))
    const disableBody = new URLSearchParams(posts[2]?.body)
    expect(disableBody.get('id')).toBe('11')
    expect(disableBody.get('cache_disk_enabled')).toBe('false')
  })

  it('422 缓存盘容量校验失败时自动展开模板表单并展示错误', () => {
    renderPage(
      makePage({
        Form: {
          Failed: true,
          Values: {
            form_kind: 'template',
            id: '',
            cache_disk_enabled: 'true',
            cache_disk_size_gb: '5',
            cache_disk_type: 'pd-ssd',
          },
          Errors: {
            cache_disk_size_gb: { id: 'settingsAutoscaling.errCacheDiskSize', params: { min: 10, max: 65536 } },
          },
        },
      }),
      '/settings/autoscaling',
    )
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    expect(within(addForm).getByRole('checkbox', { name: '启用持久化缓存盘' })).toBeChecked()
    expect(within(addForm).getByDisplayValue('5')).toBeInTheDocument()
    expect(within(addForm).getByText(/缓存盘容量必须在 10 到 65,536 GiB 之间/)).toBeInTheDocument()
  })

  it('持久化缓存盘列表渲染全部 6 种状态、失败信息与仅对 idle 盘提供带确认删除按钮', async () => {
    const future = new Date(Date.now() + 10 * 60 * 1000).toISOString()
    renderPage(
      makePage({
        CacheDisks: [
          {
            ID: 601,
            Name: 'disk-creating',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-a',
            SizeGB: 60,
            DiskType: 'pd-balanced',
            State: 'creating',
            AttachedInstanceName: 'inst-1',
            BootFailures: 0,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T04:50:00Z',
            CreatedAt: '2026-11-05T04:50:00Z',
            DeletedAt: null,
            LastError: '',
          },
          {
            ID: 602,
            Name: 'disk-attached',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-a',
            SizeGB: 80,
            DiskType: 'hyperdisk-balanced',
            State: 'attached',
            AttachedInstanceName: 'inst-2',
            BootFailures: 0,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T04:45:00Z',
            CreatedAt: '2026-11-05T04:00:00Z',
            DeletedAt: null,
            LastError: '',
          },
          {
            ID: 603,
            Name: 'disk-idle',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-b',
            SizeGB: 60,
            DiskType: 'pd-balanced',
            State: 'idle',
            AttachedInstanceName: '',
            BootFailures: 1,
            CooldownUntil: future,
            LastUsedAt: '2026-11-05T03:00:00Z',
            CreatedAt: '2026-11-04T03:00:00Z',
            DeletedAt: null,
            LastError: 'boot timeout once',
          },
          {
            ID: 604,
            Name: 'disk-deleting',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-b',
            SizeGB: 60,
            DiskType: 'pd-balanced',
            State: 'deleting',
            AttachedInstanceName: '',
            BootFailures: 2,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T02:00:00Z',
            CreatedAt: '2026-11-04T02:00:00Z',
            DeletedAt: null,
            LastError: 'manual delete',
          },
          {
            ID: 605,
            Name: 'disk-deleted',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-b',
            SizeGB: 60,
            DiskType: 'pd-balanced',
            State: 'deleted',
            AttachedInstanceName: '',
            BootFailures: 0,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T01:00:00Z',
            CreatedAt: '2026-11-04T01:00:00Z',
            DeletedAt: '2026-11-05T01:30:00Z',
            LastError: '',
          },
          {
            ID: 606,
            Name: 'disk-failed',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: 'us-central1-c',
            SizeGB: 60,
            DiskType: 'pd-ssd',
            State: 'failed',
            AttachedInstanceName: '',
            BootFailures: 0,
            CooldownUntil: null,
            LastUsedAt: '2026-11-05T00:30:00Z',
            CreatedAt: '2026-11-05T00:30:00Z',
            DeletedAt: '2026-11-05T00:31:00Z',
            LastError: 'quota exceeded',
          },
        ],
      }),
      '/settings/autoscaling',
    )

    const diskRow = (name: string) => {
      const row = screen.getByText(name).closest('tr')
      if (!row) throw new Error(`missing row for ${name}`)
      return row
    }

    expect(within(diskRow('disk-creating')).getByText('创建中')).toBeInTheDocument()
    expect(within(diskRow('disk-creating')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()
    expect(within(diskRow('disk-creating')).getByText('需先终止实例')).toBeInTheDocument()

    expect(within(diskRow('disk-attached')).getByText('已挂载')).toBeInTheDocument()
    expect(within(diskRow('disk-attached')).getByText('inst-2')).toBeInTheDocument()
    expect(within(diskRow('disk-attached')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()
    expect(within(diskRow('disk-attached')).getByText('需先终止实例')).toBeInTheDocument()

    expect(within(diskRow('disk-deleting')).getByText('销毁中')).toBeInTheDocument()
    expect(within(diskRow('disk-deleting')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()

    expect(within(diskRow('disk-deleted')).getByText('已删除')).toBeInTheDocument()
    expect(within(diskRow('disk-deleted')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()

    expect(within(diskRow('disk-failed')).getByText('失败')).toBeInTheDocument()
    expect(within(diskRow('disk-failed')).getByText('quota exceeded')).toBeInTheDocument()
    expect(within(diskRow('disk-failed')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()

    const idleRow = diskRow('disk-idle')
    expect(within(idleRow).getByText('闲置')).toBeInTheDocument()
    expect(within(idleRow).getByText(/冷却中，持续至/)).toBeInTheDocument()
    expect(within(idleRow).getByText('boot timeout once')).toBeInTheDocument()

    await userEvent.click(within(idleRow).getByRole('button', { name: '删除' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText('删除缓存数据盘 disk-idle？')).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '确认删除 disk-idle' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/disks/delete')
    const delBody = new URLSearchParams(posts[0]?.body)
    expect(delBody.get('name')).toBe('disk-idle')
    expect(delBody.get('csrf')).toBe('csrf-token')
  })

  it('活跃弹性实例支持确认后手动终止', async () => {
    renderPage(makePage(), '/settings/autoscaling')
    await userEvent.click(screen.getByRole('button', { name: '终止' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText('终止弹性实例 kiln-gcp-linux-101？')).toBeInTheDocument()
    await userEvent.click(within(dialog).getByRole('button', { name: '确认终止 kiln-gcp-linux-101' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/instances/101/terminate')
  })

  it('英文界面无残留中文，并支持中英文实时切换', async () => {
    const { container } = renderPage(makePage(), '/settings/autoscaling', { locale: 'en' })
    expect(screen.getByRole('heading', { level: 1, name: 'Elastic autoscaling' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Disable autoscaling' })).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])

    await switchLocale('简体中文')
    expect(screen.getByRole('heading', { level: 1, name: '弹性云算力' })).toBeInTheDocument()
  })

  it('无密钥 WIF 云账号展示脱敏身份提示而非未设置', () => {
    renderPage(
      makePage({
        Providers: [
          {
            ID: 2,
            Name: 'gcp-wif',
            Kind: 'gcp',
            AuthMode: 'wif_oidc',
            Enabled: true,
            MaxInstances: 6,
            ProjectID: 'kiln-ci-prod',
            Network: 'global/networks/default',
            Subnetwork: '',
            ClusterTag: 'kiln',
            CredentialsHint: 'wif:kiln-ctl@kiln-ci-prod.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)',
            HasCredentials: false,
            LastError: '',
            LastCheckedAt: null,
          },
        ],
      }),
      '/settings/autoscaling',
    )
    expect(
      screen.getByText('wif:kiln-ctl@kiln-ci-prod.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)'),
    ).toBeInTheDocument()
    expect(screen.queryByText('未设置')).not.toBeInTheDocument()
  })

  it('模板卡片与表单支持快速空闲回收与公网网络层级，并本地化展示 queue_empty_idle 终止原因', async () => {
    renderPage(
      makePage({
        Templates: [
          { ...baseTemplate, ID: 11, Name: 'linux-fast', FastIdleTimeoutSeconds: 45, NetworkTier: 'STANDARD' },
          { ...baseTemplate, ID: 12, Name: 'linux-off', FastIdleTimeoutSeconds: 0, NetworkTier: 'PREMIUM' },
        ],
        Instances: [
          {
            ID: 301,
            Name: 'kiln-gcp-fast-301',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-fast',
            Zone: 'us-central1-a',
            CacheDiskName: '',
            State: 'draining',
            Spot: true,
            TriggerReason: 'overflow',
            TerminationReason: 'queue_empty_idle',
            JobsExecuted: 1,
            CreatedAt: '2026-11-05T04:30:00Z',
            BootedAt: '2026-11-05T04:31:00Z',
            LastError: '',
          },
        ],
      }),
      '/settings/autoscaling',
    )

    expect(screen.getByText('45s')).toBeInTheDocument()
    expect(screen.getByText('STANDARD')).toBeInTheDocument()
    expect(screen.getByText('PREMIUM')).toBeInTheDocument()
    expect(screen.getByText('空队列快速空闲回收')).toBeInTheDocument()

    const editButton = screen.getAllByRole('button', { name: '编辑' })[0]
    if (!editButton) throw new Error('missing edit button')
    await userEvent.click(editButton)
    const editForm = screen.getByRole('form', { name: '编辑弹性模板 linux-fast' })
    const fastInput = within(editForm).getByLabelText(/快速空闲回收（秒）/)
    const tierSelect = within(editForm).getByLabelText(/公网网络层级/)
    expect(fastInput).toHaveValue(45)
    expect(tierSelect).toHaveValue('STANDARD')

    await userEvent.clear(fastInput)
    await userEvent.type(fastInput, '0')
    await userEvent.selectOptions(tierSelect, 'PREMIUM')
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('fast_idle_timeout_seconds')).toBe('0')
    expect(body.get('network_tier')).toBe('PREMIUM')

    await switchLocale('English')
    expect(screen.getByText('Queue-empty fast idle reclaim')).toBeInTheDocument()
  })

  it('422 快速空闲回收或网络层级校验失败时自动展开模板表单并展示错误', () => {
    renderPage(
      makePage({
        Form: {
          Failed: true,
          Values: {
            form_kind: 'template',
            id: '',
            fast_idle_timeout_seconds: '5',
            network_tier: 'ULTRA',
          },
          Errors: {
            fast_idle_timeout_seconds: { id: 'settingsAutoscaling.errFastIdle', params: { min: 15, max: 600 } },
            network_tier: { id: 'settingsAutoscaling.errNetworkTier' },
          },
        },
      }),
      '/settings/autoscaling',
    )
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    expect(within(addForm).getByDisplayValue('5')).toBeInTheDocument()
    expect(within(addForm).getByText(/快速空闲回收必须为 0（关闭）或在 15 到 600 秒之间/)).toBeInTheDocument()
    expect(within(addForm).getByText('网络层级必须是 STANDARD 或 PREMIUM')).toBeInTheDocument()
  })

  it('模板表单支持拆项单价与最低计费时长，当月摘要与月度用量展示拆项成本和有效执行率', async () => {
    renderPage(
      makePage({
        Templates: [
          {
            ...baseTemplate,
            ID: 21,
            Name: 'win-cost',
            OSLicensePerVCPUHourlyUSD: 0.046,
            DiskGBMonthlyUSD: 0.1,
            EphemeralIPHourlyUSD: 0.005,
            MinBillingSeconds: 120,
          },
        ],
        CurrentMonth: {
          Month: '2026-12',
          ActiveInstances: 1,
          BootingInstances: 0,
          Launches: 4,
          Preemptions: 1,
          RuntimeSeconds: 1000,
          ExecSeconds: 750,
          ComputeCostUSD: 0.25,
          LicenseCostUSD: 0.1,
          DiskCostUSD: 0.05,
          IPCostUSD: 0.02,
          EstimatedCostUSD: 0.42,
        },
        MonthlyUsage: [
          {
            Month: '2026-12',
            ProviderKind: 'gcp',
            ProviderName: 'gcp-main',
            TemplateName: 'win-cost',
            Spot: true,
            Launches: 4,
            Failures: 0,
            Preemptions: 1,
            JobsExecuted: 6,
            RuntimeSeconds: 1000,
            ExecSeconds: 750,
            ComputeCostUSD: 0.25,
            LicenseCostUSD: 0.1,
            DiskCostUSD: 0.05,
            IPCostUSD: 0.02,
            EstimatedCostUSD: 0.42,
          },
        ],
      }),
      '/settings/autoscaling',
    )

    expect(screen.getAllByText('75.0%').length).toBeGreaterThanOrEqual(2)
    expect(screen.getByText('算力 $0.25 · 授权 $0.10 · 磁盘 $0.05 · IP $0.02')).toBeInTheDocument()
    expect(screen.getByText('$0.0460/vCPU·小时')).toBeInTheDocument()
    expect(screen.getByText('$0.1000/GB·月')).toBeInTheDocument()
    expect(screen.getByText('120s')).toBeInTheDocument()

    const editButton = screen.getAllByRole('button', { name: '编辑' })[0]
    if (!editButton) throw new Error('missing edit button')
    await userEvent.click(editButton)
    const editForm = screen.getByRole('form', { name: '编辑弹性模板 win-cost' })
    const licInput = within(editForm).getByLabelText(/OS 授权费率/)
    const diskInput = within(editForm).getByLabelText(/磁盘月费/)
    const ipInput = within(editForm).getByLabelText(/公网 IP 费率/)
    const minBillInput = within(editForm).getByLabelText(/最低计费时长/)
    expect(licInput).toHaveValue(0.046)
    expect(diskInput).toHaveValue(0.1)
    expect(ipInput).toHaveValue(0.005)
    expect(minBillInput).toHaveValue(120)

    await userEvent.clear(diskInput)
    await userEvent.type(diskInput, '0.17')
    await userEvent.clear(minBillInput)
    await userEvent.type(minBillInput, '90')
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('os_license_per_vcpu_hourly_usd')).toBe('0.046')
    expect(body.get('disk_gb_monthly_usd')).toBe('0.17')
    expect(body.get('ephemeral_ip_hourly_usd')).toBe('0.005')
    expect(body.get('min_billing_seconds')).toBe('90')
  })

  it('全局控制区支持省钱/均衡/极速三档扩容策略切换并在中英文间无残留切换', async () => {
    const { container } = renderPage(makePage({ Policy: 'balanced' }), '/settings/autoscaling')
    const group = screen.getByRole('group', { name: '切换全局弹性扩容策略' })
    expect(within(group).getByRole('button', { name: '均衡 (balanced)' })).toHaveAttribute('aria-pressed', 'true')
    expect(within(group).getByRole('button', { name: '省钱 (frugal)' })).toHaveAttribute('aria-pressed', 'false')
    expect(within(group).getByRole('button', { name: '极速 (fast)' })).toHaveAttribute('aria-pressed', 'false')

    await userEvent.click(within(group).getByRole('button', { name: '省钱 (frugal)' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/policy')
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('policy')).toBe('frugal')
    expect(body.get('csrf')).toBe('csrf-token')

    await switchLocale('English')
    const enGroup = screen.getByRole('group', { name: 'Switch global autoscaling policy' })
    expect(within(enGroup).getByRole('button', { name: 'Balanced (balanced)' })).toHaveAttribute('aria-pressed', 'true')
    expect(chineseLeft(container)).toEqual([])
  })

  it('三平台 2C4G/4C8G/8C16G 套餐模板区分展示套餐规格与规划可调度内存，且表单仅在 max_jobs=1 允许启用标称匹配', async () => {
    const tierTemplates = [
      {
        ...baseTemplate,
        ID: 21,
        Name: 'linux-amd64-2c4g',
        Platforms: ['linux/amd64'],
        CPU: 2,
        MemoryGiB: 4,
        SchedulableMemoryGiB: 3.75,
        MaxJobs: 1,
        NominalCapacity: true,
        MachineType: 'e2-custom-2-4096',
      },
      {
        ...baseTemplate,
        ID: 22,
        Name: 'linux-arm64-4c8g',
        Platforms: ['linux/arm64'],
        CPU: 4,
        MemoryGiB: 8,
        SchedulableMemoryGiB: 7.5,
        MaxJobs: 1,
        NominalCapacity: true,
        MachineType: 't2a-standard-4',
      },
      {
        ...baseTemplate,
        ID: 23,
        Name: 'windows-amd64-8c16g',
        Platforms: ['windows/amd64'],
        Executors: ['host'],
        CPU: 8,
        MemoryGiB: 16,
        SchedulableMemoryGiB: 15.5,
        MaxJobs: 1,
        NominalCapacity: true,
        MachineType: 'n2d-standard-8',
      },
    ]

    const { container } = renderPage(makePage({ Templates: tierTemplates }), '/settings/autoscaling')
    expect(screen.getByText('2 核 / 4 GiB（2C4G · 独占套餐，最多 1 并发）')).toBeInTheDocument()
    expect(screen.getByText('3.75 GiB（严格模式基线）')).toBeInTheDocument()
    expect(screen.getByText('4 核 / 8 GiB（4C8G · 独占套餐，最多 1 并发）')).toBeInTheDocument()
    expect(screen.getByText('7.5 GiB（严格模式基线）')).toBeInTheDocument()
    expect(screen.getByText('8 核 / 16 GiB（8C16G · 独占套餐，最多 1 并发）')).toBeInTheDocument()
    expect(screen.getByText('15.5 GiB（严格模式基线）')).toBeInTheDocument()

    // 新增模板默认 max_jobs=2 时标称开关禁用，改为 1 后可勾选并提交 nominal_capacity=true
    await userEvent.click(screen.getByRole('button', { name: '添加模板' }))
    const addForm = screen.getByRole('form', { name: '添加弹性模板表单' })
    const nominalCheck = within(addForm).getByRole('checkbox', { name: '按标称套餐匹配容量（独占弹性机）' })
    expect(nominalCheck).toBeDisabled()

    const maxJobsInput = within(addForm).getByLabelText(/单机最大并发 job/)
    await userEvent.clear(maxJobsInput)
    await userEvent.type(maxJobsInput, '1')
    expect(nominalCheck).toBeEnabled()
    await userEvent.click(nominalCheck)
    expect(nominalCheck).toBeChecked()

    await userEvent.type(within(addForm).getByLabelText(/模板名称/), 'tier-4c8g')
    await userEvent.clear(within(addForm).getByLabelText(/套餐标称内存/))
    await userEvent.type(within(addForm).getByLabelText(/套餐标称内存/), '8')
    await userEvent.type(within(addForm).getByLabelText(/机型/), 'e2-custom-4-8192')
    await userEvent.type(within(addForm).getByLabelText(/可用区/), 'us-central1-a')
    await userEvent.type(within(addForm).getByLabelText(/镜像/), 'projects/p/global/images/linux')
    expect(within(addForm).getByText(/严格内存请求（strict: true）将按保守实测基线 7\.5 GiB 规划/)).toBeInTheDocument()

    await userEvent.click(within(addForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    const body = new URLSearchParams(posts[0]?.body)
    expect(body.get('max_jobs')).toBe('1')
    expect(body.get('nominal_capacity')).toBe('true')

    await switchLocale('English')
    expect(screen.getByText('4 CPU / 8 GiB (4C8G · nominal exclusive, max 1 job)')).toBeInTheDocument()
    expect(screen.getByText('7.5 GiB (strict-mode baseline)')).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })
})
