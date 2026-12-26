import { act, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import listFixture from '../../dev/fixtures/ai_reviews.json'
import emptyFixture from '../../dev/fixtures/ai_reviews.empty.json'
import detailFixture from '../../dev/fixtures/ai_review.json'
import { liveSeconds } from '../app/live'
import { json, stubFetch } from '../test/fetch'
import { envelope, renderPage, withData } from '../test/render'

afterEach(() => {
  vi.useRealTimers()
})

describe('AI 审计页面', () => {
  it('显示云端 AI 审计列表', () => {
    renderPage(envelope(listFixture), '/ai/reviews')
    expect(screen.getByRole('heading', { level: 1, name: 'AI 审计' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /acme\/kilnflow\.dev #101/ })).toHaveAttribute('href', '/ai/reviews/101')
  })

  it('没有记录时显示空状态', () => {
    renderPage(envelope(emptyFixture), '/ai/reviews')
    expect(screen.getByText('暂无 AI 审计记录')).toBeInTheDocument()
  })

  it('空列表自动显示新审计，只有已结束的记录时继续刷新', async () => {
    vi.useFakeTimers()
    const calls = stubFetch(() => json(listFixture))
    renderPage(envelope(emptyFixture), '/ai/reviews')
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(screen.getByRole('link', { name: /acme\/kilnflow\.dev #101/ })).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(calls).toHaveLength(2)
  })

  it('审计完成后继续更新 Review 投递状态，发布成功后停止', async () => {
    vi.useFakeTimers()
    const detail = (state: string) =>
      withData(envelope(detailFixture), { Run: { ...detailFixture.Data.Run, ReviewState: state } })
    const statuses = ['publishing', 'published']
    const calls = stubFetch(() => json(detail(statuses.shift() ?? 'published')))
    renderPage(detail('pending'), '/ai/reviews/101')
    expect(screen.getByText('待发送')).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(screen.getByText('发送中')).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(screen.getByText('已发布')).toBeInTheDocument()
    await act(() => vi.advanceTimersByTimeAsync(liveSeconds * 1000))
    expect(calls).toHaveLength(2)
  })

  it('详情页显示摘要和尝试记录', () => {
    renderPage(envelope(detailFixture), '/ai/reviews/101')
    expect(screen.getByRole('heading', { level: 1, name: 'AI 审计 #101' })).toBeInTheDocument()
    expect(screen.getByText(/sess_cloud_1/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重新审计' })).toBeInTheDocument()
  })

  it('说明已清理等不可重跑的审计仍能查阅报告', () => {
    renderPage(withData(envelope(detailFixture), { CanRerun: false }), '/ai/reviews/101')
    expect(screen.getByText(detailFixture.Data.Run.SummaryMarkdown)).toBeInTheDocument()
    expect(screen.getByText(/sess_cloud_1/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重新审计' })).not.toBeInTheDocument()
  })

  it('Review 状态未知时仅管理员看到核对和重发按钮', () => {
    const env = envelope(detailFixture)
    const unknownRun = { ...detailFixture.Data.Run, ReviewState: 'unknown' }
    const { unmount } = renderPage(withData(env, { Run: unknownRun }), '/ai/reviews/101')
    expect(screen.getByRole('button', { name: '核对 GitHub 状态' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重新发送 Review' })).toBeInTheDocument()
    unmount()

    renderPage(withData({ ...env, Session: env.Session && { ...env.Session, Admin: false } }, { Run: unknownRun }), '/ai/reviews/101')
    expect(screen.queryByRole('button', { name: '核对 GitHub 状态' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重新发送 Review' })).not.toBeInTheDocument()
  })
})
