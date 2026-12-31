import { BaseStyles, Button } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { AttentionBox } from './AttentionBox'

function wrap(ui: React.ReactElement) {
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>{ui}</BaseStyles>
    </ThemeProvider>,
  )
}

describe('AttentionBox', () => {
  it('items 为空时返回 null', () => {
    wrap(
      <div data-testid="slot">
        <AttentionBox title="需要关注" items={[]} />
      </div>,
    )
    expect(screen.getByTestId('slot')).toBeEmptyDOMElement()
  })

  it('渲染异常项、严重度标签、说明、操作按钮和底部说明', async () => {
    const onRetry = vi.fn()
    wrap(
      <AttentionBox
        title="需要关注"
        count={5}
        tone="danger"
        items={[
          {
            key: 'a',
            severity: 'danger',
            badge: '死信',
            title: 'outbox #42',
            detail: 'GitHub API 502',
            action: (
              <Button size="small" onClick={onRetry}>
                重试
              </Button>
            ),
          },
          {
            key: 'b',
            severity: 'attention',
            badge: '离线',
            title: 'mac-mini',
            detail: '心跳超时 5 分钟',
          },
        ]}
        footer="仅显示前 2 条"
      />,
    )

    expect(screen.getByRole('region', { name: /需要关注/ })).toBeInTheDocument()
    expect(screen.getByText('5')).toBeInTheDocument()
    expect(screen.getByText('死信')).toBeInTheDocument()
    expect(screen.getByText('outbox #42')).toBeInTheDocument()
    expect(screen.getByText('GitHub API 502')).toBeInTheDocument()
    expect(screen.getByText('mac-mini')).toBeInTheDocument()
    expect(screen.getByText('仅显示前 2 条')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '重试' }))
    expect(onRetry).toHaveBeenCalledTimes(1)
  })
})
