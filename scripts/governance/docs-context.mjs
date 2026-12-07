#!/usr/bin/env node
// doc-stewardship v1.1.0
/**
 * docs-context: compute declared minimum reading context and advisory doc-review candidates
 * from one or more path-to-doc ownership manifest fragments.
 *
 * Three mutually exclusive modes:
 *   --context <path>...   Declared minimum reading list for target or prospective paths.
 *   --base <git-ref>      Advisory diff report of affected owners and doc review candidates
 *                         between merge-base(<git-ref>, HEAD) and the working tree.
 *   --check               Validate manifest schema, declared file targets, and non-empty scopes.
 *
 * Output is declared context and advisory review candidates, never a semantic proof that docs
 * match code. Zero dependencies; Node.js >= 18.
 *
 * Exit codes: 0 valid report/check (including advisory reminders), 1 missing declared doc/note
 * target in the current manifest, 2 usage, schema, empty-scope, or Git/environment error.
 */

import { execFileSync } from 'node:child_process'
import { existsSync, lstatSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path'

const VERSION = '1.1.0'
const DEFAULT_MANIFEST = 'scripts/governance/docs-ownership.manifest.json'
const GLOB_META = /[*?{}]/u
const TOP_KEYS = new Set(['version', 'roles', 'owners'])
const OWNER_KEYS = new Set(['id', 'paths', 'exclude', 'docs', 'read', 'allowEmpty'])

const HELP = `Usage: node docs-context.mjs [--root <dir>] [--manifest <file-or-glob>]...
         (--context <repo-path>... | --base <git-ref> | --check) [--role <name>] [--json]

Compute declared minimum reading context and advisory doc-review candidates from ownership maps.

Modes (choose exactly one):
  --context <repo-path>...   Print the declared minimum reading list for one or more repo-relative
                             paths (paths need not exist yet). Repeatable.
  --base <git-ref>           Compare merge-base(<git-ref>, HEAD) with the working tree (staged,
                             unstaged, untracked) using both base and current manifests, listing
                             declared minimum context, affected owners, and review candidates (exit 0).
  --check                    Validate manifests, confirm declared targets exist, and fail (exit 2)
                             if any owner matches zero current files unless "allowEmpty": true.

Options:
  --root <dir>               Repository root (default: cwd).
  --manifest <file-or-glob>  Manifest file or glob relative to --root (repeatable; default:
                             ${DEFAULT_MANIFEST}). Fragment paths stay relative to --root.
  --role <name>              Add role-specific reads from the manifest (additive only; never
                             removes mandatory AGENTS.md or owner docs).
  --json                     Emit machine-readable JSON.
  --version                  Print the version.
  -h, --help                 Show this help.

Manifest v1 format (keys starting with "//" or "$" are ignored as comments):
  {
    "version": 1,
    "roles": { "doc-steward": ["docs/AGENTS.md"] },
    "owners": [
      {
        "id": "cli-contract",
        "paths": ["cmd/**", "internal/cli/**"],
        "exclude": ["**/*_test.go"],
        "docs": ["docs/cli.md"],
        "read": [".agents/notes/implemented/architecture/2026-11-20-cli-errors.md"]
      }
    ]
  }

Exit codes: 0 valid report/check (including advisory findings), 1 missing declared file target in
current manifest, 2 usage, schema, unknown role, empty owner scope, or Git/environment error.`

class UsageError extends Error {}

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

function validateRelPath(value, what, { allowGlob = false } = {}) {
  if (typeof value !== 'string' || value.length === 0) throw new UsageError(`${what} must be a non-empty path string`)
  if (isAbsolute(value) || value.startsWith('/') || value.includes('\\')) {
    throw new UsageError(`${what}: path must be a relative forward-slash path inside --root, got ${JSON.stringify(value)}`)
  }
  const rawSegments = value.split('/')
  if (rawSegments.includes('..')) {
    throw new UsageError(`${what}: path must stay inside --root, got ${JSON.stringify(value)}`)
  }
  if (!allowGlob && GLOB_META.test(value)) {
    throw new UsageError(`${what}: plain file path required (globs not allowed), got ${JSON.stringify(value)}`)
  }
  if (!allowGlob && /[#:\n\r]/u.test(value)) {
    throw new UsageError(`${what}: plain file path required without anchors or line numbers, got ${JSON.stringify(value)}`)
  }
  const normalized = rawSegments.filter(seg => seg.length > 0 && seg !== '.').join('/')
  if (normalized.length === 0) throw new UsageError(`${what}: invalid path ${JSON.stringify(value)}`)
  return normalized
}

function parseArgs(argv) {
  const options = {
    root: process.cwd(),
    manifests: [],
    context: [],
    hasContext: false,
    base: undefined,
    check: false,
    role: undefined,
    json: false,
    help: false,
    version: false,
  }
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (arg === '-h' || arg === '--help') options.help = true
    else if (arg === '--version') options.version = true
    else if (arg === '--json') options.json = true
    else if (arg === '--check') options.check = true
    else if (arg === '--root' || arg === '--manifest' || arg === '--base' || arg === '--role') {
      const value = argv[++i]
      if (value === undefined || value.startsWith('-')) throw new UsageError(`${arg} requires a value${value?.startsWith('-') ? `, not an option: ${value}` : ''}`)
      if (arg === '--manifest') options.manifests.push(value)
      else options[arg.slice(2)] = value
    } else if (arg === '--context') {
      options.hasContext = true
      let count = 0
      while (i + 1 < argv.length && !argv[i + 1].startsWith('-')) {
        options.context.push(validateRelPath(argv[++i], '--context'))
        count++
      }
      if (count === 0) throw new UsageError('--context requires at least one repository-relative path')
    } else throw new UsageError(`unknown argument: ${arg}`)
  }
  if (options.help || options.version) return options
  const modeCount = Number(options.hasContext) + Number(options.base !== undefined) + Number(options.check)
  if (modeCount !== 1) throw new UsageError('choose exactly one mode: --context <path>..., --base <git-ref>, or --check')
  if (options.check && options.role !== undefined) throw new UsageError('--role applies only with --context or --base')
  if (options.manifests.length === 0) options.manifests.push(DEFAULT_MANIFEST)
  options.manifests = options.manifests.map(sel => validateRelPath(sel, '--manifest', { allowGlob: true }))
  return options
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

function git(root, args, quiet = false) {
  try {
    return execFileSync('git', args, { cwd: root, encoding: 'utf8', maxBuffer: 256 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'] })
  } catch (error) {
    if (quiet) return null
    if (error.code === 'ENOENT') throw new UsageError('--base needs git, which is not installed or not on PATH')
    const stderr = String(error.stderr ?? '').trim()
    if (/not a git repository/iu.test(stderr)) throw new UsageError(`--base needs a Git work tree; ${root} is not one`)
    throw new UsageError(`git ${args[0]} failed: ${stderr || error.message}`)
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

function isCommentKey(key) {
  return key.startsWith('//') || key.startsWith('$')
}

function parseFragment(text, label) {
  let raw
  try {
    raw = JSON.parse(text)
  } catch (error) {
    throw new UsageError(`${label} is not valid JSON: ${error.message}`)
  }
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) {
    throw new UsageError(`${label} must be a JSON object`)
  }
  for (const key of Object.keys(raw)) {
    if (!isCommentKey(key) && !TOP_KEYS.has(key)) throw new UsageError(`${label}: unknown top-level key "${key}"`)
  }
  if (raw.version !== 1) throw new UsageError(`${label}: "version" must be 1, got ${JSON.stringify(raw.version)}`)

  const roles = new Map()
  if (raw.roles !== undefined) {
    if (typeof raw.roles !== 'object' || raw.roles === null || Array.isArray(raw.roles)) {
      throw new UsageError(`${label}: "roles" must be an object mapping role names to file arrays`)
    }
    for (const [roleName, files] of Object.entries(raw.roles)) {
      if (isCommentKey(roleName)) continue
      if (!Array.isArray(files) || files.length === 0) {
        throw new UsageError(`${label}: role "${roleName}" must list at least one file path`)
      }
      roles.set(roleName, files.map((file, idx) => validateRelPath(file, `${label} roles.${roleName}[${idx}]`)))
    }
  }

  if (!Array.isArray(raw.owners) || raw.owners.length === 0) {
    throw new UsageError(`${label}: "owners" must be a non-empty array`)
  }
  const owners = raw.owners.map((entry, index) => {
    const ctx = `${label} owners[${index}]`
    if (typeof entry !== 'object' || entry === null || Array.isArray(entry)) {
      throw new UsageError(`${ctx} must be an object`)
    }
    for (const key of Object.keys(entry)) {
      if (!isCommentKey(key) && !OWNER_KEYS.has(key)) throw new UsageError(`${ctx}: unknown key "${key}"`)
    }
    if (typeof entry.id !== 'string' || entry.id.trim().length === 0) {
      throw new UsageError(`${ctx}: "id" must be a non-empty string`)
    }
    if (!Array.isArray(entry.paths) || entry.paths.length === 0) {
      throw new UsageError(`${ctx} (${entry.id}): "paths" must be a non-empty array`)
    }
    if (!Array.isArray(entry.docs) || entry.docs.length === 0) {
      throw new UsageError(`${ctx} (${entry.id}): "docs" must be a non-empty array`)
    }
    const paths = entry.paths.map((pat, idx) => validateRelPath(pat, `${ctx} (${entry.id}).paths[${idx}]`, { allowGlob: true }))
    const exclude = entry.exclude === undefined ? [] : (
      Array.isArray(entry.exclude)
        ? entry.exclude.map((pat, idx) => validateRelPath(pat, `${ctx} (${entry.id}).exclude[${idx}]`, { allowGlob: true }))
        : (() => { throw new UsageError(`${ctx} (${entry.id}): "exclude" must be an array`) })()
    )
    const docs = [...new Set(entry.docs.map((doc, idx) => validateRelPath(doc, `${ctx} (${entry.id}).docs[${idx}]`)))].sort()
    const read = entry.read === undefined ? [] : (
      Array.isArray(entry.read)
        ? [...new Set(entry.read.map((item, idx) => validateRelPath(item, `${ctx} (${entry.id}).read[${idx}]`)))].sort()
        : (() => { throw new UsageError(`${ctx} (${entry.id}): "read" must be an array`) })()
    )
    if (entry.allowEmpty !== undefined && typeof entry.allowEmpty !== 'boolean') {
      throw new UsageError(`${ctx} (${entry.id}): "allowEmpty" must be a boolean`)
    }
    return {
      id: entry.id.trim(),
      manifest: label,
      paths,
      pathRegexes: paths.map(compileGlob),
      exclude,
      excludeRegexes: exclude.map(compileGlob),
      docs,
      read,
      allowEmpty: Boolean(entry.allowEmpty),
    }
  })

  return { label, roles, owners }
}

function emptyMerged() {
  return { manifests: [], roles: new Map(), owners: [], ownerById: new Map() }
}

function mergeFragments(fragments) {
  if (fragments.length === 0) return emptyMerged()
  const roles = new Map()
  const owners = []
  const seenIds = new Map()
  for (const fragment of fragments) {
    for (const [roleName, files] of fragment.roles) {
      const existing = roles.get(roleName) ?? new Set()
      for (const file of files) existing.add(file)
      roles.set(roleName, existing)
    }
    for (const owner of fragment.owners) {
      if (seenIds.has(owner.id)) {
        throw new UsageError(`duplicate owner id "${owner.id}" in ${owner.manifest} and ${seenIds.get(owner.id)}`)
      }
      seenIds.set(owner.id, owner.manifest)
      owners.push(owner)
    }
  }
  const mergedRoles = new Map([...roles.entries()].map(([name, set]) => [name, [...set].sort()]))
  owners.sort((a, b) => a.id.localeCompare(b.id))
  return { manifests: fragments.map(f => f.label), roles: mergedRoles, owners, ownerById: new Map(owners.map(o => [o.id, o])) }
}

function resolveCurrentManifests(root, selectors, repoFiles, { allowMissing = false } = {}) {
  const selected = new Set()
  const matchedSelectors = new Set()
  for (const selector of selectors) {
    if (GLOB_META.test(selector)) {
      const regex = compileGlob(selector)
      const matches = repoFiles.filter(file => regex.test(file))
      if (matches.length === 0) {
        if (!allowMissing) throw new UsageError(`--manifest glob matched no files: ${selector}`)
        continue
      }
      matchedSelectors.add(selector)
      for (const match of matches) selected.add(match)
    } else {
      const full = resolve(root, selector)
      let isFile
      try {
        isFile = existsSync(full) && statSync(full).isFile()
      } catch (error) {
        throw new UsageError(`cannot stat manifest ${selector}: ${error.message}`)
      }
      if (!isFile) {
        if (!allowMissing) throw new UsageError(`manifest not found: ${selector}`)
        continue
      }
      matchedSelectors.add(selector)
      selected.add(selector)
    }
  }
  const ordered = [...selected].sort()
  const merged = mergeFragments(ordered.map((rel) => {
    let text
    try {
      text = readFileSync(resolve(root, rel), 'utf8')
    } catch (error) {
      throw new UsageError(`cannot read manifest ${rel}: ${error.message}`)
    }
    return parseFragment(text, rel)
  }))
  return { merged, matchedSelectors }
}

function resolveBaseManifests(root, mergeBase, selectors) {
  const tree = git(root, ['ls-tree', '-r', '-z', mergeBase])
  const baseFiles = []
  for (const record of tree.split('\0')) {
    if (!record) continue
    const tab = record.indexOf('\t')
    if (tab === -1) continue
    const mode = record.slice(0, 6)
    if (mode === '100644' || mode === '100755') baseFiles.push(record.slice(tab + 1))
  }
  const baseFileSet = new Set(baseFiles)
  const selected = new Set()
  const matchedSelectors = new Set()
  for (const selector of selectors) {
    if (GLOB_META.test(selector)) {
      const regex = compileGlob(selector)
      const matches = baseFiles.filter(file => regex.test(file))
      if (matches.length > 0) matchedSelectors.add(selector)
      for (const file of matches) selected.add(file)
    } else if (baseFileSet.has(selector)) {
      matchedSelectors.add(selector)
      selected.add(selector)
    }
  }
  if (selected.size === 0) return { merged: null, matchedSelectors }
  const ordered = [...selected].sort()
  const merged = mergeFragments(ordered.map(rel => parseFragment(git(root, ['show', `${mergeBase}:./${rel}`]), `${rel} (at base)`)))
  return { merged, matchedSelectors }
}

function isRegularFile(root, relPath) {
  try {
    const full = resolve(root, relPath)
    return existsSync(full) && statSync(full).isFile()
  } catch {
    return false
  }
}

function findMissingTargets(root, merged) {
  const missing = []
  for (const owner of merged.owners) {
    for (const doc of owner.docs) {
      if (!isRegularFile(root, doc)) missing.push(`${owner.manifest} (${owner.id}): missing doc "${doc}"`)
    }
    for (const item of owner.read) {
      if (!isRegularFile(root, item)) missing.push(`${owner.manifest} (${owner.id}): missing read target "${item}"`)
    }
  }
  for (const [role, files] of merged.roles) {
    for (const file of files) {
      if (!isRegularFile(root, file)) missing.push(`roles.${role}: missing target "${file}"`)
    }
  }
  return missing
}

function ownerMatches(owner, path) {
  return owner.pathRegexes.some(re => re.test(path)) && !owner.excludeRegexes.some(re => re.test(path))
}

function ancestorAgents(root, paths) {
  const found = new Map()
  const addIfExists = (agentsPath, reason) => {
    if (!isRegularFile(root, agentsPath)) return
    const reasons = found.get(agentsPath) ?? new Set()
    reasons.add(reason)
    found.set(agentsPath, reasons)
  }
  addIfExists('AGENTS.md', 'root standing instructions')
  for (const path of paths) {
    let dir = dirname(path)
    while (dir !== '.' && dir !== '' && dir !== '/') {
      addIfExists(`${dir}/AGENTS.md`, `ancestor of ${path}`)
      const parent = dirname(dir)
      if (parent === dir) break
      dir = parent
    }
  }
  return [...found.entries()]
    .sort(([a], [b]) => (a.split('/').length - b.split('/').length) || a.localeCompare(b))
    .map(([path, reasons]) => ({ path, reasons: [...reasons].sort() }))
}

function buildReadingList(root, { inputPaths, ownerDocs, roleEntries, ownerReads }) {
  const allTargets = [
    ...inputPaths,
    ...ownerDocs.keys(),
    ...roleEntries.keys(),
    ...ownerReads.keys(),
  ]
  const warnings = []
  if (!isRegularFile(root, 'AGENTS.md')) {
    warnings.push('root AGENTS.md not found; downstream standing instructions are unconfigured')
  }
  const instructions = ancestorAgents(root, allTargets)

  const seen = new Map()
  const addReading = (path, category, reasons) => {
    if (seen.has(path)) {
      const existing = seen.get(path)
      for (const reason of reasons) existing.reasons.add(reason)
      return
    }
    seen.set(path, { path, category, reasons: new Set(reasons) })
  }
  for (const item of instructions) addReading(item.path, 'instructions', item.reasons)
  for (const [doc, reasons] of [...ownerDocs.entries()].sort(([a], [b]) => a.localeCompare(b))) {
    addReading(doc, 'owner-doc', [...reasons].sort())
  }
  for (const [file, reasons] of [...roleEntries.entries()].sort(([a], [b]) => a.localeCompare(b))) {
    addReading(file, 'role-read', [...reasons].sort())
  }
  for (const [item, reasons] of [...ownerReads.entries()].sort(([a], [b]) => a.localeCompare(b))) {
    addReading(item, 'rationale', [...reasons].sort())
  }

  return {
    warnings,
    readList: [...seen.values()].map(item => ({ path: item.path, category: item.category, reasons: [...item.reasons].sort() })),
  }
}

function computeDeclaredContext(root, merged, inputPaths, roleName) {
  if (roleName !== undefined && !merged.roles.has(roleName)) {
    throw new UsageError(`unknown --role "${roleName}"; declared roles: ${merged.roles.size > 0 ? [...merged.roles.keys()].join(', ') : '(none)'}`)
  }
  const matchedOwners = new Map()
  const unmappedPaths = []
  for (const path of inputPaths) {
    const hits = merged.owners.filter(owner => ownerMatches(owner, path))
    if (hits.length === 0) {
      unmappedPaths.push(path)
      continue
    }
    for (const owner of hits) {
      const list = matchedOwners.get(owner.id) ?? []
      list.push(path)
      matchedOwners.set(owner.id, list)
    }
  }

  const orderedOwners = [...matchedOwners.keys()].sort().map(id => merged.ownerById.get(id))
  const ownerDocs = new Map()
  const ownerReads = new Map()
  for (const owner of orderedOwners) {
    for (const doc of owner.docs) {
      const reasons = ownerDocs.get(doc) ?? new Set()
      reasons.add(`owner:${owner.id}`)
      ownerDocs.set(doc, reasons)
    }
    for (const item of owner.read) {
      const reasons = ownerReads.get(item) ?? new Set()
      reasons.add(`owner:${owner.id} rationale`)
      ownerReads.set(item, reasons)
    }
  }
  const roleEntries = new Map()
  if (roleName !== undefined) {
    for (const file of merged.roles.get(roleName)) {
      roleEntries.set(file, new Set([`role:${roleName}`]))
    }
  }
  const { warnings, readList } = buildReadingList(root, { inputPaths, ownerDocs, roleEntries, ownerReads })

  return {
    scope: 'declared-minimum-context',
    manifests: merged.manifests,
    role: roleName ?? null,
    inputPaths,
    matchedOwners: orderedOwners.map(o => ({ id: o.id, matchedPaths: [...new Set(matchedOwners.get(o.id))].sort() })),
    unmappedPaths: [...new Set(unmappedPaths)].sort(),
    warnings,
    readList,
  }
}

function collectWorkingTreeChanges(root, ref) {
  if (git(root, ['rev-parse', '--is-inside-work-tree']).trim() !== 'true') {
    throw new UsageError(`--base needs a Git work tree; ${root} is not one`)
  }
  const oid = git(root, ['rev-parse', '--verify', '--quiet', '--end-of-options', `${ref}^{commit}`], true)
  if (oid === null) throw new UsageError(`--base ${ref} does not name a commit (fetch it first, e.g. git fetch origin)`)
  const mergeBase = git(root, ['merge-base', oid.trim(), 'HEAD']).trim()

  const diffTokens = git(root, ['diff', '--name-status', '--no-ext-diff', '-z', mergeBase]).split('\0')
  const changed = new Set()
  const deleted = new Set()
  for (let i = 0; i < diffTokens.length; ) {
    const status = diffTokens[i++]
    if (!status) break
    if (status.startsWith('R') || status.startsWith('C')) {
      const oldPath = diffTokens[i++]
      const newPath = diffTokens[i++]
      if (oldPath) {
        changed.add(oldPath)
        if (status.startsWith('R')) deleted.add(oldPath)
      }
      if (newPath) changed.add(newPath)
    } else {
      const path = diffTokens[i++]
      if (path) {
        changed.add(path)
        if (status === 'D') deleted.add(path)
      }
    }
  }
  const untracked = git(root, ['ls-files', '--others', '--exclude-standard', '-z']).split('\0')
  for (const path of untracked) {
    if (path) changed.add(path)
  }
  return { mergeBase, changedPaths: [...changed].sort(), deletedPaths: deleted }
}

function ownerSignature(owner) {
  return JSON.stringify({ paths: owner.paths, exclude: owner.exclude, docs: owner.docs, read: owner.read })
}

function runDiff(root, merged, baseMerged, baseRef, mergeBase, changedPaths, roleName) {
  const roleEntries = new Map()
  if (roleName !== undefined) {
    const currFiles = merged.roles.get(roleName)
    const baseFiles = baseMerged?.roles.get(roleName)
    if (currFiles === undefined && baseFiles === undefined) {
      const known = [...new Set([...merged.roles.keys(), ...(baseMerged ? baseMerged.roles.keys() : [])])].sort()
      throw new UsageError(`unknown --role "${roleName}"; declared roles: ${known.length > 0 ? known.join(', ') : '(none)'}`)
    }
    const currSet = new Set(currFiles ?? [])
    for (const file of [...new Set([...currSet, ...(baseFiles ?? [])])].sort()) {
      const reasons = roleEntries.get(file) ?? new Set()
      if (currSet.has(file)) reasons.add(`role:${roleName}`)
      else reasons.add(`role:${roleName} (${isRegularFile(root, file) ? 'base-only-exists' : 'base-only-missing'})`)
      roleEntries.set(file, reasons)
    }
  }

  const changedSet = new Set(changedPaths)
  const firstAdoption = baseMerged === null

  const allOwnerIds = new Set([...merged.ownerById.keys(), ...(baseMerged ? baseMerged.ownerById.keys() : [])])
  const mappingChanges = []
  const affectedOwners = []
  const mappedChanged = new Set()
  const ownerDocs = new Map()
  const ownerReads = new Map()

  for (const id of [...allOwnerIds].sort()) {
    const curr = merged.ownerById.get(id) ?? null
    const prev = baseMerged?.ownerById.get(id) ?? null
    let mappingStatus = 'unchanged'
    if (!firstAdoption) {
      if (curr && !prev) mappingStatus = 'added'
      else if (!curr && prev) mappingStatus = 'removed'
      else if (curr && prev && ownerSignature(curr) !== ownerSignature(prev)) mappingStatus = 'modified'
      if (mappingStatus !== 'unchanged') mappingChanges.push({ id, status: mappingStatus })
    }

    const hits = new Set()
    for (const path of changedPaths) {
      if ((curr && ownerMatches(curr, path)) || (prev && ownerMatches(prev, path))) {
        hits.add(path)
        mappedChanged.add(path)
      }
    }
    if (hits.size === 0) continue

    const currDocs = new Set(curr?.docs ?? [])
    const prevDocs = new Set(prev?.docs ?? [])
    const allDocs = [...new Set([...currDocs, ...prevDocs])].sort()
    const docs = allDocs.map((doc) => {
      const inCurrent = currDocs.has(doc)
      const status = inCurrent ? 'current' : (isRegularFile(root, doc) ? 'base-only-exists' : 'base-only-missing')
      const reasons = ownerDocs.get(doc) ?? new Set()
      reasons.add(inCurrent ? `owner:${id}` : `owner:${id} (${status})`)
      ownerDocs.set(doc, reasons)
      return { path: doc, touched: changedSet.has(doc), status }
    })

    const currReads = new Set(curr?.read ?? [])
    const prevReads = new Set(prev?.read ?? [])
    const read = [...new Set([...currReads, ...prevReads])].sort()
    for (const item of read) {
      const inCurrent = currReads.has(item)
      const status = inCurrent ? 'current' : (isRegularFile(root, item) ? 'base-only-exists' : 'base-only-missing')
      const reasons = ownerReads.get(item) ?? new Set()
      reasons.add(inCurrent ? `owner:${id} rationale` : `owner:${id} rationale (${status})`)
      ownerReads.set(item, reasons)
    }

    affectedOwners.push({
      id,
      mappingStatus,
      affectedPaths: [...hits].sort(),
      reviewCandidates: docs,
      read,
    })
  }

  const unmappedPaths = changedPaths.filter(path => !mappedChanged.has(path))
  const { warnings, readList } = buildReadingList(root, { inputPaths: changedPaths, ownerDocs, roleEntries, ownerReads })
  return {
    mode: 'advisory-diff',
    base: baseRef,
    mergeBase,
    firstAdoption,
    manifests: merged.manifests,
    baseManifests: baseMerged?.manifests ?? [],
    role: roleName ?? null,
    changedPaths,
    mappingChanges,
    affectedOwners,
    unmappedPaths,
    declaredContext: readList,
    warnings,
  }
}

function appendReadList(lines, readList) {
  if (readList.length === 0) return
  lines.push('Read list (declared minimum context):')
  for (const item of readList) {
    lines.push(`  [${item.category}] ${item.path} (${item.reasons.join('; ')})`)
  }
}

function formatContextText(result) {
  const lines = [`docs-context (${result.scope}): ${result.readList.length} file(s) from ${result.manifests.length} manifest(s)`]
  for (const warning of result.warnings) lines.push(`warning: ${warning}`)
  appendReadList(lines, result.readList)
  if (result.unmappedPaths.length > 0) {
    lines.push(`Unmapped paths (no declared owner; verify manually if cross-cutting): ${result.unmappedPaths.join(', ')}`)
  }
  return lines.join('\n')
}

function formatDiffText(result) {
  const lines = [
    `docs-context (advisory diff against ${result.base} @ ${result.mergeBase.slice(0, 12)}): ${result.changedPaths.length} changed path(s), ${result.affectedOwners.length} affected owner(s)`,
  ]
  if (result.firstAdoption) lines.push('note: no ownership manifest existed at merge-base (first adoption)')
  for (const warning of result.warnings) lines.push(`warning: ${warning}`)
  appendReadList(lines, result.declaredContext)
  if (result.mappingChanges.length > 0) {
    lines.push(`Mapping changes: ${result.mappingChanges.map(item => `${item.id} (${item.status})`).join(', ')}`)
  }
  if (result.changedPaths.length === 0) {
    lines.push('No working-tree changes relative to merge-base.')
    return lines.join('\n')
  }
  for (const owner of result.affectedOwners) {
    const tag = owner.mappingStatus !== 'unchanged' ? ` [mapping ${owner.mappingStatus}]` : ''
    lines.push(`Owner ${owner.id}${tag}:`)
    lines.push(`  changed: ${owner.affectedPaths.join(', ')}`)
    for (const doc of owner.reviewCandidates) {
      const state = doc.touched ? 'touched — still verify semantics' : 'untouched — review candidate'
      const origin = doc.status === 'current' ? '' : `, ${doc.status}`
      lines.push(`  doc: ${doc.path} (${state}${origin})`)
    }
    if (owner.read.length > 0) lines.push(`  read: ${owner.read.join(', ')}`)
  }
  if (result.unmappedPaths.length > 0) {
    lines.push(`Unmapped changed paths (no declared owner): ${result.unmappedPaths.join(', ')}`)
  }
  return lines.join('\n')
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.help) {
    console.log(HELP)
    return 0
  }
  if (options.version) {
    console.log(`docs-context (doc-stewardship) ${VERSION}`)
    return 0
  }
  const root = resolve(options.root)
  if (!existsSync(root) || !statSync(root).isDirectory()) throw new UsageError(`root is not a directory: ${options.root}`)

  const needsRepoScan = options.check || options.manifests.some(sel => GLOB_META.test(sel))
  const repoFiles = needsRepoScan ? listRegularFiles(root) : []

  if (options.base !== undefined) {
    const { mergeBase, changedPaths } = collectWorkingTreeChanges(root, options.base)
    const baseResolved = resolveBaseManifests(root, mergeBase, options.manifests)
    const currResolved = resolveCurrentManifests(root, options.manifests, repoFiles, { allowMissing: true })
    for (const selector of options.manifests) {
      if (!currResolved.matchedSelectors.has(selector) && !baseResolved.matchedSelectors.has(selector)) {
        throw new UsageError(GLOB_META.test(selector)
          ? `--manifest glob matched no files at current or ${options.base}: ${selector}`
          : `manifest not found at current or ${options.base}: ${selector}`)
      }
    }
    const missing = findMissingTargets(root, currResolved.merged)
    if (missing.length > 0) {
      if (options.json) console.error(JSON.stringify({ ok: false, missingTargets: missing }, null, 2))
      else {
        console.error(`docs-context failed (${missing.length} missing declared target(s)):`)
        for (const item of missing) console.error(`  ${item}`)
      }
      return 1
    }
    const result = runDiff(root, currResolved.merged, baseResolved.merged, options.base, mergeBase, changedPaths, options.role)
    console.log(options.json ? JSON.stringify(result, null, 2) : formatDiffText(result))
    return 0
  }

  const { merged } = resolveCurrentManifests(root, options.manifests, repoFiles)
  const missing = findMissingTargets(root, merged)
  if (missing.length > 0) {
    if (options.json) console.error(JSON.stringify({ ok: false, missingTargets: missing }, null, 2))
    else {
      console.error(`docs-context failed (${missing.length} missing declared target(s)):`)
      for (const item of missing) console.error(`  ${item}`)
    }
    return 1
  }

  if (options.check) {
    const coverage = []
    for (const owner of merged.owners) {
      const count = repoFiles.filter(file => ownerMatches(owner, file)).length
      if (count === 0 && !owner.allowEmpty) {
        throw new UsageError(`${owner.manifest} (${owner.id}): owner paths match zero files under ${root}; fix paths or set "allowEmpty": true`)
      }
      coverage.push({ id: owner.id, manifest: owner.manifest, matchedFiles: count, allowEmpty: owner.allowEmpty })
    }
    if (options.json) console.log(JSON.stringify({ ok: true, manifests: merged.manifests, owners: coverage }, null, 2))
    else {
      console.log(`docs-context: ${merged.owners.length} owner(s) across ${merged.manifests.length} manifest(s) valid.`)
      for (const row of coverage) {
        const note = row.allowEmpty ? ' (allowEmpty)' : ''
        console.log(`  ${row.id}: ${row.matchedFiles} file(s)${note}`)
      }
    }
    return 0
  }

  const result = computeDeclaredContext(root, merged, options.context, options.role)
  console.log(options.json ? JSON.stringify(result, null, 2) : formatContextText(result))
  return 0
}

try {
  process.exitCode = main()
} catch (error) {
  if (error instanceof UsageError) {
    console.error(`docs-context: ${error.message}\nRun with --help for usage.`)
    process.exitCode = 2
  } else throw error
}
