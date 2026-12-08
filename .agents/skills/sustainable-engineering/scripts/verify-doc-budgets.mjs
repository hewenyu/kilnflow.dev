#!/usr/bin/env node
// sustainable-engineering v1.2.0
/**
 * verify-doc-budgets: enforce word-count ceilings on standing documents.
 *
 * Reads a JSON manifest mapping repository-relative paths or globs (*, **, ?, {a,b}) to positive
 * integer ceilings and fails when a listed exact file is missing or any budgeted file exceeds its
 * effective ceiling. Exact entries override globs; when multiple globs match a file, the lowest
 * ceiling wins. Counting matches `wc -w` for text without CJK characters; each Han, Hiragana, or
 * Katakana character counts as one word. With `--base <ref>`, relative to the merge-base of the
 * ref and HEAD, any raised ceiling, removed entry, or higher effective ceiling on any path fails
 * unless `--allow-ceiling-change` is passed. Zero dependencies; Node.js >= 18.
 *
 * Exit codes: 0 within budget (or --list), 1 budget violation, 2 usage, manifest, or environment error.
 */

import { execFileSync } from 'node:child_process'
import { existsSync, lstatSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { isAbsolute, join, relative, resolve, sep } from 'node:path'

const VERSION = '1.2.0'
const HELP = `Usage: node verify-doc-budgets.mjs [--root <dir>] [--manifest <file>] [--list]
         [--base <git-ref> [--allow-ceiling-change]]

Enforce word-count ceilings on standing documents (AGENTS.md, architecture docs, SKILL.md).

Options:
  --root <dir>              Repository root that manifest paths are relative to (default: cwd).
  --manifest <file>         Manifest path, relative to --root unless absolute
                            (default: scripts/governance/doc-budgets.manifest.json).
  --list                    Print usage per document and exit 0 even when over budget.
  --base <git-ref>          Also fail when, relative to the merge-base of <git-ref> and HEAD,
                            a ceiling rose, an entry left the manifest, or any path's effective
                            ceiling loosened (including a new exact override above a base glob).
  --allow-ceiling-change    With --base, report policy changes without failing. Never waives
                            over-budget files, missing exact files, or empty globs.
  --version                 Print the version.
  -h, --help                Show this help.

Manifest format (keys starting with "//" or "$" are ignored as comments):
  { "AGENTS.md": 1200, "**/AGENTS.md": 600, "docs/**/*.md": 2500, "docs/architecture.md": 2400 }

Resolution: exact paths override globs; among matching globs, the lowest ceiling wins.
A glob matching zero regular files exits 2 (counted before exact overrides).

When a document goes over budget: relocate content to its owning home first, condense second,
and raise the ceiling only with a justification in the pull request.

Exit codes: 0 ok, 1 over budget, missing file, or unapproved ceiling change, 2 usage, manifest, or environment error.`

const CJK = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}]/gu
const CJK_PUNCTUATION_ONLY = /^[\u3000-\u303f\uff00-\uff65]+$/u
const GLOB_META = /[*?{}]/u

class UsageError extends Error {}

/**
 * Count words: whitespace-delimited tokens, with each CJK character counted separately.
 * @param {string} text - document text.
 * @returns {number} word count.
 */
function countWords(text) {
  return text
    .replace(CJK, ' x ')
    .split(/\s+/u)
    .filter(token => token.length > 0 && !CJK_PUNCTUATION_ONLY.test(token))
    .length
}

function globSource(glob, inBrace = false) {
  let source = ''
  for (let i = 0; i < glob.length; i++) {
    const char = glob[i]
    if (char === '*') {
      if (glob[i + 1] === '*') {
        if (glob[i + 2] === '/') {
          source += '(?:.*/)?'
          i += 2
        } else {
          source += '.*'
          i += 1
        }
      } else source += '[^/]*'
    } else if (char === '?') source += '[^/]'
    else if (char === '{') {
      if (inBrace) throw new UsageError(`nested "{" is not supported in glob: ${glob}`)
      const close = glob.indexOf('}', i)
      if (close === -1) throw new UsageError(`unclosed "{" in glob: ${glob}`)
      const inner = glob.slice(i + 1, close)
      if (inner.includes('{')) throw new UsageError(`nested "{" is not supported in glob: ${glob}`)
      const parts = inner.split(',')
      if (parts.some(part => part.length === 0)) throw new UsageError(`empty brace alternative in glob: ${glob}`)
      source += `(?:${parts.map(part => globSource(part, true)).join('|')})`
      i = close
    } else if (char === '}') {
      throw new UsageError(`unmatched "}" in glob: ${glob}`)
    } else source += char.replace(/[.+^${}()|[\]\\]/gu, '\\$&')
  }
  return source
}

