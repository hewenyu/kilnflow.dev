import { PulseIcon, ServerIcon, StackIcon } from '@primer/octicons-react'
import { BaseStyles, Button } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, it } from 'vitest'
import { SubTabs } from './SubTabs'

type Tab = 'active' | 'history' | 'tags'

function Harness() {
  const [active, setActive] = useState<Tab>('active')
  return (
    <SubTabs
      label="合并队列视图"
      idPrefix="mq"
      active={active}
      onChange={setActive}
      trailing={<Button size="small">加入 PR</Button>}
      tabs={[
        { id: 'active', label: '排队中', icon: PulseIcon, count: 3 },
        { id: 'history', label: '历史', icon: ServerIcon, alertTone: 'attention' },
        { id: 'tags', label: '自动打 tag', icon: StackIcon, alertTone: 'danger' },
      ]}
    />
  )
}

describe('SubTabs', () => {
  it('渲染 tablist、计数徽标、异常状态点和右侧操作，并支持方向键/Home/End 导航', async () => {
    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <Harness />
        </BaseStyles>
      </ThemeProvider>,
    )

    const tablist = screen.getByRole('tablist', { name: '合并队列视图' })
    expect(tablist).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '加入 PR' })).toBeInTheDocument()

    const activeTab = screen.getByRole('tab', { name: /排队中/ })
    const historyTab = screen.getByRole('tab', { name: /历史/ })
    const tagsTab = screen.getByRole('tab', { name: /自动打 tag/ })

    expect(activeTab).toHaveAttribute('aria-selected', 'true')
    expect(activeTab).toHaveAttribute('tabindex', '0')
    expect(historyTab).toHaveAttribute('tabindex', '-1')
    expect(screen.getAllByRole('img', { name: '包含需关注项' })).toHaveLength(2)

    activeTab.focus()
    await userEvent.keyboard('{ArrowRight}')
    expect(historyTab).toHaveAttribute('aria-selected', 'true')
    expect(historyTab).toHaveFocus()

    await userEvent.keyboard('{End}')
    expect(tagsTab).toHaveAttribute('aria-selected', 'true')
    expect(tagsTab).toHaveFocus()

    await userEvent.keyboard('{ArrowRight}')
    expect(activeTab).toHaveAttribute('aria-selected', 'true')
    expect(activeTab).toHaveFocus()

    await userEvent.keyboard('{ArrowLeft}')
    expect(tagsTab).toHaveAttribute('aria-selected', 'true')

    await userEvent.keyboard('{Home}')
    expect(activeTab).toHaveAttribute('aria-selected', 'true')
    expect(activeTab).toHaveFocus()
  })

  it('active 未命中任何可见标签时，首项保持 tabIndex=0 以确保键盘可达', () => {
    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <SubTabs
            label="视图"
            active="missing"
            onChange={() => undefined}
            tabs={[
              { id: 'first', label: '第一项' },
              { id: 'second', label: '第二项' },
            ]}
          />
        </BaseStyles>
      </ThemeProvider>,
    )

    expect(screen.getByRole('tab', { name: '第一项' })).toHaveAttribute('tabindex', '0')
    expect(screen.getByRole('tab', { name: '第二项' })).toHaveAttribute('tabindex', '-1')
  })
})
