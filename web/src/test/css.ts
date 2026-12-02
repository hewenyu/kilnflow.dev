import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

/**
 * cssRule 读取 web/src/ 下的指定 CSS 文件并提取顶层目标选择器的声明块（合并同名及逗号分组规则），用于布局防回归测试。
 */
export function cssRule(srcRelPath: string, selector: string): string {
  const source = readFileSync(resolve(import.meta.dirname, '..', srcRelPath), 'utf8')
  const clean = source.replace(/\/\*[\s\S]*?\*\//g, '')
  const norm = (s: string) => s.replace(/\s+/g, ' ').trim()
  const target = norm(selector)
  const decls: string[] = []
  let i = 0
  while (i < clean.length) {
    const open = clean.indexOf('{', i)
    if (open === -1) break
    const head = norm(clean.slice(i, open))
    let depth = 1
    let j = open + 1
    while (j < clean.length && depth > 0) {
      if (clean[j] === '{') depth++
      else if (clean[j] === '}') depth--
      j++
    }
    if (!head.startsWith('@')) {
      const body = clean.slice(open + 1, j - 1)
      if (head.split(',').map(norm).includes(target)) decls.push(body)
    }
    i = j
  }
  return decls.join('\n')
}
