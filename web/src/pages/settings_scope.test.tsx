import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_scope.json'
import account from '../../dev/fixtures/settings_scope.account.json'
import docker from '../../dev/fixtures/settings_scope.docker.json'
import empty from '../../dev/fixtures/settings_scope.empty.json'
import repo from '../../dev/fixtures/settings_scope.repo.json'
import { envelope, renderPage, withData } from '../test/render'
import { hidden, stubSubmit } from './settings/testing'

beforeEach(() => {
  window.sessionStorage.clear()
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('作用域配置页', () => {
  it('environment：保护规则芯片与弹窗、表达式复制、secret 版本徽标与删除 environment', async () => {
    const { container } = renderPage(envelope(fixture), '/settings/scope?account=acme&env=release')
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('环境/acme/release')
    expect(screen.getByText('账号级 environment（账号下的所有仓库共用）')).toBeInTheDocument()
    expect(screen.getByText('2 个变量 · 2 个 secret')).toBeInTheDocument()
    expect(screen.getByText('被仓库级 environment 整体覆盖')).toBeInTheDocument()
    expect(container.textContent).toMatch(/会整体覆盖这里的配置：acme\/legacy-api/)

    const rules = screen.getByRole('region', { name: '保护规则' })
    expect(within(rules).getByText('acme/kiln')).toBeInTheDocument()
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

    // 打开编辑保护规则弹窗，取消仅关闭弹窗不触发跳转
    await userEvent.click(within(rules).getByRole('button', { name: '编辑保护规则' }))
    const dialog = screen.getByRole('dialog')
    expect(within(dialog).getByRole('heading', { level: 2, name: '编辑保护规则' })).toBeInTheDocument()
    expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    await userEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

    // 表达式复制与值复制按钮、secret 版本号
    expect(screen.getByRole('button', { name: '复制表达式 ${{ vars.NPM_REGISTRY }}' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '复制 NPM_REGISTRY 的值' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '复制表达式 ${{ secrets.NPM_TOKEN }}' })).toBeInTheDocument()
    expect(screen.getByText('v2')).toBeInTheDocument()

    expect(screen.getByRole('link', { name: '编辑变量 NPM_REGISTRY' })).toHaveAttribute(
      'href',
      '/settings/variables/edit?account=acme&env=release&name=NPM_REGISTRY',
    )
    expect(screen.getByRole('link', { name: '新建 secret' })).toHaveAttribute('href', '/settings/secrets/new?account=acme&env=release')
    expect(screen.getByRole('link', { name: '替换 secret NPM_TOKEN' })).toBeInTheDocument()
    expect(container.querySelectorAll('input[type="password"]')).toHaveLength(0)

    expect(screen.getByRole('heading', { name: '删除 environment release' })).toBeInTheDocument()
    expect(screen.getByText(/同时删除其中的 2 个变量和 2 个 secret/)).toBeInTheDocument()
  })

  it('保护规则保存失败时自动打开弹窗（仅保留一个 h1），字段标记无效，回传作用域', () => {
    renderPage(envelope(docker), '/settings/scope?account=acme&env=docker-release')
    expect(screen.getByText(/这是 Docker Hub 连接使用的 environment/)).toBeInTheDocument()
    expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    const dialog = screen.getByRole('dialog')
    const form = within(dialog).getByRole('form', { name: '编辑保护规则' })
    expect(within(form).getByText('没有保存。')).toBeInTheDocument()
    expect(within(form).getByRole('textbox', { name: '允许发布到的仓库' })).toHaveAttribute('aria-invalid', 'true')
    expect(hidden(form, 'account')).toBe('acme')
    expect(hidden(form, 'env')).toBe('docker-release')
    expect(hidden(form, 'name')).toBe('docker-release')
  })

  it('变量与 secret 总数达到 6 项时显示自适应筛选栏，支持搜索与长值展开', async () => {
    const longVal = 'line-1\nline-2\nhttps://example.com/very/long/deployment/configuration/value'
    const env = withData(envelope(fixture), {
      Vars: [
        { Name: 'A_VAR', Value: '1' },
        { Name: 'B_VAR', Value: '2' },
        { Name: 'C_VAR', Value: '3' },
        { Name: 'MULTILINE_CFG', Value: longVal },
      ],
      Secrets: [
        { Name: 'SEC_1', UpdatedBy: 'octocat', UpdatedAt: '2026-10-28T16:02:00+08:00', Version: 1 },
        { Name: 'SEC_2', UpdatedBy: 'octocat', UpdatedAt: '2026-10-28T16:02:00+08:00', Version: 3 },
      ],
    })
    renderPage(env, '/settings/scope?account=acme&env=release')

    const toolbar = screen.getByRole('region', { name: '筛选工具栏' })
    const expandBtn = screen.getByRole('button', { name: '展开' })
    expect(expandBtn).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(expandBtn)
    expect(screen.getByRole('button', { name: '收起' })).toHaveAttribute('aria-expanded', 'true')

    await userEvent.type(within(toolbar).getByRole('textbox', { name: '按名称或变量值搜索' }), 'SEC_2')
    expect(screen.getByText('SEC_2')).toBeInTheDocument()
    expect(screen.queryByText('SEC_1')).not.toBeInTheDocument()

    await userEvent.click(within(toolbar).getByRole('button', { name: '清空筛选' }))
    expect(screen.getByText('SEC_1')).toBeInTheDocument()
  })

  it('仓库级：没有保护规则和删除 environment，列表为空时有说明', () => {
    renderPage(envelope(empty), '/settings/scope?repo=acme%2Fkiln-site')
    expect(screen.queryByRole('region', { name: '保护规则' })).not.toBeInTheDocument()
    expect(screen.queryByText(/删除 environment/)).not.toBeInTheDocument()
    expect(screen.getByText('没有变量')).toBeInTheDocument()
    expect(screen.getByText('没有 secret')).toBeInTheDocument()
  })

  it('删除变量要先确认，确认后提交作用域和名称', async () => {
    const calls = stubSubmit('/settings/scope?repo=acme%2Fkilnflow.dev')
    renderPage(envelope(repo), '/settings/scope?repo=acme%2Fkilnflow.dev')
    await userEvent.click(screen.getByRole('button', { name: '删除变量 GO_VERSION' }))
    const dialog = await screen.findByRole('alertdialog')
    await userEvent.click(within(dialog).getByRole('button', { name: '删除变量' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/settings/variables/delete')
    expect(post?.body.get('repo')).toBe('acme/kilnflow.dev')
    expect(post?.body.get('name')).toBe('GO_VERSION')
  })

  it('账号级也不显示 npm 配置（npm 在“连接与发布凭据”中，与 Docker Hub 平级）', () => {
    renderPage(envelope(account), '/settings/scope?account=acme')
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('acme')
    expect(screen.queryByRole('region', { name: 'npm' })).not.toBeInTheDocument()
    expect(screen.queryByRole('form', { name: 'npm 配置' })).not.toBeInTheDocument()
    expect(screen.queryByText(/kiln npm set/)).not.toBeInTheDocument()
  })
})
