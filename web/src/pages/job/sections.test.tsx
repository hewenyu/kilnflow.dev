import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import jobFixture from '../../../dev/fixtures/job.json'
import { envelope } from '../../test/render'
import { JobAttempts } from './JobAttempts'
import { JobOutputs } from './JobOutputs'
import { JobRelease } from './JobRelease'
import { jobPageSchema, uploadDetailOf, type Attempt, type JobPage, type Release, type ReleaseTarget } from './schema'

// 上传目标的 detail 是 Server 清洗后的形态：不安全的 asset URL 被删除，只保留 name；
// 前端必须能解析这种形态，不能因为一个 asset 没有 url 就丢掉同批其他下载链接和 latest 标记。

const detail = {
  latest: true,
  assets: [{ name: 'ok.zip', url: 'https://example.com/ok.zip' }, { name: 'bad.zip' }],
}

const target: ReleaseTarget = {
  Kind: 'upload',
  Name: '上传',
  Target: 'https://upload.example.com',
  State: 'committed',
  Detail: detail,
  Error: '',
  URL: '',
}

const release: Release = {
  Target: 'tester/app',
  Tag: 'v1.2.0',
  State: 'succeeded',
  Stage: 'done',
  Progress: {},
  Error: '',
  Targets: [target],
}

const releaseOf = (d: Record<string, unknown>): Release => ({ ...release, Targets: [{ ...target, Detail: d }] })

describe('JobRelease 上传目标与失败排序', () => {
  it('asset 缺少 url 时仍保留同批下载链接和最新版标记', () => {
    // 与 Server 清洗后的同一份 JSON 形态：两个 asset 都要解析出来，latest 也要保留。
    const d = uploadDetailOf(detail)
    expect(d.assets).toEqual([
      { name: 'ok.zip', url: 'https://example.com/ok.zip' },
      { name: 'bad.zip' },
    ])
    expect(d.latest).toBe(true)

    render(<JobRelease release={release} />)
    const ok = screen.getByRole('link', { name: 'ok.zip' })
    expect(ok).toHaveAttribute('href', 'https://example.com/ok.zip')
    expect(ok).toHaveAttribute('rel', 'noreferrer')
    // 没有 url 的 asset 渲染成纯文本，不可点击。
    expect(screen.getByText('bad.zip').closest('a')).toBeNull()
    expect(screen.getByText('已设为最新版。')).toBeInTheDocument()
  })

  it('有 url 和没有 url 的 asset 混排时 React key 不碰撞', () => {
    // 旧 key（name:url 与 name:idx 拼接）下第一项的 "a:1" 会和第二项的 "a:1" 碰撞。
    const error = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      render(<JobRelease release={releaseOf({ latest: true, assets: [{ name: 'a', url: '1' }, { name: 'a' }] })} />)
      expect(screen.getAllByText('a')).toHaveLength(2)
      expect(error.mock.calls.some((c) => String(c[0]).includes('same key'))).toBe(false)
    } finally {
      error.mockRestore()
    }
  })

  it.each([{ assets: null }, { assets: [] }])('assets 为 %o 时仍显示最新版', ({ assets }) => {
    const d = uploadDetailOf({ latest: true, assets })
    expect(d.latest).toBe(true)
    expect(d.assets ?? []).toEqual([])

    render(<JobRelease release={releaseOf({ latest: true, assets })} />)
    expect(screen.getByText('已设为最新版。')).toBeInTheDocument()
  })

  it('存在失败目标时置顶展示并显示已提交计数与失败告警', () => {
    const failed: ReleaseTarget = {
      Kind: 'github',
      Name: 'acme/kiln',
      Target: 'acme/kiln',
      State: 'failed',
      Detail: {},
      Error: 'HTTP 502',
      URL: '',
    }
    render(<JobRelease release={{ ...release, State: 'failed', Targets: [target, failed] }} />)
    const section = screen.getByRole('region', { name: '发布' })
    expect(within(section).getByText('已提交 1/2')).toBeInTheDocument()
    expect(within(section).getByText('失败 1')).toBeInTheDocument()
    expect(within(section).getByText('1 个发布目标失败')).toBeInTheDocument()
    const strongs = Array.from(section.querySelectorAll('strong'), (el) => el.textContent)
    expect(strongs[0]).toBe('acme/kiln')
  })
})

function makeJobPageForAttempts(attempts: Attempt[]): JobPage {
  const base = jobPageSchema.parse(envelope(jobFixture).Data)
  return {
    ...base,
    Attempts: attempts,
    Attempt: attempts[0]?.ID ?? 0,
  }
}

describe('JobAttempts 执行画像与单次成功折叠', () => {
  it('展示分段耗时、内存峰值、OOM 标记与缓存命中', () => {
    const attempt: Attempt = {
      ID: 501,
      Epoch: 1,
      Runner: 'r-oci',
      Outcome: 'failed',
      ErrorClass: 'user.oom',
      Message: '容器内存超限',
      ExitCode: 137,
      Started: 1_700_000_000,
      Finished: 1_700_000_070,
      N: 1,
      Current: true,
      PrepareMS: 1200,
      StepMS: 65000,
      UploadMS: 450,
      PeakMemoryBytes: 512 * 1024 * 1024,
      OOMKilled: true,
      CacheHits: { git: true, image: false, runtime: true, toolcache: false },
    }
    render(<JobAttempts p={makeJobPageForAttempts([attempt])} />)
    expect(screen.getByText('OOM 终止')).toBeInTheDocument()
    expect(screen.getByText('准备 1.2s · 步骤 1m5s · 上传 450ms')).toBeInTheDocument()
    expect(screen.getByText(/内存峰值 512/)).toBeInTheDocument()
    expect(screen.getByText('git 命中')).toBeInTheDocument()
    expect(screen.getByText('image 未命中')).toBeInTheDocument()
    expect(screen.getByText('runtime 命中')).toBeInTheDocument()
    expect(screen.getByText('toolcache 未命中')).toBeInTheDocument()
  })

  it('单次成功尝试默认折叠为一栏摘要，展开后旧数据不渲染杂乱占位', async () => {
    const legacy: Attempt = {
      ID: 502,
      Epoch: 1,
      Runner: 'r-old',
      Outcome: 'succeeded',
      ErrorClass: '',
      Message: '',
      ExitCode: 0,
      Started: 1_700_000_000,
      Finished: 1_700_000_030,
      N: 1,
      Current: true,
      PrepareMS: null,
      StepMS: null,
      UploadMS: null,
      PeakMemoryBytes: null,
      OOMKilled: false,
      CacheHits: null,
    }
    render(<JobAttempts p={makeJobPageForAttempts([legacy])} />)
    const toggle = screen.getByRole('button', { name: /尝试/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    expect(toggle).toHaveTextContent('r-old')
    await userEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('link', { name: 'r-old' })).toHaveAttribute('href', '/runners/detail/r-old')
    expect(screen.queryByText('OOM 终止')).not.toBeInTheDocument()
    expect(screen.queryByText(/内存峰值/)).not.toBeInTheDocument()
    expect(screen.queryByText(/准备 .* · 步骤/)).not.toBeInTheDocument()
    expect(screen.queryByText(/命中/)).not.toBeInTheDocument()
  })
})

describe('JobOutputs 无产物隐藏', () => {
  it('无产物且未声明 Declared 时返回空', () => {
    const base = jobPageSchema.parse(envelope(jobFixture).Data)
    const { container } = render(<JobOutputs p={{ ...base, Outputs: null, Declared: [] }} />)
    expect(container).toBeEmptyDOMElement()
  })
})
