import path from 'node:path'
import { ESLint, Linter } from 'eslint'
import tseslint from 'typescript-eslint'
import { describe, expect, it } from 'vitest'

describe('eslint.config.js 中的 max-lines 门禁', () => {
  const eslint = new ESLint({ cwd: path.resolve(import.meta.dirname, '..') })
  const rule = async (file) => (await eslint.calculateConfigForFile(file)).rules?.['max-lines']

  it.each([
    'src/pages/run.tsx',
    'src/pages/run.test.tsx',
    'src/components/Form.tsx',
    'src/lib/format.ts',
    'src/test/render.tsx',
  ])('%s：启用 1000 行上限', async (file) => {
    expect(await rule(file)).toEqual([2, { max: 1000, skipBlankLines: false, skipComments: false }])
  })

  it.each(['src/i18n/locales/zh-CN.ts', 'src/gen/api.ts', 'src/pages/gen/api.ts', 'gen/api.ts', 'dev/preview.ts'])(
    '%s：不检查',
    async (file) => {
      expect(await rule(file)).toBeUndefined()
    },
  )

  it('1000 行通过，1001 行（含空行与注释）报 max-lines 错误', async () => {
    const configured = await rule('src/pages/run.tsx')
    expect(configured).toBeDefined()
    const linter = new Linter({ configType: 'flat' })
    const config = [
      {
        files: ['**/*.{ts,tsx}'],
        languageOptions: { parser: tseslint.parser, parserOptions: { ecmaFeatures: { jsx: true } } },
        rules: { 'max-lines': configured },
      },
    ]
    const makeLines = (n) =>
      `export const x = 1\n${'// c\n\n'.repeat(Math.floor((n - 1) / 2))}${n % 2 === 0 ? '// end\n' : ''}`

    const ok = linter.verify(makeLines(1000), config, { filename: 'src/pages/ok.ts' })
    expect(ok).toEqual([])

    const bad = linter.verify(makeLines(1001), config, { filename: 'src/pages/too_long.ts' })
    expect(bad).toHaveLength(1)
    expect(bad[0]?.ruleId).toBe('max-lines')
  })
})
