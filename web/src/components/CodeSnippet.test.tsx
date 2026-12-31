import { BaseStyles } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { CodeSnippet } from './CodeSnippet'

describe('CodeSnippet', () => {
  it('展示等宽代码并在点击内置按钮时复制完整内容', async () => {
    const writeText = vi.fn(() => Promise.resolve())
    vi.stubGlobal('navigator', { clipboard: { writeText } })

    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <CodeSnippet code="kiln admin token-login on" copyLabel="复制命令" />
        </BaseStyles>
      </ThemeProvider>,
    )

    expect(screen.getByText('kiln admin token-login on').tagName).toBe('CODE')
    await userEvent.click(screen.getByRole('button', { name: '复制命令' }))
    expect(writeText).toHaveBeenCalledWith('kiln admin token-login on')
    expect(await screen.findByRole('button', { name: '已复制' })).toBeInTheDocument()
  })
})
