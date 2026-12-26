import { screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import listFixture from '../../dev/fixtures/ai_reviews.json'
import emptyFixture from '../../dev/fixtures/ai_reviews.empty.json'
import detailFixture from '../../dev/fixtures/ai_review.json'
import { envelope, renderPage, withData } from '../test/render'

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

  it('详情页显示摘要和尝试记录', () => {
    renderPage(envelope(detailFixture), '/ai/reviews/101')
    expect(screen.getByRole('heading', { level: 1, name: 'AI 审计 #101' })).toBeInTheDocument()
    expect(screen.getByText(/sess_cloud_1/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重新审计' })).toBeInTheDocument()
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
