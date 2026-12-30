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

describe('弹性云算力 · 实例与缓存盘、成本与用量', () => {
  it('实例列表仅对 booting 和 online 提供终止按钮，本地化展示 queue_empty_idle 并支持筛选', async () => {
    const { container } = renderPage(
      makeAutoscalingPage({
        Instances: [
          {
            ID: 201,
            Name: 'inst-creating',
            ProviderName: 'gcp-main',
            ProviderKind: 'gcp',
            TemplateName: 'linux-spot-4c',
            Zone: '',
            CacheDiskName: '',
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
            CacheDiskName: '',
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
            CacheDiskName: '',
            State: 'draining',
            Spot: true,
            TriggerReason: 'overflow',
            TerminationReason: 'queue_empty_idle',
            JobsExecuted: 1,
            CreatedAt: '2026-11-05T04:40:00Z',
            BootedAt: '2026-11-05T04:41:00Z',
            LastError: '',
          },
        ],
      }),
      '/settings/autoscaling',
    )

    await openAutoscalingTab(/实例与缓存盘/)
    const rowOf = (name: string) => {
      const row = screen.getByText(name).closest('tr')
      if (!row) throw new Error(`missing row ${name}`)
      return row
    }

    expect(within(rowOf('inst-creating')).queryByRole('button', { name: '终止' })).not.toBeInTheDocument()
    expect(within(rowOf('inst-booting')).getByRole('button', { name: '终止' })).toBeInTheDocument()
    expect(within(rowOf('inst-draining')).queryByRole('button', { name: '终止' })).not.toBeInTheDocument()
    expect(within(rowOf('inst-draining')).getByText('空队列快速空闲回收')).toBeInTheDocument()

    // 确认终止 booting 实例
    await userEvent.click(within(rowOf('inst-booting')).getByRole('button', { name: '终止' }))
    const dialog = await screen.findByRole('alertdialog')
    await userEvent.click(within(dialog).getByRole('button', { name: '确认终止 inst-booting' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]?.url).toBe('/settings/autoscaling/instances/202/terminate')

    // 状态筛选
    await userEvent.selectOptions(screen.getByRole('combobox', { name: '按状态筛选' }), 'draining')
    expect(screen.getByText('inst-draining')).toBeInTheDocument()
    expect(screen.queryByText('inst-creating')).not.toBeInTheDocument()

    await switchLocale('English')
    expect(screen.getByText('Queue-empty fast idle reclaim')).toBeInTheDocument()
    expect(chineseLeft(container)).toEqual([])
  })

  it('持久化缓存盘子标签渲染全部 6 种状态、冷却与失败信息，仅对 idle 盘提供删除确认', async () => {
    const future = new Date(Date.now() + 10 * 60 * 1000).toISOString()
    renderPage(
      makeAutoscalingPage({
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

    await openAutoscalingTab(/实例与缓存盘/)
    await userEvent.click(screen.getByRole('button', { name: /持久化缓存盘/ }))

    const diskRow = (name: string) => {
      const row = screen.getByText(name).closest('tr')
      if (!row) throw new Error(`missing row ${name}`)
      return row
    }

    expect(within(diskRow('disk-creating')).getByText('创建中')).toBeInTheDocument()
    expect(within(diskRow('disk-creating')).getByText('需先终止实例')).toBeInTheDocument()
    expect(within(diskRow('disk-creating')).queryByRole('button', { name: '删除' })).not.toBeInTheDocument()

    expect(within(diskRow('disk-attached')).getByText('已挂载')).toBeInTheDocument()
    expect(within(diskRow('disk-attached')).getByText('inst-2')).toBeInTheDocument()
    expect(within(diskRow('disk-attached')).getByText('需先终止实例')).toBeInTheDocument()

    expect(within(diskRow('disk-deleting')).getByText('销毁中')).toBeInTheDocument()
    expect(within(diskRow('disk-deleted')).getByText('已删除')).toBeInTheDocument()
    expect(within(diskRow('disk-failed')).getByText('失败')).toBeInTheDocument()
    expect(within(diskRow('disk-failed')).getByText('quota exceeded')).toBeInTheDocument()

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

  it('成本与用量支持月份切换、按模板/按云账号视图切换、4 项堆叠图与行展开明细', async () => {
    const { container } = renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    await openAutoscalingTab(/成本与用量/)

    // 默认当前月 2026-11：总计 $2.50，6 列表格
    const monthSelect = screen.getByRole('combobox', { name: '选择统计月份' })
    expect(monthSelect).toHaveValue('2026-11')
    expect(screen.getByText('$2.50')).toBeInTheDocument()
    expect(screen.getAllByRole('columnheader')).toHaveLength(6)

    // 展开行显示 4 项拆项费用与失败/抢占明细
    await userEvent.click(screen.getByRole('button', { name: /gcp-arm-2c/ }))
    expect(screen.getByRole('img', { name: '算力 $1.00 · 授权 $0.20 · 磁盘 $0.20 · IP $0.10' })).toBeInTheDocument()

    // 切换按云账号汇总
    await userEvent.click(screen.getByRole('button', { name: '按云账号汇总' }))
    expect(screen.getByRole('button', { name: 'gcp-prod' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'aws-build' })).toBeInTheDocument()

    // 切换全部月份：合并 2026-11 + 2026-10 ($5.50)
    await userEvent.selectOptions(monthSelect, '__all__')
    expect(screen.getByText('$5.50')).toBeInTheDocument()

    await switchLocale('English')
    expect(screen.getByRole('button', { name: 'By provider' })).toHaveAttribute('aria-pressed', 'true')
    expect(chineseLeft(container)).toEqual([])
  })

  it('切换多云范围时自动复位失效的实例模板筛选，且月度用量为空时月份选择器回退到全部月份', async () => {
    const first = renderPage(makeMultiCloudPage(), '/settings/autoscaling')
    await openAutoscalingTab(/实例与缓存盘/)
    const tplSelect = screen.getByRole('combobox', { name: '按模板筛选' })
    await userEvent.selectOptions(tplSelect, 'gcp-arm-2c')
    expect(screen.getByText('kiln-gcp-101')).toBeInTheDocument()
    expect(screen.queryByText('kiln-aws-201')).not.toBeInTheDocument()

    await userEvent.click(within(screen.getByRole('group', { name: '按云厂商筛选' })).getByRole('button', { name: /AWS/ }))
    expect(tplSelect).toHaveValue('')
    expect(screen.getByText('kiln-aws-201')).toBeInTheDocument()
    first.unmount()

    window.sessionStorage.clear()
    renderPage(makeAutoscalingPage({ MonthlyUsage: [] }), '/settings/autoscaling')
    await openAutoscalingTab(/成本与用量/)
    expect(screen.getByRole('combobox', { name: '选择统计月份' })).toHaveValue('__all__')
    expect(screen.getByText('还没有月度用量记录。')).toBeInTheDocument()
  })
})
