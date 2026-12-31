import { BaseStyles, Button } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { Subhead } from './Subhead'

describe('Subhead', () => {
  it('将多个 actions 包裹在同一容器中并保留标题与说明', () => {
    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <Subhead
            description="页面说明"
            actions={
              <>
                <Button size="small">操作一</Button>
                <Button size="small">操作二</Button>
              </>
            }
          >
            设置标题
          </Subhead>
        </BaseStyles>
      </ThemeProvider>,
    )

    expect(screen.getByRole('heading', { level: 1, name: '设置标题' })).toBeInTheDocument()
    expect(screen.getByText('页面说明')).toBeInTheDocument()
    const b1 = screen.getByRole('button', { name: '操作一' })
    const b2 = screen.getByRole('button', { name: '操作二' })
    expect(b1.parentElement).toBe(b2.parentElement)
    expect(b1.parentElement?.tagName).toBe('DIV')
  })
})
