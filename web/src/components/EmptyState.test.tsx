import { PlusIcon, SearchIcon } from '@primer/octicons-react'
import { BaseStyles } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { EmptyState } from './EmptyState'

function wrap(ui: React.ReactElement) {
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>{ui}</BaseStyles>
    </ThemeProvider>,
  )
}

describe('EmptyState', () => {
  it('支持原有链接式 action 和 secondary', () => {
    wrap(
      <EmptyState
        icon={SearchIcon}
        title="没有结果"
        action={{ label: '新建环境', href: '/settings/environments/new' }}
        secondary={{ label: '清空筛选', href: '/runs' }}
      >
        调整筛选后再试。
      </EmptyState>,
    )

    expect(screen.getByRole('link', { name: '新建环境' })).toHaveAttribute('href', '/settings/environments/new')
    expect(screen.getByRole('link', { name: '清空筛选' })).toHaveAttribute('href', '/runs')
  })

  it('支持按钮式 action 和 secondary（含 icon、disabled、variant）', async () => {
    const onPrimary = vi.fn()
    const onSecondary = vi.fn()
    wrap(
      <EmptyState
        icon={SearchIcon}
        title="没有匹配项"
        action={{ label: '新增模板', onClick: onPrimary, icon: PlusIcon, variant: 'primary' }}
        secondary={{ label: '清空筛选', onClick: onSecondary, variant: 'default' }}
      />,
    )

    await userEvent.click(screen.getByRole('button', { name: '新增模板' }))
    expect(onPrimary).toHaveBeenCalledTimes(1)

    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    expect(onSecondary).toHaveBeenCalledTimes(1)
  })

  it('按钮式 action 支持 disabled 状态', () => {
    const onPrimary = vi.fn()
    wrap(<EmptyState title="尚未配置" action={{ label: '新增', onClick: onPrimary, disabled: true }} />)
    expect(screen.getByRole('button', { name: '新增' })).toBeDisabled()
  })
})
