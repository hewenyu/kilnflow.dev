import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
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

describe('弹性云算力 · 云账号标签与表单对话框', () => {
  it('按云厂商分组展示云账号，支持详情展开、启停、测试连接、对话框编辑轮换与新增', async () => {
    renderPage(makeAutoscalingPage(), '/settings/autoscaling')
    await openAutoscalingTab(/云账号/)

    expect(screen.getByRole('heading', { level: 3, name: 'gcp-main' })).toBeInTheDocument()
    expect(screen.queryByText('kiln-sa@kiln-ci-prod.iam.gserviceaccount.com (…a1b2)')).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '查看配置' }))
    expect(screen.getByText('kiln-sa@kiln-ci-prod.iam.gserviceaccount.com (…a1b2)')).toBeInTheDocument()
    expect(screen.getByText('regions/us-central1/subnetworks/default')).toBeInTheDocument()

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
    expect(within(editForm).getByLabelText(/服务账号凭据 JSON/)).toHaveValue('')
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(3))
    expect(posts[2]?.url).toBe('/settings/autoscaling/providers')
    const editBody = new URLSearchParams(posts[2]?.body)
    expect(editBody.get('id')).toBe('1')
    expect(editBody.get('kind')).toBe('gcp')
    expect(editBody.get('enabled')).toBe('true')
    await userEvent.click(within(editForm).getByRole('button', { name: '取消' }))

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

  it('多云场景支持按云厂商折叠云账号分组', async () => {
    renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    await openAutoscalingTab(/云账号/)

    const panel = screen.getByRole('tabpanel')
    const gcpGroupBtn = within(panel).getByRole('button', { name: /^GCP/ })
    expect(gcpGroupBtn).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('heading', { level: 3, name: 'gcp-prod' })).toBeInTheDocument()

    await userEvent.click(gcpGroupBtn)
    expect(gcpGroupBtn).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByRole('heading', { level: 3, name: 'gcp-prod' })).not.toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 3, name: 'aws-build' })).toBeInTheDocument()
  })

  it('422 字段校验失败时自动切换到云账号标签、打开对话框、回填非敏感值且绝不回填凭据', () => {
    renderPage(
      makeAutoscalingPage({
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
    expect(screen.getByRole('tab', { name: /云账号/ })).toHaveAttribute('aria-selected', 'true')
    const addForm = screen.getByRole('form', { name: '添加云账号表单' })
    expect(within(addForm).getByDisplayValue('dup-proj')).toBeInTheDocument()
    expect(within(addForm).getByDisplayValue('12')).toBeInTheDocument()
    expect(within(addForm).getByLabelText(/服务账号凭据 JSON/)).toHaveValue('')
    expect(within(addForm).getByText('云账号名称已存在')).toBeInTheDocument()
    expect(screen.getAllByText('云账号名称已存在').length).toBeGreaterThanOrEqual(2)
  })

  it('无密钥 WIF 云账号展开配置后展示脱敏身份提示而非未设置，并支持英文无残留切换', async () => {
    const { container } = renderPage(
      makeAutoscalingPage({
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
    await openAutoscalingTab(/云账号/)
    await userEvent.click(screen.getByRole('button', { name: '查看配置' }))
    expect(
      screen.getByText('wif:kiln-ctl@kiln-ci-prod.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif)'),
    ).toBeInTheDocument()
    expect(screen.queryByText('未设置')).not.toBeInTheDocument()

    await switchLocale('English')
    expect(screen.getByRole('button', { name: 'Hide details' })).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })

  it('展示云账号闲置盘/预算水位并支持在编辑表单中配置 max_idle_cache_disks', async () => {
    const { container } = renderPage(
      makeAutoscalingPage({
        Providers: [
          {
            ID: 1,
            Name: 'gcp-overflow',
            Kind: 'gcp',
            Enabled: true,
            MaxInstances: 5,
            MaxIdleCacheDisks: 0,
            IdleCacheDisks: 1,
            ProjectID: 'kiln-ci-prod',
            Network: 'default',
            Subnetwork: '',
            ClusterTag: 'kiln-ov',
            CredentialsHint: 'sa@prod',
            HasCredentials: true,
            LastError: '',
            LastCheckedAt: null,
          },
        ],
      }),
      '/settings/autoscaling',
    )
    await openAutoscalingTab(/云账号/)
    expect(screen.getByText('闲置盘 1 / 预算 0')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '编辑 / 轮换密钥' }))
    const editForm = screen.getByRole('form', { name: '编辑云账号 gcp-overflow' })
    const budgetInput = within(editForm).getByLabelText(/空闲缓存盘预算/)
    expect(budgetInput).toHaveValue(0)
    await userEvent.clear(budgetInput)
    await userEvent.type(budgetInput, '3')
    await userEvent.click(within(editForm).getByRole('button', { name: '保存' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(new URLSearchParams(posts[0]?.body).get('max_idle_cache_disks')).toBe('3')
    await userEvent.click(within(editForm).getByRole('button', { name: '取消' }))

    await switchLocale('English')
    expect(screen.getByText('Idle disks 1 / Budget 0')).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })
})
