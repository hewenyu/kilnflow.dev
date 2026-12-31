import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it } from 'vitest'
import fixture from '../../dev/fixtures/settings.json'
import empty from '../../dev/fixtures/settings.empty.json'
import { envelope, renderPage, withData } from '../test/render'

beforeEach(() => {
  window.sessionStorage.clear()
})

describe('设置 · 连接与发布凭据', () => {
  it('展示 3 格概览 KPI、需关注面板与按 GitHub 账号合并的卡片（无竞争绿色主按钮）', async () => {
    const { container } = renderPage(envelope(fixture), '/settings')
    expect(screen.getByRole('heading', { level: 1, name: '连接与发布凭据' })).toBeInTheDocument()

    // 视图内无绿色 primary 按钮
    expect(container.querySelectorAll('[data-variant="primary"]')).toHaveLength(0)

    const kpi = screen.getByRole('region', { name: '连接与发布凭据概览' })
    expect(within(kpi).getAllByText('1 / 3')).toHaveLength(2)
    expect(within(kpi).getByText('1 个已验证')).toBeInTheDocument()

    const attention = screen.getByRole('region', { name: /需要关注/ })
    expect(within(attention).getByText('还缺少：镜像命名空间、访问令牌。')).toBeInTheDocument()
    expect(within(attention).getByRole('link', { name: '补全配置' })).toHaveAttribute('href', '/settings/docker?account=acme-lab')
    expect(within(attention).getByRole('link', { name: '查看覆盖' })).toHaveAttribute(
      'href',
      '/settings/scope?account=acme&env=docker-release',
    )

    const acme = screen.getByRole('region', { name: 'acme' })
    expect(within(acme).getByText('已验证')).toBeInTheDocument()
    expect(within(acme).getByText('@acme')).toBeInTheDocument()
    expect(within(acme).getByText('https://registry.npmjs.org/')).toBeInTheDocument()
    expect(within(acme).getByRole('link', { name: '编辑连接（acme）' })).toHaveAttribute('href', '/settings/docker?account=acme')
    expect(within(acme).getByRole('link', { name: '编辑配置（acme）' })).toHaveAttribute('href', '/settings/npm?account=acme')

    // 行内 DisclosurePanel 展开后显示发布规则、覆盖与额外项
    const detailsBtns = within(acme).getAllByRole('button', { name: '展开详情' })
    expect(detailsBtns).toHaveLength(2)
    const firstDetail = detailsBtns[0]
    if (!firstDetail) throw new Error('应有展开详情按钮')
    await userEvent.click(firstDetail)
    expect(within(acme).getByText(/定义了自己的 environment/)).toHaveTextContent('acme/legacy-api')
    expect(within(acme).getByText(/还有 1 个其他变量或 secret/)).toBeInTheDocument()

    const lab = screen.getByRole('region', { name: 'acme-lab' })
    expect(within(lab).getByText('不完整')).toBeInTheDocument()
    expect(within(lab).getByText('还缺少：镜像命名空间、访问令牌。')).toBeInTheDocument()

    const sandbox = screen.getByRole('region', { name: 'acme-sandbox' })
    expect(within(sandbox).getByRole('link', { name: '配置 Docker Hub（acme-sandbox）' })).toBeInTheDocument()
    expect(within(sandbox).getByRole('link', { name: '配置 npm（acme-sandbox）' })).toBeInTheDocument()
  })

  it('支持按账号搜索与状态筛选（含点击 KPI 筛选需关注项）并保留在 sessionStorage', async () => {
    renderPage(envelope(fixture), '/settings')
    const kpi = screen.getByRole('region', { name: '连接与发布凭据概览' })
    await userEvent.click(within(kpi).getByRole('button', { name: /需关注/ }))

    expect(screen.getByRole('region', { name: 'acme' })).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'acme-lab' })).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: 'acme-sandbox' })).not.toBeInTheDocument()

    const search = screen.getByRole('textbox', { name: '按 GitHub 账号搜索' })
    await userEvent.type(search, 'none-match')
    expect(screen.getByText('没有匹配的账号')).toBeInTheDocument()
    expect(document.querySelectorAll('[data-variant="primary"]')).toHaveLength(0)

    const clearBtn = screen.getAllByRole('button', { name: '清空筛选' })[0]
    if (!clearBtn) throw new Error('应有清空筛选按钮')
    await userEvent.click(clearBtn)
    expect(screen.getByRole('region', { name: 'acme-sandbox' })).toBeInTheDocument()
  })

  it('账号超过 3 个且已有已配置账号时，自动折叠未配置凭据的账号', async () => {
    const baseDocker = fixture.Data.Docker[2]
    const baseNpm = fixture.Data.Npm[2]
    if (!baseDocker || !baseNpm) throw new Error('fixture 缺少未配置账号样例')
    const extraDocker = {
      ...baseDocker,
      Account: 'acme-extra',
      URL: '/settings/docker?account=acme-extra',
    }
    const extraNpm = {
      ...baseNpm,
      Account: 'acme-extra',
      URL: '/settings/npm?account=acme-extra',
    }
    const env = withData(envelope(fixture), {
      Docker: [...fixture.Data.Docker, extraDocker],
      Npm: [...fixture.Data.Npm, extraNpm],
    })
    renderPage(env, '/settings')

    expect(screen.getByRole('region', { name: 'acme' })).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: 'acme-sandbox' })).not.toBeInTheDocument()

    const toggle = screen.getByRole('button', { name: /未配置凭据的账号/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(toggle)
    expect(screen.getByRole('region', { name: 'acme-sandbox' })).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'acme-extra' })).toBeInTheDocument()
  })

  it('底部以单个紧凑“相关配置”卡片链接至弹性云算力与变量与密钥', () => {
    renderPage(envelope(fixture), '/settings')
    const related = screen.getByRole('region', { name: '相关配置' })
    expect(within(related).getByRole('link', { name: '管理弹性云算力' })).toHaveAttribute('href', '/settings/autoscaling')
    expect(within(related).getByRole('link', { name: '管理变量与密钥' })).toHaveAttribute('href', '/settings/variables')
  })

  it('没有账号时说明怎么让账号出现', () => {
    renderPage(envelope(empty), '/settings')
    expect(screen.getByText('还没有已安装 App 的账号')).toBeInTheDocument()
    const hint = screen.getByText(/确认 App 已安装/)
    expect(within(hint).getByRole('link', { name: '仓库' })).toHaveAttribute('href', '/settings/repos')
  })
})
