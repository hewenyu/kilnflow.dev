import { BaseStyles, Button, Label } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { CollapsibleGroup, DisclosurePanel } from './CollapsibleGroup'

function wrap(ui: React.ReactElement) {
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>{ui}</BaseStyles>
    </ThemeProvider>,
  )
}

function GroupHarness({ onAction }: { onAction: () => void }) {
  const [open, setOpen] = useState(false)
  return (
    <CollapsibleGroup
      title="linux-x64 池"
      count={3}
      summary="2 台在线"
      chips={<Label variant="attention">1 台离线</Label>}
      headerActions={
        <Button size="small" onClick={onAction}>
          批量检查
        </Button>
      }
      open={open}
      onToggle={() => setOpen((o) => !o)}
    >
      <div>分组内容</div>
    </CollapsibleGroup>
  )
}

describe('CollapsibleGroup & DisclosurePanel', () => {
  it('CollapsibleGroup 支持折叠切换，且 headerActions 独立响应不触发折叠', async () => {
    const onAction = vi.fn()
    wrap(<GroupHarness onAction={onAction} />)

    const toggle = screen.getByRole('button', { name: /linux-x64 池/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('分组内容')).not.toBeInTheDocument()
    expect(screen.getByText('2 台在线')).toBeInTheDocument()
    expect(screen.getByText('1 台离线')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '批量检查' }))
    expect(onAction).toHaveBeenCalledTimes(1)
    expect(toggle).toHaveAttribute('aria-expanded', 'false')

    await userEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('分组内容')).toBeInTheDocument()
  })

  it('DisclosurePanel 展开后展示结构化事实和附加内容并切换标签', async () => {
    wrap(
      <DisclosurePanel
        items={[
          { label: '版本', value: 'v0.4.2', mono: true },
          { label: '区域', value: 'us-central1-a' },
        ]}
      >
        <p>完整错误日志</p>
      </DisclosurePanel>,
    )

    const btn = screen.getByRole('button', { name: '展开详情' })
    expect(btn).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('v0.4.2')).not.toBeInTheDocument()

    await userEvent.click(btn)
    expect(screen.getByRole('button', { name: '收起详情' })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('v0.4.2')).toBeInTheDocument()
    expect(screen.getByText('us-central1-a')).toBeInTheDocument()
    expect(screen.getByText('完整错误日志')).toBeInTheDocument()
  })
})
