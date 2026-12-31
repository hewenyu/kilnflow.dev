import { describe, expect, it } from 'vitest'
import {
  hasUnparseableInputs,
  initialWorkflowSelection,
  initTypedValues,
  parseRawInputs,
  serializeTypedInputs,
  type DispatchWorkflow,
  type RunNewData,
} from './inputs'

const sampleWorkflow: DispatchWorkflow = {
  File: 'release.yml',
  Name: 'Release',
  Dispatchable: true,
  ConfigError: '',
  Inputs: [
    { Name: 'version', Type: 'string', Description: '版本', Required: true, Default: '', Options: [] },
    { Name: 'mode', Type: 'choice', Description: '', Required: false, Default: 'fast', Options: ['fast', 'full'] },
    { Name: 'dry_run', Type: 'boolean', Description: '', Required: false, Default: 'false', Options: [] },
    { Name: 'note', Type: 'string', Description: '', Required: false, Default: '', Options: [] },
  ],
}

describe('run_new inputs 辅助函数', () => {
  it('parseRawInputs 解析 key=value、允许值中带 = 并标记非法行和重复键', () => {
    expect(parseRawInputs('version=1.2.3\n\nnote=a=b=c')).toEqual({
      values: { version: '1.2.3', note: 'a=b=c' },
      invalidLines: [],
    })
    expect(parseRawInputs('version=1.0\nbroken').invalidLines).toEqual(['broken'])
    expect(parseRawInputs('=noname').invalidLines).toEqual(['=noname'])
    expect(parseRawInputs('version=1\nversion=2').invalidLines).toEqual(['version=2'])
  })

  it('initialWorkflowSelection 优先使用表单值，否则仅在单个可手动触发 workflow 时自动选中', () => {
    const base: RunNewData = {
      Repo: 'acme/kiln',
      DefaultBranch: 'main',
      ListURL: '/runs',
      RequestID: 'r1',
      FromFilter: false,
      Picker: null,
      Target: { Ref: 'refs/heads/main', SHA: 'abc', Workflows: [sampleWorkflow] },
      TargetErr: '',
      Dispatchable: 1,
      Form: null,
      InputProblems: [],
      Attempted: false,
    }
    expect(initialWorkflowSelection(base)).toBe('release.yml')
    expect(
      initialWorkflowSelection({
        ...base,
        Target: { Ref: 'refs/heads/main', SHA: 'abc', Workflows: [sampleWorkflow, { ...sampleWorkflow, File: 'ci.yml' }] },
        Dispatchable: 2,
      }),
    ).toBe('')
    expect(
      initialWorkflowSelection({
        ...base,
        Form: { Values: { workflow: 'ci.yml' }, Errors: {}, Failed: false },
      }),
    ).toBe('ci.yml')
  })

  it('initTypedValues 回填解析值并补齐默认值，boolean 缺省为 false', () => {
    expect(initTypedValues(sampleWorkflow, { version: '2.0.0', dry_run: 'true' })).toEqual({
      version: '2.0.0',
      mode: 'fast',
      dry_run: 'true',
      note: '',
    })
  })

  it('hasUnparseableInputs 对非法行或未声明键返回 true，正常声明键返回 false', () => {
    expect(hasUnparseableInputs(sampleWorkflow, '')).toBe(false)
    expect(hasUnparseableInputs(sampleWorkflow, 'version=1.2.3\nmode=full')).toBe(false)
    expect(hasUnparseableInputs(sampleWorkflow, 'version=1.2.3\nbroken')).toBe(true)
    expect(hasUnparseableInputs(sampleWorkflow, 'unknown=1')).toBe(true)
  })

  it('serializeTypedInputs 序列化已填字段与 boolean，忽略空可选字符串', () => {
    expect(
      serializeTypedInputs(sampleWorkflow, {
        version: '1.2.3',
        mode: 'full',
        dry_run: 'true',
        note: '',
      }),
    ).toBe('version=1.2.3\nmode=full\ndry_run=true')
  })
})
