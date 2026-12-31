import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/settings_vars.json'
import { envelope, renderPage, withData } from '../test/render'

beforeEach(() => {
  window.sessionStorage.clear()
})

describe('设置 · 变量与密钥', () => {
  it('按账号级、仓库级、environment 级统一展示计数与管理入口（含真实 env 计数）', () => {
    renderPage(envelope(fixture), '/settings/variables')
    const kpi = screen.getByRole('region', { name: '变量与密钥概览' })
    expect(within(kpi).getByText('5 个变量 · 4 个 secret')).toBeInTheDocument()

    const acc = screen.getByRole('region', { name: '账号级' })
    expect(within(acc).getByRole('link', { name: '管理 acme 的账号级变量与 secret' })).toHaveAttribute('href', '/settings/scope?account=acme')
    expect(within(acc).getByText('3 个变量 · 2 个 secret')).toBeInTheDocument()

    const repo = screen.getByRole('region', { name: '仓库级' })
    expect(within(repo).getByRole('link', { name: 'acme/kilnflow.dev' })).toHaveAttribute('href', '/settings/scope?repo=acme%2Fkilnflow.dev')
    expect(within(repo).getByRole('link', { name: '查找未配置仓库…' })).toHaveAttribute('href', '/settings/repos')

    const envs = screen.getByRole('region', { name: 'environment 级' })
    expect(within(envs).getByText('2 个变量 · 1 个 secret')).toBeInTheDocument()
    expect(within(envs).getByRole('link', { name: '管理 acme / docker-release 的 environment 级变量与 secret' })).toHaveAttribute(
      'href',
      '/settings/scope?account=acme&env=docker-release',
    )
    expect(within(envs).getByText(/Docker Hub 连接，建议在/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '新建 environment' })).toHaveAttribute('href', '/settings/environments/new')
  })

  it('支持即时站内搜索和范围切换；本地无匹配时提供跳转仓库列表的次要入口', async () => {
    renderPage(envelope(fixture), '/settings/variables')
    const toolbar = screen.getByRole('region', { name: '筛选工具栏' })

    await userEvent.click(within(toolbar).getByRole('button', { name: /environment 级/ }))
    expect(screen.queryByRole('region', { name: '账号级' })).not.toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'environment 级' })).toBeInTheDocument()

    const search = within(toolbar).getByRole('textbox', { name: '搜索已加载的账号、仓库或 environment' })
    await userEvent.type(search, 'brand-new-repo')
    expect(screen.getByText('未找到包含“brand-new-repo”的作用域')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '在仓库列表中查找“brand-new-repo”' })).toHaveAttribute(
      'href',
      '/settings/repos?q=brand-new-repo',
    )

    const clearBtn = screen.getAllByRole('button', { name: '清空筛选' })[0]
    if (!clearBtn) throw new Error('应有清空筛选按钮')
    await userEvent.click(clearBtn)
    expect(screen.getByRole('region', { name: '账号级' })).toBeInTheDocument()
  })

  it('空列表有说明且不显示无意义筛选栏', () => {
    renderPage(withData(envelope(fixture), { Accounts: null, Repos: null, Envs: null }), '/settings/variables')
    expect(screen.queryByRole('region', { name: '筛选工具栏' })).not.toBeInTheDocument()
    expect(screen.getByText('没有已安装的账号')).toBeInTheDocument()
    expect(screen.getByText(/还没有仓库级变量或 secret/)).toBeInTheDocument()
    expect(screen.getByText('没有 environment')).toBeInTheDocument()
  })
})
