import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import pickerFixture from '../../dev/fixtures/run_new.json'
import formFixture from '../../dev/fixtures/run_new.form.json'
import manualFixture from '../../dev/fixtures/run_new.manual.json'
import noneFixture from '../../dev/fixtures/run_new.none.json'
import { envelope, renderPage, switchLocale, withData } from '../test/render'
import { json, stubFetch } from '../test/fetch'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('启动构建', () => {
  it('没有选定仓库时列出可构建的仓库', () => {
    renderPage(envelope(pickerFixture), '/runs/new')
    expect(screen.getByText('共 5 个可构建的仓库')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '选择 acme/kiln' })).toHaveAttribute('href', '/runs/new?repo=acme%2Fkiln')
    expect(screen.getByText('默认分支 master · 公开')).toBeInTheDocument()
  })

  it('仓库选择器：搜索结果、分页和仓库错误', () => {
    const env = withData(envelope(pickerFixture), {
      Picker: { Repos: null, Query: 'de', Page: 2, Pages: 3, Total: 120, PrevURL: '/runs/new?q=de', NextURL: '/runs/new?page=3&q=de' },
      Form: { Values: {}, Errors: { repo: '请先选择要构建的仓库' }, Failed: true },
      Attempted: true,
    })
    renderPage(env, '/runs/new?q=de&page=2')
    expect(screen.getByText('没有启动构建。')).toBeInTheDocument()
    expect(screen.getByText('与"de"匹配的 120 个可构建的仓库，第 2 / 3 页')).toBeInTheDocument()
    expect(screen.getByText('没有匹配的仓库。')).toBeInTheDocument()
    expect(screen.getByLabelText('搜索仓库', { selector: 'input' })).toHaveAttribute('aria-invalid', 'true')
    expect(screen.getByText('请先选择要构建的仓库')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '上一页' })).toHaveAttribute('href', '/runs/new?q=de')
    expect(screen.getByRole('link', { name: '下一页' })).toHaveAttribute('href', '/runs/new?page=3&q=de')
  })

  it('没有任何仓库时说明原因', () => {
    renderPage(withData(envelope(pickerFixture), { Picker: { Repos: null, Query: '', Page: 1, Pages: 1, Total: 0, PrevURL: '', NextURL: '' } }), '/runs/new')
    expect(screen.getByText(/没有可以构建的仓库：确认 App 已安装、账号在 KILN_ALLOWED_ACCOUNTS 中。/)).toBeInTheDocument()
  })

  it('选定仓库后列出 workflow：单行仓库条、折叠不可手动触发项、显示原始配置错误，非法 inputs 降级文本并可切换结构化表单', async () => {
    renderPage(envelope(formFixture), '/runs/new?repo=acme%2Fkiln&from=filter')
    expect(screen.getByText('没有启动构建。')).toBeInTheDocument()
    expect(screen.getByText('按运行列表的筛选预选，请确认。')).toBeInTheDocument()
    expect(screen.getByRole('radio', { name: /Release/ })).toBeChecked()
    // 不可手动触发的 workflow 默认折叠，展开后可见
    expect(screen.queryByText('pr.yml')).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: /不支持手动触发的 workflow/ }))
    expect(screen.getByText('pr.yml')).toBeInTheDocument()
    expect(screen.getByText('不能手动触发：没有声明 on.workflow_dispatch。')).toBeInTheDocument()
    // 配置错误原样展示
    expect(screen.getByText(/配置有错误，触发后 run 会直接失败并显示错误。/)).toBeInTheDocument()
    expect(screen.getByText('jobs.bench.runs-on 不能为空')).toBeInTheDocument()
    // fixture 中的 inputs 包含无法解析的 "broken" 行，初始降级为原始文本框
    expect(screen.getByLabelText('inputs（可选）')).toHaveValue('version=1.2.3\nbroken')
    expect(screen.getByLabelText('inputs（可选）')).toHaveAttribute('aria-invalid', 'true')
    expect(screen.getByText(/第 2 行缺少 =，应写成 key=value：broken/)).toBeInTheDocument()
    expect(screen.getByText(/发布只能由推送 tag 触发/)).toBeInTheDocument()
    expect(screen.getByText(/已读取/)).toHaveTextContent('已读取 refs/heads/main（commit 9baff2b3145c）中的 workflow。')

    // 点击“改用表单填写”切换到动态类型化表单，并保留已解析出的 version=1.2.3
    await userEvent.click(screen.getByRole('button', { name: '改用表单填写' }))
    expect(screen.getByLabelText(/version/)).toHaveValue('1.2.3')
    expect(screen.getByText('要发布的版本')).toBeInTheDocument()
    expect(screen.getByLabelText(/mode/)).toHaveValue('fast')
    expect(screen.getByLabelText(/dry_run/)).not.toBeChecked()
  })

  it('结构化动态表单：仅 1 个可触发 workflow 时自动选中，修改 string/choice/boolean 后序列化提交到 POST /dispatch', async () => {
    const calls = stubFetch(() => json({ Redirect: '/runs/141' }))
    const releaseOnly = formFixture.Data.Target.Workflows.filter((w) => w.File === 'release.yml')
    const env = withData(envelope(formFixture), {
      Target: { ...formFixture.Data.Target, Workflows: releaseOnly },
      Dispatchable: 1,
      Form: null,
      InputProblems: [],
      Attempted: false,
    })
    renderPage(env, '/runs/new?repo=acme%2Fkiln')
    expect(screen.getByRole('radio', { name: /Release/ })).toBeChecked()
    await userEvent.type(screen.getByLabelText(/version/), '2.1.0')
    await userEvent.selectOptions(screen.getByLabelText(/mode/), 'full')
    await userEvent.click(screen.getByLabelText(/dry_run/))
    await userEvent.click(screen.getByRole('button', { name: '启动构建' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    const post = calls.find((c) => c.method === 'POST')
    expect(post?.url).toBe('/dispatch')
    expect(post?.body.get('workflow')).toBe('release.yml')
    expect(post?.body.get('inputs')).toBe('version=2.1.0\nmode=full\ndry_run=true')
  })

  it('无输入项的 workflow 显示单行平静提示，不显示原始 inputs 文本框', async () => {
    const env = withData(envelope(formFixture), { Form: null, InputProblems: [], Attempted: false })
    renderPage(env, '/runs/new?repo=acme%2Fkiln')
    await userEvent.click(screen.getByRole('radio', { name: /CI/ }))
    expect(screen.getByText('此 workflow 未声明输入项，可直接启动。')).toBeInTheDocument()
    expect(screen.queryByLabelText('inputs（可选）')).not.toBeInTheDocument()
  })

  it('必填且无默认值的 choice 显示空占位项，选择第一项可正常触发 onChange 并序列化提交', async () => {
    const calls = stubFetch(() => json({ Redirect: '/runs/142' }))
    const reqChoiceWorkflow = {
      File: 'deploy.yml',
      Name: 'Deploy',
      Dispatchable: true,
      ConfigError: '',
      Inputs: [{ Name: 'env', Type: 'choice', Description: '目标环境', Required: true, Default: '', Options: ['prod', 'staging'] }],
    }
    const env = withData(envelope(formFixture), {
      Target: { ...formFixture.Data.Target, Workflows: [reqChoiceWorkflow] },
      Dispatchable: 1,
      Form: null,
      InputProblems: [],
      Attempted: false,
    })
    renderPage(env, '/runs/new?repo=acme%2Fkiln')
    const select = screen.getByLabelText(/env/)
    expect(select).toHaveValue('')
    expect(select).toBeRequired()
    expect(screen.getByRole('option', { name: '请选择…' })).toBeInTheDocument()
    await userEvent.selectOptions(select, 'prod')
    expect(select).toHaveValue('prod')
    await userEvent.click(screen.getByRole('button', { name: '启动构建' }))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body.get('inputs')).toBe('env=prod')
  })

  it('这个 ref 下没有可以手动触发的 workflow 时说明怎么办，不显示提交按钮与矛盾的 inputs 提示', () => {
    renderPage(envelope(noneFixture), '/runs/new?repo=acme%2Fkiln')
    expect(screen.getByText('这个 ref 下没有可以手动触发的 workflow。')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '启动构建' })).not.toBeInTheDocument()
    expect(screen.queryByText('请先在上方选择一个支持手动触发的 workflow。')).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: '取消' })).toHaveAttribute('href', '/runs?repo=acme%2Fkiln')
  })

  it('读取不到 workflow 列表时可以直接填写文件名', () => {
    renderPage(envelope(manualFixture), '/runs/new?repo=acme%2Fkiln')
    expect(screen.getByText(/GitHub 暂时不可用（502 Bad Gateway），稍后重试 可以直接填写 workflow 文件名。/)).toBeInTheDocument()
    expect(screen.getByLabelText('workflow 文件名')).toBeInTheDocument()
    expect(screen.getByLabelText('分支或 tag')).toHaveAttribute('aria-invalid', 'true')
    expect(screen.getByText('找不到 ref nope：确认分支或 tag 存在，或者换一个 ref。')).toBeInTheDocument()
    expect(screen.getByText(/修正 ref 后点"读取 workflow"可以从列表中选择。/)).toBeInTheDocument()
  })

  it('提交到 POST /dispatch，带请求 ID、仓库、ref、workflow 和 inputs；提交中不能重复提交', async () => {
    let release: () => void = () => undefined
    const pending = new Promise<Response>((resolve) => {
      release = () => resolve(json({ Redirect: '/runs/140?flash=x' }))
    })
    const calls = stubFetch((c) => (c.method === 'POST' ? pending : json(envelope(formFixture))))
    renderPage(envelope(formFixture), '/runs/new?repo=acme%2Fkiln')
    const button = screen.getByRole('button', { name: '启动构建' })
    await userEvent.click(button)
    await userEvent.click(button)
    expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1)
    const post = calls[0]
    expect(post?.url).toBe('/dispatch')
    expect(post?.body.get('request_id')).toBe('7a5255feb6ff1a08d419baa338ab018b')
    expect(post?.body.get('repo')).toBe('acme/kiln')
    expect(post?.body.get('ref')).toBe('main')
    expect(post?.body.get('workflow')).toBe('release.yml')
    expect(post?.body.get('inputs')).toBe('version=1.2.3\nbroken')
    expect(post?.body.get('csrf')).toBe('csrf')
    release()
    await waitFor(() => expect(calls).toHaveLength(2))
    expect(calls[1]?.url).toBe('/runs/140?flash=x')
  })

  it('"读取 workflow" 按表单中的 ref 重新读取（POST /runs/new），不创建 run', async () => {
    const calls = stubFetch(() => json(envelope(noneFixture)))
    renderPage(envelope(formFixture), '/runs/new?repo=acme%2Fkiln')
    const ref = screen.getByLabelText('分支或 tag')
    await userEvent.clear(ref)
    await userEvent.type(ref, 'v0.3.2')
    await userEvent.click(screen.getByRole('button', { name: '读取 workflow' }))
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]?.url).toBe('/runs/new')
    expect(calls[0]?.method).toBe('POST')
    expect(calls[0]?.body.get('ref')).toBe('v0.3.2')
    expect(calls[0]?.body.get('repo')).toBe('acme/kiln')
    expect(await screen.findByText('这个 ref 下没有可以手动触发的 workflow。')).toBeInTheDocument()
  })
})

