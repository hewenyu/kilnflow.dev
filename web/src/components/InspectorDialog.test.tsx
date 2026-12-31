import { BaseStyles, Button } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, it, vi } from 'vitest'
import fixture from '../../dev/fixtures/settings_ops.json'
import { liveSeconds, LiveProvider, useLive } from '../app/live'
import { RouterProvider } from '../app/router'
import { LocaleProvider } from '../i18n/locale'
import { envelope } from '../test/render'
import { InspectorDialog } from './InspectorDialog'

function LiveHarness({ initialOpen }: { initialOpen: boolean }) {
  useLive(true)
  const [open, setOpen] = useState(initialOpen)
  return (
    <>
      <Button type="button" onClick={() => setOpen(true)}>
        打开弹窗
      </Button>
      <InspectorDialog
        open={open}
        title="mac-mini"
        subtitle="default · darwin/arm64"
        onClose={() => setOpen(false)}
        sections={[
          {
            title: '规格',
            items: [
              { label: '版本', value: 'v0.4.2', mono: true },
              { label: '完整地址', value: 'https://example.invalid/runner', mono: true, fullWidth: true },
            ],
          },
        ]}
        footer={
          <Button type="button" onClick={() => setOpen(false)}>
            关闭
          </Button>
        }
      >
        <p>额外诊断说明</p>
      </InspectorDialog>
    </>
  )
}

function renderWithProviders(ui: React.ReactElement) {
  return render(
    <ThemeProvider colorMode="light">
      <BaseStyles>
        <LocaleProvider>
          <RouterProvider initial={envelope(fixture)}>
            <LiveProvider>{ui}</LiveProvider>
          </RouterProvider>
        </LocaleProvider>
      </BaseStyles>
    </ThemeProvider>,
  )
}

describe('InspectorDialog', () => {
  it('open 为 false 时不渲染，打开后渲染标题、副标题、分节键值与底部操作并响应关闭', async () => {
    renderWithProviders(<LiveHarness initialOpen={false} />)
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '打开弹窗' }))
    const dialog = await screen.findByRole('dialog', { name: 'mac-mini' })
    expect(dialog).toBeInTheDocument()
    expect(screen.getByText('default · darwin/arm64')).toBeInTheDocument()
    expect(screen.getByText('规格')).toBeInTheDocument()
    expect(screen.getByText('v0.4.2')).toHaveClass('mono')
    expect(screen.getByText('额外诊断说明')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '关闭' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('打开期间通过 useRefreshLock 暂停自动刷新，关闭后恢复刷新', async () => {
    vi.useFakeTimers()
    try {
      const fetchMock = vi.fn(() =>
        Promise.resolve(new Response(JSON.stringify(fixture), { headers: { 'Content-Type': 'application/json' } })),
      )
      vi.stubGlobal('fetch', fetchMock)

      renderWithProviders(<LiveHarness initialOpen={true} />)
      expect(screen.getByRole('dialog', { name: 'mac-mini' })).toBeInTheDocument()

      await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000 * 2))
      expect(fetchMock).not.toHaveBeenCalled()

      fireEvent.click(screen.getByRole('button', { name: '关闭' }))
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

      await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
      expect(fetchMock).toHaveBeenCalledTimes(1)
    } finally {
      vi.useRealTimers()
    }
  })
})
