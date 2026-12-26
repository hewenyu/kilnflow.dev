#!/usr/bin/env node
// sustainable-engineering v1.4.0
/**
 * sync-governance: detect version/content drift and upgrade vendored governance scripts.
 *
 * Compares `.mjs` scripts copied into a downstream repository (`--target`, default
 * `scripts/governance`) against one or more canonical `--source` skill script directories
 * (default: the directory holding this script) by SHA-256 and line-2 version headers.
 * Zero dependencies; Node.js >= 24.
 *
 * Exit codes: 0 in sync (or upgraded with --apply), 1 drift detected (--check), 2 usage/config error.
 */

import { createHash } from 'node:crypto'
import { chmodSync, copyFileSync, existsSync, mkdirSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'

const VERSION = '1.4.0'
const HELP = `Usage: node sync-governance.mjs [--root <dir>] [--target <dir>] [--source <dir>]...
         [--check | --apply] [--all] [--add <script.mjs>]... [--allow-empty] [--json]

Detect drift in vendored governance scripts and upgrade them from canonical skill sources.

Options:
  --root <dir>         Downstream repository root (default: cwd).
  --target <dir>       Vendored script directory relative to --root (default: scripts/governance).
  --source <dir>       Source script directory (repeatable; default: directory of this script).
  --check              Compare target scripts against sources and exit 1 on drift (default).
  --apply              Copy outdated or requested scripts into --target (mode 0755).
  --all                Include every script present in --source directories, even if absent locally.
  --add <script.mjs>   Explicitly include a named script from --source (repeatable).
  --allow-empty        Exit 0 when no vendored scripts match (default: exit 2).
  --json               Emit machine-readable JSON.
  --version            Print the version.
  -h, --help           Show this help.

Exit codes: 0 in sync or upgraded, 1 drift detected (--check), 2 usage, config, or environment error.`

class UsageError extends Error {}

function parseArgs(argv) {
  const options = {
    root: process.cwd(),
    target: 'scripts/governance',
    sources: [],
    mode: 'check',
    all: false,
    add: [],
    allowEmpty: false,
    json: false,
    help: false,
    version: false,
  }
  let explicitMode = false
  const setMode = (mode) => {
    if (explicitMode && options.mode !== mode) throw new UsageError(`choose one mode: --check or --apply`)
    explicitMode = true
    options.mode = mode
  }
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (arg === '-h' || arg === '--help') options.help = true
    else if (arg === '--version') options.version = true
    else if (arg === '--check') setMode('check')
    else if (arg === '--apply') setMode('apply')
    else if (arg === '--all') options.all = true
    else if (arg === '--allow-empty') options.allowEmpty = true
    else if (arg === '--json') options.json = true
    else if (['--root', '--target', '--source', '--add'].includes(arg)) {
      const value = argv[++i]
      if (value === undefined || value.startsWith('-')) throw new UsageError(`${arg} requires a value`)
      if (arg === '--root') options.root = value
      else if (arg === '--target') options.target = value
      else if (arg === '--source') options.sources.push(value)
      else if (arg === '--add') options.add.push(value)
    } else throw new UsageError(`unknown argument: ${arg}`)
  }
  return options
}

function validateTarget(target) {
  if (!target || isAbsolute(target) || target.startsWith('/') || target.includes('\\')) {
    throw new UsageError(`--target must be a relative forward-slash path inside --root, got ${JSON.stringify(target)}`)
  }
  const parts = target.split('/')
  if (parts.includes('..')) throw new UsageError(`--target must stay inside --root, got ${JSON.stringify(target)}`)
  const canonical = parts.filter(part => part.length > 0 && part !== '.').join('/')
  if (!canonical) throw new UsageError(`--target is invalid: ${JSON.stringify(target)}`)
  return canonical
}

function inspectScript(filePath) {
  const bytes = readFileSync(filePath)
  const hash = createHash('sha256').update(bytes).digest('hex')
  const secondLine = bytes.toString('utf8').split(/\r?\n/u)[1] ?? ''
  const match = /^\/\/\s+(\S+)\s+v(\d+\.\d+\.\d+)\s*$/u.exec(secondLine)
  return {
    hash,
    skill: match ? match[1] : null,
    version: match ? match[2] : null,
  }
}

