import { CheckCircleFillIcon } from '@primer/octicons-react'
import { BaseStyles } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { KpiDeck } from './KpiDeck'

function wrap(ui: React.ReactElement) {
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>{ui}</BaseStyles>
    </ThemeProvider>,
  )
}

describe('KpiDeck', () => {
  it('items 为空时不渲染内容', () => {
    wrap(
      <div data-testid="slot">
        <KpiDeck items={[]} label="指标" />
      </div>,
    )
    expect(screen.getByTestId('slot')).toBeEmptyDOMElement()
  })

  it('支持只读卡、带 aria-pressed 的按钮卡和链接卡', async () => {
    const onFilter = vi.fn()
    wrap(
      <KpiDeck
        label="运行指标"
        items={[
          {
            key: 'online',
            label: '在线 Runner',
            value: '3 / 4',
            tone: 'ok',
            icon: <CheckCircleFillIcon size={16} aria-hidden />,
            sub: '接单中',
          },
          {
            key: 'failed',
            label: '失败任务',
            value: 2,
            tone: 'danger',
            active: true,
            onClick: onFilter,
            progress: <span data-testid="kpi-progress" />,
          },
          {
            key: 'queue',
            label: '合并队列',
            value: 5,
            tone: 'accent',
            href: '/merge-queue',
          },
        ]}
      />,
    )

    expect(screen.getByRole('region', { name: '运行指标' })).toBeInTheDocument()
    expect(screen.getByText('3 / 4')).toBeInTheDocument()
    expect(screen.getByText('接单中')).toBeInTheDocument()
    expect(screen.getByTestId('kpi-progress')).toBeInTheDocument()

    const btn = screen.getByRole('button', { name: /失败任务/ })
    expect(btn).toHaveAttribute('aria-pressed', 'true')
    await userEvent.click(btn)
    expect(onFilter).toHaveBeenCalledTimes(1)

    const link = screen.getByRole('link', { name: /合并队列/ })
    expect(link).toHaveAttribute('href', '/merge-queue')
  })
})
