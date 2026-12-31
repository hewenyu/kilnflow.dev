import { screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import blank from '../../dev/fixtures/settings_env_new.blank.json'
import failed from '../../dev/fixtures/settings_env_new.json'
import { envelope, renderPage } from '../test/render'
import { hidden } from './settings/testing'

describe('新建 environment', () => {
  it('作用域可选账号级和选中的仓库，失败时回填并标记无效', () => {
    renderPage(envelope(failed), '/settings/environments/new?repo=acme%2Fkilnflow.dev')
    const form = screen.getByRole('form', { name: '新建 environment' })
    expect(form).toHaveAttribute('action', '/settings/environments')
    expect(hidden(form, 'create')).toBe('1')
    const scope = screen.getByRole('combobox', { name: '作用域' })
    expect(scope).toHaveValue('repo:acme/kilnflow.dev')
    expect(screen.getByRole('option', { name: 'acme（账号级，账号下所有仓库共用）' })).toHaveValue('account:acme')
    expect(screen.getByRole('option', { name: 'acme/kilnflow.dev（仓库级）' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '换一个仓库' })).toHaveAttribute('href', '/settings/repos?pick=env')
    expect(screen.getByText('没有保存。')).toBeInTheDocument()
    const name = screen.getByRole('textbox', { name: /名称/ })
    expect(name).toHaveAttribute('aria-invalid', 'true')
    expect(name).toHaveValue('release')
    expect(screen.getByRole('textbox', { name: '允许的 ref' })).toHaveValue('refs/tags/v*')
  })

  it('没有选中仓库时只能选账号级', () => {
    renderPage(envelope(blank), '/settings/environments/new')
    expect(screen.getAllByRole('option')).toHaveLength(2)
    expect(screen.getByRole('link', { name: '搜索并选择仓库' })).toBeInTheDocument()
    expect(screen.queryByText('没有保存。')).not.toBeInTheDocument()
  })

  it('点击常用预设芯片可向允许的 ref 追加与取消预设值', async () => {
    renderPage(envelope(blank), '/settings/environments/new')
    const textarea = screen.getByRole('textbox', { name: '允许的 ref' })
    expect(textarea).toHaveValue('')

    const tagsChip = screen.getByRole('button', { name: 'refs/tags/v*' })
    const mainChip = screen.getByRole('button', { name: 'refs/heads/main' })
    await userEvent.click(tagsChip)
    expect(tagsChip).toHaveAttribute('aria-pressed', 'true')
    expect(textarea).toHaveValue('refs/tags/v*')

    await userEvent.click(mainChip)
    expect(textarea).toHaveValue('refs/tags/v*\nrefs/heads/main')

    await userEvent.click(tagsChip)
    expect(tagsChip).toHaveAttribute('aria-pressed', 'false')
    expect(textarea).toHaveValue('refs/heads/main')

    // 空格分隔的 ref 列表（与后端 splitList 一致）也正确高亮且不重复追加
    await userEvent.clear(textarea)
    await userEvent.type(textarea, 'refs/tags/v* refs/heads/main')
    expect(tagsChip).toHaveAttribute('aria-pressed', 'true')
    expect(mainChip).toHaveAttribute('aria-pressed', 'true')
    await userEvent.click(tagsChip)
    expect(textarea).toHaveValue('refs/heads/main')
  })
})