function loadSources(sourceDirs) {
  const catalog = new Map()
  for (const rawDir of sourceDirs) {
    const dir = resolve(rawDir)
    if (!existsSync(dir) || !statSync(dir).isDirectory()) {
      throw new UsageError(`source directory not found: ${rawDir}`)
    }
    const entries = readdirSync(dir, { withFileTypes: true })
      .filter(entry => entry.isFile() && entry.name.endsWith('.mjs'))
      .sort((a, b) => a.name.localeCompare(b.name))
    for (const entry of entries) {
      const fullPath = join(dir, entry.name)
      const meta = inspectScript(fullPath)
      const prev = catalog.get(entry.name)
      if (prev && prev.hash !== meta.hash) {
        throw new UsageError(`conflicting source definitions for ${entry.name}: ${prev.sourcePath} vs ${fullPath}`)
      }
      catalog.set(entry.name, { name: entry.name, sourcePath: fullPath, ...meta })
    }
  }
  return catalog
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.help) {
    console.log(HELP)
    return 0
  }
  if (options.version) {
    console.log(`sync-governance (sustainable-engineering) ${VERSION}`)
    return 0
  }
  const root = resolve(options.root)
  if (!existsSync(root) || !statSync(root).isDirectory()) {
    throw new UsageError(`root is not a directory: ${options.root}`)
  }
  const targetRel = validateTarget(options.target)
  const targetAbs = resolve(root, targetRel)
  const sourceDirs = options.sources.length > 0 ? options.sources : [dirname(fileURLToPath(import.meta.url))]
  const catalog = loadSources(sourceDirs)
  if (catalog.size === 0) throw new UsageError('no .mjs scripts found in source directory(ies)')

  for (const name of options.add) {
    if (!catalog.has(name)) throw new UsageError(`unknown --add script: ${name}`)
  }

  const targetExists = existsSync(targetAbs) && statSync(targetAbs).isDirectory()
  const existingNames = targetExists
    ? new Set(readdirSync(targetAbs, { withFileTypes: true }).filter(e => e.isFile() && e.name.endsWith('.mjs')).map(e => e.name))
    : new Set()

  const selected = new Set(options.add)
  for (const name of catalog.keys()) {
    if (options.all || existingNames.has(name)) selected.add(name)
  }
  const ordered = [...selected].sort()

  if (ordered.length === 0) {
    if (options.allowEmpty) {
      const payload = { mode: options.mode, target: targetRel, checked: 0, drifted: [], updated: [], ok: true }
      console.log(options.json ? JSON.stringify(payload, null, 2) : `sync-governance: no matching vendored scripts in ${targetRel} (--allow-empty).`)
      return 0
    }
    throw new UsageError(`no matching governance scripts in ${targetRel}; pass --all, --add <script.mjs>, or --allow-empty`)
  }

  const drifted = []
  const inSync = []
  const updated = []

  for (const name of ordered) {
    const src = catalog.get(name)
    const dest = join(targetAbs, name)
    if (!existsSync(dest)) {
      if (options.mode === 'apply') {
        mkdirSync(targetAbs, { recursive: true })
        copyFileSync(src.sourcePath, dest)
        chmodSync(dest, 0o755)
        updated.push({ script: name, action: 'added', sourceVersion: src.version })
      } else {
        drifted.push({ script: name, status: 'missing', targetVersion: null, sourceVersion: src.version })
      }
      continue
    }
    const dstMeta = inspectScript(dest)
    if (dstMeta.hash === src.hash) {
      inSync.push(name)
      continue
    }
    if (options.mode === 'apply') {
      copyFileSync(src.sourcePath, dest)
      chmodSync(dest, 0o755)
      updated.push({ script: name, action: 'updated', targetVersion: dstMeta.version, sourceVersion: src.version })
    } else {
      drifted.push({
        script: name,
        status: dstMeta.version && src.version && dstMeta.version !== src.version ? 'outdated' : 'modified',
        targetVersion: dstMeta.version,
        sourceVersion: src.version,
      })
    }
  }

  const ok = drifted.length === 0
  const payload = {
    mode: options.mode,
    target: relative(root, targetAbs).split(sep).join('/') || '.',
    checked: ordered.length,
    inSync,
    drifted,
    updated,
    ok,
  }
  if (options.json) {
    console.log(JSON.stringify(payload, null, 2))
  } else if (options.mode === 'apply') {
    if (updated.length === 0) {
      console.log(`sync-governance: ${inSync.length} script(s) already in sync in ${targetRel}.`)
    } else {
      console.log(`sync-governance: synced ${updated.length} script(s) into ${targetRel}:`)
      for (const item of updated) {
        const from = item.targetVersion ? `v${item.targetVersion}` : item.action
        console.log(`  ${item.script}: ${from} -> ${item.sourceVersion ? `v${item.sourceVersion}` : 'source'}`)
      }
    }
  } else if (!ok) {
    console.error(`sync-governance: ${drifted.length} drifted script(s) in ${targetRel}:`)
    for (const item of drifted) {
      const dstLabel = item.status === 'missing'
        ? 'missing'
        : item.status === 'outdated'
          ? `v${item.targetVersion}`
          : `${item.targetVersion ? `v${item.targetVersion} (modified)` : 'modified'}`
      const srcLabel = item.sourceVersion ? `v${item.sourceVersion}` : 'source'
      console.error(`  ${item.script}: target ${dstLabel} != source ${srcLabel}`)
    }
  } else {
    console.log(`sync-governance: ${ordered.length} vendored script(s) in ${targetRel} match source.`)
  }
  return ok ? 0 : 1
}

try {
  process.exitCode = main()
} catch (error) {
  if (error instanceof UsageError) {
    console.error(`sync-governance: ${error.message}\nRun with --help for usage.`)
    process.exitCode = 2
  } else throw error
}
