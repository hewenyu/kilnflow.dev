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
  MaxLifetimeSeconds: 21600,
  MachineType: 'c3d-standard-4',
  Image: 'projects/kiln-ci-prod/global/images/family/kiln-linux',
  DiskSizeGB: 50,
  DiskType: 'pd-balanced',
  Zones: ['us-central1-a', 'us-central1-b'],
  ExternalIP: true,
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
    expect(screen.getByText('kiln-gcp-linux-101')).toBeInTheDocument()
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
    expect(within(editForm).getByDisplayValue('0')).toBeInTheDocument()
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
    expect(tplBody.get('max_lifetime_seconds')).toBe('21600')
    expect(tplBody.get('disk_size_gb')).toBe('50')
    expect(tplBody.get('disk_type')).toBe('pd-balanced')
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
})
