import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { LocaleProvider, storageKey } from '../i18n/locale'
import type { Locale } from '../i18n/messages'
import type { RunView } from '../lib/schemas'
import { RunRow, runSummary, summarizeJobProgress } from './RunRow'

function makeRun(overrides: Partial<RunView> = {}): RunView {
  return {
    ID: 42,
    RepoID: 1,
    Workflow: 'ci.yml',
    WorkflowName: 'CI',
    Event: 'push',
    Ref: 'refs/heads/main',
    SHA: '9c1e4f7a2b8d03e5f6a7b8c9d0e1f2a3b4c5d6e7',
    Source: 'webhook',
    PRNumber: null,
    SenderLogin: 'octocat',
    SenderIsBot: false,
    CurrentRerun: 0,
    ConcurrencyKey: null,
    CancelInProgress: false,
    State: 'active',
    ConfigError: null,
    Warnings: null,
    GitHubCtx: {
      event_name: '',
      sha: '',
      ref: '',
      ref_name: '',
      ref_type: '',
      repository: '',
      repository_owner: '',
      head_ref: '',
      base_ref: '',
      actor: '',
    },
    Inputs: null,
    CommitTime: 0,
    Priority: 0,
    CreatedAt: '2026-11-05T04:53:46-08:00',
    FinishedAt: null,
    PurgedAt: null,
    Repo: 'acme/kiln',
    States: ['succeeded', 'running', 'running', 'waiting'],
    URL: '/runs/42',
    GitHub: 'https://github.com',
    Start: 1793883226,
    End: 0,
    ...overrides,
  }
}

function renderRunRow(run: RunView, locale: Locale = 'zh-CN', showRepo = true) {
  window.localStorage.setItem(storageKey, locale)
  return render(
    <LocaleProvider>
      <div role="list">
        <RunRow run={run} showRepo={showRepo} />
      </div>
    </LocaleProvider>,
  )
}

describe('summarizeJobProgress', () => {
  it('按语义桶归类成功、失败、运行中、等待和中性 job 状态', () => {
    expect(
      summarizeJobProgress([
        'succeeded',
        'failed',
        'timed_out',
        'running',
        'pending',
        'waiting',
        'cancelled',
        'skipped',
      ]),
    ).toEqual({
      total: 8,
      succeeded: 1,
      failed: 2,
      running: 1,
      waiting: 2,
      neutral: 2,
    })
  })

  it('空数组返回全零计数', () => {
    expect(summarizeJobProgress([])).toEqual({
      total: 0,
      succeeded: 0,
      failed: 0,
      running: 0,
      waiting: 0,
      neutral: 0,
    })
  })
})

describe('RunRow job 进度可视化', () => {
  it('有 States 时渲染紧凑进度微条与完成比，并保留无障碍摘要', () => {
    renderRunRow(makeRun({ States: ['succeeded', 'succeeded', 'running', 'waiting', 'pending', 'skipped'] }))
    const bar = screen.getByRole('img', { name: /job 进度：6 个 job/ })
    expect(bar).toBeInTheDocument()
    expect(bar.children).toHaveLength(3)
    expect(screen.getByText('2/6')).toBeInTheDocument()
    expect(screen.queryByText(/失败/)).not.toBeInTheDocument()
  })

  it('有失败或超时 job 时展示红色失败计数', () => {
    renderRunRow(makeRun({ State: 'failed', States: ['succeeded', 'failed', 'timed_out', 'skipped'] }))
    expect(screen.getByText('1/4')).toBeInTheDocument()
    expect(screen.getByText('2 失败')).toBeInTheDocument()
  })

  it('英文环境下正确显示进度摘要与失败计数', () => {
    renderRunRow(makeRun({ State: 'failed', States: ['succeeded', 'failed', 'skipped'] }), 'en')
    expect(screen.getByRole('img', { name: /Job progress: 3 jobs/ })).toBeInTheDocument()
    expect(screen.getByText('1/3')).toBeInTheDocument()
    expect(screen.getByText('1 failed')).toBeInTheDocument()
  })

  it('States 为空时不渲染进度条（如配置错误）', () => {
    renderRunRow(makeRun({ State: 'failed', ConfigError: 'bad yaml', States: [] }))
    expect(screen.queryByRole('img', { name: /job 进度/ })).not.toBeInTheDocument()
    expect(screen.getByText('配置错误')).toBeInTheDocument()
  })

  it('runSummary 汇总状态和 job 列表', () => {
    expect(runSummary({ State: 'active', States: ['succeeded', 'running'] }, 'zh-CN')).toContain('2 个 job')
    expect(runSummary({ State: 'failed', States: [] }, 'en')).toBe('Failed')
  })
})