describe('启动构建的语言', () => {
  it('英文：步骤、结构化 inputs 表单和服务端给的表单错误（汇总和每个问题）按英文显示，workflow 中写的描述原样', async () => {
    renderPage(envelope(formFixture), '/runs/new?repo=acme%2Fkiln&from=filter', { locale: 'en' })
    expect(document.title).toBe('Start a build · Kiln')
    expect(screen.getByText("The build wasn't started.")).toBeInTheDocument()
    const inputs = screen.getByLabelText('Inputs (optional)')
    expect(inputs).toHaveAttribute('aria-invalid', 'true')
    // 每个问题一行（white-space: pre-line）
    expect(screen.getByText(/inputs has 2 problems:/).textContent).toBe(
      'inputs has 2 problems:\nLine 2 has no =; write it as key=value: broken\nmode must be one of: fast, full',
    )
    await userEvent.click(screen.getByRole('button', { name: 'Switch to structured form' }))
    expect(screen.getByText('要发布的版本')).toBeInTheDocument()
    expect(screen.getByLabelText(/mode/)).toHaveValue('fast')
  })

  it('表单填写到一半时切换语言：已填的 ref 和 inputs 保留，错误提示立即切换', async () => {
    renderPage(envelope(formFixture), '/runs/new?repo=acme%2Fkiln&from=filter')
    const inputs = screen.getByLabelText('inputs（可选）')
    await userEvent.clear(inputs)
    await userEvent.type(inputs, 'version=2.0.0')
    const ref = screen.getByLabelText('分支或 tag')
    await userEvent.clear(ref)
    await userEvent.type(ref, 'v2')
    expect(screen.getByText(/第 2 行缺少 =/)).toBeInTheDocument()
    await switchLocale('English')
    expect(screen.getByLabelText('Inputs (optional)')).toBe(inputs)
    expect(inputs).toHaveValue('version=2.0.0')
    expect(screen.getByLabelText('Branch or tag')).toHaveValue('v2')
    expect(screen.getByRole('radio', { name: /Release/ })).toBeChecked()
    expect(screen.getByText(/Line 2 has no =/)).toBeInTheDocument()
    expect(screen.queryByText(/第 2 行缺少 =/)).not.toBeInTheDocument()
  })
})