function compileGlob(glob) {
  return new RegExp(`^${globSource(glob)}$`, 'u')
}

function parseArgs(argv) {
  const options = { root: process.cwd(), manifest: 'scripts/governance/doc-budgets.manifest.json', list: false, base: undefined, allowCeilingChange: false, help: false, version: false }
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (arg === '-h' || arg === '--help') options.help = true
    else if (arg === '--version') options.version = true
    else if (arg === '--list') options.list = true
    else if (arg === '--allow-ceiling-change') options.allowCeilingChange = true
    else if (arg === '--root' || arg === '--manifest' || arg === '--base') {
      const value = argv[++i]
      if (value === undefined || value.startsWith('-')) throw new UsageError(`${arg} requires a value${value?.startsWith('-') ? `, not an option: ${value}` : ''}`)
      options[arg.slice(2)] = value
    } else throw new UsageError(`unknown argument: ${arg}`)
  }
  if (options.allowCeilingChange && options.base === undefined) throw new UsageError('--allow-ceiling-change only applies with --base')
  return options
}

function canonicalizeKey(rawKey) {
  if (rawKey.length === 0 || isAbsolute(rawKey) || rawKey.startsWith('/') || rawKey.includes('\\')) {
    throw new UsageError(`${rawKey}: manifest paths must be relative forward-slash paths inside --root`)
  }
  const segments = rawKey.split('/')
  if (segments.includes('..')) {
    throw new UsageError(`${rawKey}: manifest paths must be relative forward-slash paths inside --root`)
  }
  const canonical = segments.filter(seg => seg.length > 0 && seg !== '.').join('/')
  if (canonical.length === 0) throw new UsageError(`${rawKey}: invalid manifest path`)
  return canonical
}

/** Validate a parsed manifest and split exact paths from glob defaults. */
function buildManifest(value, what) {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) {
    throw new UsageError(`${what} must be a JSON object mapping paths to ceilings`)
  }
  const rawEntries = Object.entries(value).filter(([key]) => !key.startsWith('//') && !key.startsWith('$'))
  if (rawEntries.length === 0) throw new UsageError(`${what} lists no documents`)
  const entries = []
  const exact = new Map()
  const globs = []
  const byKey = new Map()
  const seenOrigin = new Map()
  for (const [rawKey, ceiling] of rawEntries) {
    if (!Number.isSafeInteger(ceiling) || ceiling <= 0) {
      throw new UsageError(`${rawKey}: ceiling must be a positive integer, got ${JSON.stringify(ceiling)}`)
    }
    const key = canonicalizeKey(rawKey)
    if (seenOrigin.has(key)) {
      throw new UsageError(`${rawKey}: duplicates canonical manifest path "${key}" (already declared as "${seenOrigin.get(key)}")`)
    }
    seenOrigin.set(key, rawKey)
    entries.push([key, ceiling])
    byKey.set(key, ceiling)
    if (GLOB_META.test(key)) {
      globs.push({ pattern: key, ceiling, regex: compileGlob(key) })
    } else {
      exact.set(key, ceiling)
    }
  }
  return { entries, byKey, exact, globs }
}

function parseManifest(text, what) {
  let value
  try {
    value = JSON.parse(text)
  } catch (error) {
    throw new UsageError(`${what} is not valid JSON: ${error.message}`)
  }
  return buildManifest(value, what)
}

function effectiveCeiling(manifest, file) {
  if (manifest.exact.has(file)) return { ceiling: manifest.exact.get(file), source: file, isGlob: false }
  let best = null
  for (const glob of manifest.globs) {
    if (!glob.regex.test(file)) continue
    if (best === null || glob.ceiling < best.ceiling) {
      best = { ceiling: glob.ceiling, source: glob.pattern, isGlob: true }
    }
  }
  return best
}

function readText(path, what) {
  try {
    return readFileSync(path, 'utf8')
  } catch (error) {
    throw new UsageError(`cannot read ${what} ${path}: ${error.message}`)
  }
}

