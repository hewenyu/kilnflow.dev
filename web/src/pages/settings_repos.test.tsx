import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_repos.json'
import empty from '../../dev/fixtures/settings_repos.empty.json'
import pick from '../../dev/fixtures/settings_repos.pick.json'
import { envelope, renderPage, tFor, withData } from '../test/render'
import { hidden, stubSubmit } from './settings/testing'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('设置 · 仓库', () => {
  it('仓库的可见性按语言显示', () => {
    const { unmount } = renderPage(envelope(fixture), '/settings/repos')
    const row = (repoLeaf: string): HTMLElement => {
      const el = screen.getByText(repoLeaf).closest('div')?.parentElement
      if (!el) throw new Error(`找不到 ${repoLeaf} 所在的行`)
      return el
    }
    expect(within(row('kilnflow.dev')).getByText('私有')).toBeInTheDocument()
    expect(within(row('kiln')).getByText('公开')).toBeInTheDocument()
    unmount()
    renderPage(envelope(fixture), '/settings/repos', { locale: 'en' })
    expect(within(row('kilnflow.dev')).getByText('Private')).toBeInTheDocument()
    expect(within(row('kiln')).getByText('Public')).toBeInTheDocument()
  })

  it('统计、单行同步状态、状态筛选、更多操作菜单确认补对账与分页', async () => {
    const calls = stubSubmit('/settings/repos')
    renderPage(envelope(fixture), '/settings/repos')
    expect(screen.getByText('共 112 个仓库，第 1 / 3 页')).toBeInTheDocument()
    expect(screen.getByText(/2 个 installation、11 个启用中的仓库/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '刷新仓库' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'acme/kiln 的变量与密钥' })).toHaveAttribute('href', '/settings/scope?repo=acme%2Fkiln')

    // 状态筛选胶囊链接
    const filterGroup = screen.getByRole('group', { name: '按仓库状态筛选' })
    expect(within(filterGroup).getByRole('link', { name: '启用中' })).toHaveAttribute('href', '/settings/repos?active=active')
    expect(within(filterGroup).getByRole('link', { name: '已停用' })).toHaveAttribute('href', '/settings/repos?active=inactive')

    // 停用仓库不提供操作菜单
    expect(screen.getByText('已停用的仓库不能配置')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'acme/legacy-api 的更多操作' })).not.toBeInTheDocument()

    // 更多操作菜单包含“运行记录”链接与带确认弹窗的“补对账”
    await userEvent.click(screen.getByRole('button', { name: 'acme/kiln 的更多操作' }))
    expect(await screen.findByRole('menuitem', { name: '运行记录' })).toHaveAttribute('href', '/runs?repo=acme%2Fkiln')
    await userEvent.click(screen.getByRole('menuitem', { name: '补对账' }))

    const dialog = await screen.findByRole('alertdialog')
    expect(within(dialog).getByText(/首次补对账仅记录基线/)).toBeInTheDocument()
    expect(calls).toHaveLength(0)
    await userEvent.click(within(dialog).getByRole('button', { name: '补对账' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/settings/repos/reconcile')
    expect(post?.body.get('repo')).toBe('acme/kiln')

    const pager = screen.getByRole('navigation', { name: '分页' })
    expect(within(pager).getByRole('link', { name: '下一页' })).toHaveAttribute('href', '/settings/repos?page=2')
    expect(within(pager).queryByRole('link', { name: '上一页' })).not.toBeInTheDocument()
  })

  it('还没有手动刷新过', () => {
    renderPage(withData(envelope(fixture), { Sync: null }), '/settings/repos')
    expect(screen.getByText(/还没有手动刷新过/)).toBeInTheDocument()
  })

  it('刷新失败时以顶部告警显性展示原因，空列表使用 EmptyState', () => {
    renderPage(envelope(empty), '/settings/repos')
    expect(screen.getByText('最近一次刷新仓库失败')).toBeInTheDocument()
    expect(screen.getByText(/失败：GitHub 返回 401：App 的私钥不对/)).toBeInTheDocument()
    expect(screen.getByText(/还没有仓库。仓库在第一次收到它的事件/)).toBeInTheDocument()
  })

  it('选择器模式：没有刷新按钮和状态筛选，只能选启用中的仓库，搜索保留 pick', () => {
    renderPage(envelope(pick), '/settings/repos?pick=env&q=acme')
    expect(screen.queryByRole('button', { name: '刷新仓库' })).not.toBeInTheDocument()
    expect(screen.queryByRole('group', { name: '按仓库状态筛选' })).not.toBeInTheDocument()
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('选择仓库')
    expect(screen.getByText('与“acme”匹配的 4 个仓库')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '选择 acme/kiln' })).toHaveAttribute('href', '/settings/environments/new?repo=acme%2Fkiln')
    expect(screen.queryByRole('link', { name: '选择 acme/legacy-api' })).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: /的变量与密钥$/ })).not.toBeInTheDocument()
    const search = screen.getByRole('form', { name: '搜索仓库' })
    expect(hidden(search, 'pick')).toBe('env')
    expect(screen.getByRole('link', { name: '清除' })).toHaveAttribute('href', '/settings/repos?pick=env')
  })

  it('补对账被限流：时间按语言格式化为本地时间，不显示 Unix 秒', () => {
    const at = 1_795_000_000
    const flash = { id: 'settingsRepos.reconcileRateLimited', params: { repo: 'acme/kiln', at } }
    for (const locale of ['zh-CN', 'en'] as const) {
      const { unmount } = renderPage(envelope(fixture, { Flash: flash }), '/settings/repos', { locale })
      const text = tFor(locale)('settingsRepos.reconcileRateLimited', { repo: 'acme/kiln', at })
      expect(screen.getByText(text)).toBeInTheDocument()
      expect(text).not.toContain(String(at))
      expect(text).toContain('acme/kiln')
      unmount()
    }
  })

  it('英文界面：统计、复数和操作的无障碍名称', () => {
    const en = tFor('en')
    renderPage(envelope(fixture), '/settings/repos', { locale: 'en' })
    expect(screen.getByText(/^112 repositories/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: en('repos.varsLabel', { repo: 'acme/kiln' }) })).toHaveAttribute('href', '/settings/scope?repo=acme%2Fkiln')
    expect(screen.getByText(en('settingsRepos.synced', { installations: 2, repos: 11 }))).toBeInTheDocument()
  })
})
