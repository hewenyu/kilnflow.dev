import { BaseStyles, Select } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, it } from 'vitest'
import { FilterToolbar } from './FilterToolbar'

function Harness() {
  const [query, setQuery] = useState('')
  const [pill, setPill] = useState<'all' | 'failed'>('all')
  const [pool, setPool] = useState('')
  const hasActive = query !== '' || pill !== 'all' || pool !== ''

  return (
    <FilterToolbar
      label="任务筛选"
      search={{ value: query, onChange: setQuery, placeholder: '搜索名称…' }}
      pills={[
        { value: 'all', label: '全部', count: 10 },
        { value: 'failed', label: '失败', count: 2, tone: 'danger' },
      ]}
      activePill={pill}
      onPillChange={setPill}
      liveSeconds={5}
      hasActiveFilters={hasActive}
      onClear={() => {
        setQuery('')
        setPill('all')
        setPool('')
      }}
    >
      <Select size="small" value={pool} onChange={(e) => setPool(e.target.value)} aria-label="Pool">
        <Select.Option value="">全部 pool</Select.Option>
        <Select.Option value="default">default</Select.Option>
      </Select>
    </FilterToolbar>
  )
}

describe('FilterToolbar', () => {
  it('支持搜索清空、分段胶囊筛选、Select 插槽、自动更新提示与清空全部筛选', async () => {
    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <Harness />
        </BaseStyles>
      </ThemeProvider>,
    )

    expect(screen.getByText('每 5 秒自动更新')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '清空筛选' })).not.toBeInTheDocument()

    const input = screen.getByPlaceholderText('搜索名称…')
    await userEvent.type(input, 'mac')
    expect(input).toHaveValue('mac')
    expect(screen.getByRole('button', { name: '清空筛选' })).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    expect(input).toHaveValue('')

    const failedPill = screen.getByRole('button', { name: /失败/ })
    expect(failedPill).toHaveAttribute('aria-pressed', 'false')
    expect(failedPill).toHaveAttribute('data-variant', 'default')
    await userEvent.click(failedPill)
    expect(failedPill).toHaveAttribute('aria-pressed', 'true')
    expect(failedPill).toHaveAttribute('data-variant', 'default')
    expect(failedPill.querySelector('[aria-hidden="true"]')).not.toBeNull()

    await userEvent.selectOptions(screen.getByLabelText('Pool'), 'default')
    expect(screen.getByLabelText('Pool')).toHaveValue('default')

    await userEvent.click(screen.getByRole('button', { name: '清空筛选' }))
    expect(failedPill).toHaveAttribute('aria-pressed', 'false')
    expect(screen.getByLabelText('Pool')).toHaveValue('')
  })
})