function isGitWorkTree(root) {
  try {
    return execFileSync('git', ['rev-parse', '--is-inside-work-tree'], { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim() === 'true'
  } catch (error) {
    if (error.code === 'ENOENT') return false
    const stderr = String(error.stderr ?? '')
    if (/not a git repository/iu.test(stderr)) return false
    throw new UsageError(`git rev-parse failed in ${root}: ${stderr.trim() || error.message}`)
  }
}

function listRegularFiles(root) {
  if (isGitWorkTree(root)) {
    let output
    try {
      output = execFileSync('git', ['ls-files', '--cached', '--others', '--exclude-standard', '-z'], {
        cwd: root, encoding: 'utf8', maxBuffer: 256 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'],
      })
    } catch (error) {
      throw new UsageError(`git ls-files failed: ${String(error.stderr || error.message).trim()}`)
    }
    const files = []
    for (const path of output.split('\0')) {
      if (!path) continue
      let stat
      try {
        stat = lstatSync(join(root, path), { throwIfNoEntry: false })
      } catch (error) {
        throw new UsageError(`cannot stat ${path}: ${error.message}`)
      }
      if (stat?.isFile()) files.push(path)
    }
    return files.sort()
  }
  const files = []
  const walk = (dir) => {
    let entries
    try {
      entries = readdirSync(dir, { withFileTypes: true })
    } catch (error) {
      throw new UsageError(`cannot scan directory ${relative(root, dir) || '.'}: ${error.message}`)
    }
    for (const entry of entries) {
      if (entry.name === '.git' || entry.name === 'node_modules') continue
      const full = join(dir, entry.name)
      if (entry.isDirectory()) walk(full)
      else if (entry.isFile()) files.push(relative(root, full).split(sep).join('/'))
    }
  }
  walk(root)
  return files.sort()
}

function git(root, args, quiet = false) {
  try {
    return execFileSync('git', args, { cwd: root, encoding: 'utf8', maxBuffer: 64 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'] })
  } catch (error) {
    if (quiet) return null
    if (error.code === 'ENOENT') throw new UsageError('--base needs git, which is not installed or not on PATH')
    const stderr = String(error.stderr ?? '').trim()
    if (/not a git repository/iu.test(stderr)) throw new UsageError(`--base needs a Git work tree; ${root} is not one`)
    throw new UsageError(`git ${args[0]} failed: ${stderr || error.message}`)
  }
}

/** Resolve --base and read the manifest and regular file list at the merge-base. */
function loadBase(root, ref, manifestRel) {
  if (git(root, ['rev-parse', '--is-inside-work-tree']).trim() !== 'true') throw new UsageError(`--base needs a Git work tree; ${root} is not one`)
  const oid = git(root, ['rev-parse', '--verify', '--quiet', '--end-of-options', `${ref}^{commit}`], true)
  if (oid === null) throw new UsageError(`--base ${ref} does not name a commit (fetch it first, e.g. git fetch origin)`)
  const mergeBase = git(root, ['merge-base', oid.trim(), 'HEAD']).trim()
  if (git(root, ['cat-file', '-e', `${mergeBase}:./${manifestRel}`], true) === null) return { mergeBase, manifest: null, files: [] }
  const manifest = parseManifest(git(root, ['show', `${mergeBase}:./${manifestRel}`]), `manifest at ${ref}`)
  const tree = git(root, ['ls-tree', '-r', '-z', mergeBase])
  const files = []
  for (const record of tree.split('\0')) {
    if (!record) continue
    const tab = record.indexOf('\t')
    if (tab === -1) continue
    const mode = record.slice(0, 6)
    if (mode === '100644' || mode === '100755') files.push(record.slice(tab + 1))
  }
  return { mergeBase, manifest, files }
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.help) {
    console.log(HELP)
    return 0
  }
  if (options.version) {
    console.log(`verify-doc-budgets (sustainable-engineering) ${VERSION}`)
    return 0
  }
  const root = resolve(options.root)
  const manifestPath = resolve(root, options.manifest)
  if (!existsSync(manifestPath)) throw new UsageError(`manifest not found: ${manifestPath}`)
  const now = parseManifest(readText(manifestPath, 'manifest'), `manifest ${manifestPath}`)
  const manifestLabel = relative(root, manifestPath) || manifestPath

  const needsScan = now.globs.length > 0 || options.base !== undefined
  const repoFiles = needsScan ? listRegularFiles(root) : []

  const selected = new Set(now.exact.keys())
  for (const glob of now.globs) {
    let rawMatches = 0
    for (const file of repoFiles) {
      if (glob.regex.test(file)) {
        rawMatches++
        selected.add(file)
      }
    }
    if (rawMatches === 0) {
      throw new UsageError(`${glob.pattern}: glob matches no files under ${root}; remove unused patterns instead of silently scanning nothing`)
    }
  }

  const ordered = [...selected].sort()
  const rows = []
  const failures = []
  for (const path of ordered) {
    const rule = effectiveCeiling(now, path)
    const file = resolve(root, path)
    let isFile
    try {
      isFile = existsSync(file) && statSync(file).isFile()
    } catch (error) {
      throw new UsageError(`cannot stat ${path}: ${error.message}`)
    }
    const via = rule.isGlob ? ` (via ${rule.source})` : ''
    if (!isFile) {
      rows.push(`MISS  ${'-'.padStart(6)} / ${String(rule.ceiling).padEnd(6)}       ${path}${via}`)
      failures.push(`${path}: budgeted file does not exist (renamed or deleted? update ${manifestLabel} in the same change)`)
      continue
    }
    const words = countWords(readText(file, 'document'))
    const percent = `${Math.round((words / rule.ceiling) * 100)}%`.padStart(5)
    rows.push(`${words <= rule.ceiling ? 'ok  ' : 'OVER'}  ${String(words).padStart(6)} / ${String(rule.ceiling).padEnd(6)} ${percent} ${path}${via}`)
    if (words > rule.ceiling) {
      failures.push(`${path}: ${words} words exceeds the ${rule.ceiling}-word ceiling${via}; relocate content to its owning home, then condense; raise the ceiling only with a written justification`)
    }
  }

  const changes = []
  if (options.base !== undefined) {
    const manifestRel = relative(root, manifestPath).split(sep).join('/')
    if (manifestRel.startsWith('..') || isAbsolute(manifestRel)) throw new UsageError('--base needs the manifest inside --root')
    const base = loadBase(root, options.base, manifestRel)
    if (base.manifest !== null) {
      const before = base.manifest
      for (const [key, ceiling] of before.entries) {
        if (!now.byKey.has(key)) changes.push(`${key}: budgeted at ${ceiling} in ${options.base}, but this change removes its entry`)
        else if (now.byKey.get(key) > ceiling) changes.push(`${key}: ceiling rose from ${ceiling} to ${now.byKey.get(key)}`)
      }
      const union = new Set([...base.files, ...repoFiles, ...before.exact.keys(), ...now.exact.keys()])
      for (const path of [...union].sort()) {
        const prev = effectiveCeiling(before, path)
        if (prev === null) continue
        const curr = effectiveCeiling(now, path)
        if (curr === null) {
          if (before.exact.has(path) && !now.byKey.has(path)) continue
          changes.push(`${path}: effective ceiling was ${prev.ceiling} (via ${prev.source}) in ${options.base}, but is now unbudgeted`)
        } else if (curr.ceiling > prev.ceiling) {
          if (before.exact.has(path) && now.exact.has(path)) continue
          changes.push(`${path}: effective ceiling rose from ${prev.ceiling} (via ${prev.source}) to ${curr.ceiling} (via ${curr.source})`)
        }
      }
    }
  }

  if (options.list) {
    console.log(rows.join('\n'))
    for (const change of changes) console.log(`note: ${change}`)
    return 0
  }
  if (changes.length > 0 && options.allowCeilingChange) {
    console.log(`verify-doc-budgets: ceiling changes allowed by --allow-ceiling-change (justify them in the pull request):`)
    for (const change of changes) console.log(`  ${change}`)
  } else if (changes.length > 0) {
    failures.push(...changes.map(change => `${change}; relocate or condense instead, or pass --allow-ceiling-change in a reviewed change that justifies it`))
  }
  if (failures.length > 0) {
    console.error('verify-doc-budgets failed:')
    for (const failure of failures) console.error(`  ${failure}`)
    return 1
  }
  console.log(`verify-doc-budgets: ${ordered.length} budgeted document(s) within ceiling.`)
  return 0
}

try {
  process.exitCode = main()
} catch (error) {
  if (error instanceof UsageError) {
    console.error(`verify-doc-budgets: ${error.message}\nRun with --help for usage.`)
    process.exitCode = 2
  } else throw error
}
