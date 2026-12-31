import { BaseStyles } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { LocaleProvider, storageKey } from '../i18n/locale'
import { sectionLabel, SettingsLayout } from './SettingsLayout'

function renderLayout(section: string, locale: 'zh-CN' | 'en' = 'zh-CN') {
  window.localStorage.setItem(storageKey, locale)
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>
        <LocaleProvider>
          <SettingsLayout section={section}>
            <div>正文</div>
          </SettingsLayout>
        </LocaleProvider>
      </BaseStyles>
    </ThemeProvider>,
  )
}

describe('SettingsLayout', () => {
  it('按 3 个语义分组组织 10 个设置分区且路由保持不变', () => {
    renderLayout('autoscaling')
    const nav = screen.getByRole('navigation', { name: '设置分区' })

    expect(within(nav).getByText('配置与集成')).toBeInTheDocument()
    expect(within(nav).getByText('算力与运维')).toBeInTheDocument()
    expect(within(nav).getByText('身份与审计')).toBeInTheDocument()

    const links = within(nav).getAllByRole('link')
    expect(links.map((a) => [a.textContent, a.getAttribute('href')])).toEqual([
      ['连接与发布凭据', '/settings'],
      ['变量与密钥', '/settings/variables'],
      ['环境', '/settings/environments'],
      ['仓库', '/settings/repos'],
      ['弹性云算力', '/settings/autoscaling'],
      ['Runner 升级', '/settings/runner-upgrade'],
      ['运维', '/settings/ops'],
      ['登录与身份', '/settings/account'],
      ['成员', '/settings/members'],
      ['活动', '/settings/activity'],
    ])

    expect(within(nav).getByRole('link', { name: '弹性云算力' })).toHaveAttribute('aria-current', 'page')
  })

  it('窄屏菜单也展示 3 个分组并支持英文文案', async () => {
    renderLayout('ops', 'en')
    await userEvent.click(screen.getByRole('button', { name: 'Settings: Operations' }))
    const menu = await screen.findByRole('menu')
    expect(within(menu).getByRole('group', { name: 'Configuration & integrations' })).toBeInTheDocument()
    expect(within(menu).getByRole('group', { name: 'Compute & operations' })).toBeInTheDocument()
    expect(within(menu).getByRole('group', { name: 'Identity & audit' })).toBeInTheDocument()
  })

  it('sectionLabel 返回已知分区的键，未知分区返回 null', () => {
    expect(sectionLabel('conn')).toBe('settingsNav.conn')
    expect(sectionLabel('autoscaling')).toBe('settingsNav.autoscaling')
    expect(sectionLabel('activity')).toBe('settingsNav.activity')
    expect(sectionLabel('unknown')).toBeNull()
  })
})
