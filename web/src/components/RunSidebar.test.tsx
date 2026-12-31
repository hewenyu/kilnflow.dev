import { BaseStyles } from '@primer/react'
import { ThemeProvider } from '@primer/react/next'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import jobFixture from '../../dev/fixtures/job.running.json'
import { jobPageSchema } from '../pages/job/schema'
import { cssRule } from '../test/css'
import { RunSidebar } from './RunSidebar'

// run 和 job 详情页左侧的导航（窄屏时收在菜单中）。

const jobs = jobPageSchema.parse(jobFixture.Data).Jobs
const longJobName = 'test (2/2, linux/arm64, arm64, eae1d3aa50c48fb23b8cbdf4e369d0910dfc538566bfd09df89a774aa84a48b9)'
const sidebarCSS = 'components/RunSidebar.module.css'
const runCSS = 'pages/run.module.css'

describe('RunSidebar', () => {
  it('页面数据更新后菜单按钮中当前 job 的状态图标不重新挂载（执行中的动画不会从头开始）', () => {
    const cur = jobs[0]
    if (!cur) throw new Error('fixture 中没有 job')
    const { rerender } = render(<RunSidebar summaryURL="/runs/1" jobs={jobs} current={cur.ID} />)
    const button = screen.getByRole('button', { name: new RegExp(cur.DisplayName) })
    const icon = button.querySelector('svg')
    expect(icon).not.toBeNull()
    // 定时刷新：同样的数据，新的对象
    rerender(<RunSidebar summaryURL="/runs/1" jobs={jobs.map((j) => ({ ...j }))} current={cur.ID} />)
    expect(screen.getByRole('button', { name: new RegExp(cur.DisplayName) }).querySelector('svg')).toBe(icon)
  })

  it('超长 job 名称在宽屏侧栏单行省略、在窄屏菜单按钮和下拉列表中受宽约束不溢出', async () => {
    const first = jobs[0]
    if (!first) throw new Error('fixture 中没有 job')
    const longJobs = [{ ...first, DisplayName: longJobName }, ...jobs.slice(1)]
    render(
      <ThemeProvider colorMode="light">
        <BaseStyles>
          <RunSidebar summaryURL="/runs/1" jobs={longJobs} current={first.ID} />
        </BaseStyles>
      </ThemeProvider>,
    )

    // 宽屏侧栏：完整名称保留在 title 上，且挂在 Primer NavList.Item 内部可收缩的 label 链路中
    const nav = screen.getByRole('navigation', { name: 'run 的概要和 job' })
    const link = within(nav).getByRole('link', { name: new RegExp(longJobName.slice(0, 30).replace(/[()]/g, '\\$&')) })
    expect(link).toHaveAttribute('data-component', 'NavList.Item')
    expect(link.querySelector('[data-component="ActionList.Item--DividerContainer"]')).not.toBeNull()
    const label = link.querySelector('[data-component="ActionList.Item.Label"]')
    expect(label).not.toBeNull()
    const nameEl = label?.querySelector('.name')
    expect(nameEl).not.toBeNull()
    expect(nameEl).toHaveAttribute('title', longJobName)
    expect(nameEl).toHaveTextContent(longJobName)

    // 窄屏按钮：保留完整 title，挂载 menuButton 样式类及 Primer buttonContent / text 结构
    const button = screen.getByRole('button', { name: `Jobs：${longJobName}` })
    expect(button).toHaveClass('menuButton')
    expect(button).toHaveAttribute('title', `Jobs：${longJobName}`)
    expect(button.querySelector('[data-component="buttonContent"]')).not.toBeNull()
    expect(button.querySelector('[data-component="text"]')).not.toBeNull()

    // 打开窄屏菜单：列表挂载 menuList，长名称包在 menuName 中允许任意位置折行
    await userEvent.click(button)
    const menu = await screen.findByRole('menu')
    expect(menu).toHaveClass('menuList')
    const item = within(menu).getByRole('menuitem', { name: new RegExp(longJobName.slice(0, 30).replace(/[()]/g, '\\$&')) })
    expect(item.querySelector('.menuName')).toHaveTextContent(longJobName)

    // 样式防回归：.name 必须为块级才能使 overflow/ellipsis 生效，且侧栏、Primer 内部 grid 节点与 run 页侧栏均需 min-width: 0
    const nameRule = cssRule(sidebarCSS, '.name')
    expect(nameRule).toMatch(/display\s*:\s*block\b/)
    expect(nameRule).toMatch(/overflow\s*:\s*hidden\b/)
    expect(nameRule).toMatch(/text-overflow\s*:\s*ellipsis\b/)
    expect(nameRule).toMatch(/white-space\s*:\s*nowrap\b/)

    expect(cssRule(sidebarCSS, '.side')).toMatch(/min-width\s*:\s*0\b/)
    expect(cssRule(sidebarCSS, ".side :global([data-component='NavList.Item'])")).toMatch(/box-sizing\s*:\s*border-box\b/)
    expect(cssRule(sidebarCSS, ".side :global([data-component='ActionList.Item--DividerContainer'])")).toMatch(/min-width\s*:\s*0\b/)
    expect(cssRule(sidebarCSS, ".side :global([data-component='ActionList.Item.Label'])")).toMatch(/min-width\s*:\s*0\b/)
    expect(cssRule(sidebarCSS, '.menuButton')).toMatch(/min-width\s*:\s*0\b/)
    expect(cssRule(sidebarCSS, ".menuButton :global([data-component='text'])")).toMatch(/overflow\s*:\s*hidden\b/)
    expect(cssRule(sidebarCSS, ".menuButton :global([data-component='text'])")).toMatch(/text-overflow\s*:\s*ellipsis\b/)
    expect(cssRule(sidebarCSS, '.menuName')).toMatch(/overflow-wrap\s*:\s*anywhere\b/)
    expect(cssRule(runCSS, '.side')).toMatch(/min-width\s*:\s*0\b/)
  })

  it('超过 8 个 job 时顶部显示失败/运行中计数摘要，8 个及以下不显示', () => {
    const base = jobs[0]
    if (!base) throw new Error('fixture 中没有 job')
    const few = render(<RunSidebar summaryURL="/runs/1" jobs={jobs} current="summary" />)
    expect(screen.queryByRole('status', { name: 'Job 状态汇总' })).not.toBeInTheDocument()
    few.unmount()

    const many = Array.from({ length: 9 }, (_, i) => ({
      ...base,
      ID: 900 + i,
      DisplayName: `job-${i}`,
      State: i < 2 ? 'failed' : i < 4 ? 'running' : 'succeeded',
    }))
    render(<RunSidebar summaryURL="/runs/1" jobs={many} current="summary" />)
    const summary = screen.getByRole('status', { name: 'Job 状态汇总' })
    expect(summary).toHaveTextContent('共 9 个 job')
    expect(summary).toHaveTextContent('2 失败')
    expect(summary).toHaveTextContent('2 运行中')
  })
})
