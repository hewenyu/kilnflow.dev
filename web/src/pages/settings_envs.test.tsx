import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/settings_envs.json'
import empty from '../../dev/fixtures/settings_envs.empty.json'
import { envelope, renderPage } from '../test/render'

beforeEach(() => {
  window.sessionStorage.clear()
})

describe('设置 · 环境', () => {
  it('展示 3 格概览 KPI、按账号分组、结构化保护规则芯片、计数与覆盖关系', () => {
    const { container } = renderPage(envelope(fixture), '/settings/environments')

    const kpi = screen.getByRole('region', { name: '环境概览' })
    expect(within(kpi).getByText('3 / 4')).toBeInTheDocument()
    expect(within(kpi).getByText('1 个未限制 ref')).toBeInTheDocument()

    expect(screen.getByRole('link', { name: 'release' })).toHaveAttribute('href', '/settings/scope?account=acme&env=release')
    expect(screen.getByRole('link', { name: '配置 acme / release' })).toHaveAttribute('href', '/settings/scope?account=acme&env=release')
    expect(screen.getByText('Docker Hub')).toBeInTheDocument()
    expect(screen.getByText('2 个变量 · 2 个 secret')).toBeInTheDocument()
    expect(container.textContent).toContain('可发布到 acme/kiln')
    expect(screen.getAllByText(/在 acme\/legacy-api 中被同名仓库级 environment 整体覆盖/)).toHaveLength(2)
    expect(screen.getByText('整体覆盖账号级同名 environment（不继承其变量和 secret）')).toBeInTheDocument()
    expect(screen.getByText('不限制 ref')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '新建 environment' })).toHaveAttribute('href', '/settings/environments/new')
  })

  it('支持作用域、账号、仅看同名覆盖、搜索筛选与分组切换', async () => {
    renderPage(envelope(fixture), '/settings/environments')
    const toolbar = screen.getByRole('region', { name: '筛选工具栏' })

    // 点击“仅看同名覆盖”隐藏无覆盖的 staging
    await userEvent.click(within(toolbar).getByRole('button', { name: '仅看同名覆盖' }))
    expect(screen.queryByRole('link', { name: 'staging' })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'release' })).toBeInTheDocument()

    // 切到列表模式
    await userEvent.click(within(toolbar).getByRole('button', { name: '列表' }))
    expect(screen.queryByRole('button', { name: /acme/ })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'release' })).toBeInTheDocument()

    // 按账号下拉筛选为 acme-lab（叠加仅看覆盖无匹配）且整页仍仅 1 个绿色主按钮
    await userEvent.selectOptions(within(toolbar).getByRole('combobox', { name: '按账号筛选' }), 'acme-lab')
    expect(screen.getByText('没有匹配的 environment')).toBeInTheDocument()
    expect(document.querySelectorAll('[data-variant="primary"]')).toHaveLength(1)

    const clearBtn = screen.getAllByRole('button', { name: '清空筛选' })[0]
    if (!clearBtn) throw new Error('应有清空筛选按钮')
    await userEvent.click(clearBtn)
    expect(screen.getByRole('link', { name: 'staging' })).toBeInTheDocument()
  })

  it('没有 environment 时引导新建，且页头与空态不重复渲染绿色主按钮', () => {
    const { container } = renderPage(envelope(empty), '/settings/environments')
    expect(screen.getByText('没有 environment')).toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: '新建 environment' })).toHaveLength(1)
    expect(container.querySelectorAll('[data-variant="primary"]')).toHaveLength(1)
  })
})
