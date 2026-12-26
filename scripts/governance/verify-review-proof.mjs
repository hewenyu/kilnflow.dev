#!/usr/bin/env node
// adversarial-review v1.2.0
/**
 * verify-review-proof: deterministically validate read-only adversarial review claims.
 *
 * Captures and verifies repository worktree snapshots, checks every cited `file:line`, executes
 * Step 4/5 safety-fact and finding reproduction commands in an isolated temp TMPDIR, separates
 * refuted claims from proven ones, and fails if the repository is mutated during verification.
 * Zero dependencies; Node.js >= 24.
 *
 * Exit codes: 0 verified clean, 1 invalid citation, failed safetyFact, dirtied worktree, or
 * refuted claim (unless --drop-refuted), 2 usage, schema, or environment error.
 */

import { execFileSync, spawnSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import { existsSync, lstatSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { isAbsolute, join, relative, resolve, sep } from 'node:path'

const VERSION = '1.2.0'
const VALID_GRADES = new Set(['reproduced', 'verified', 'static lead'])
const HELP = `Usage: node verify-review-proof.mjs [--root <dir>] [--timeout-ms <n>] [--json]
         (--snapshot <out-file> | --verify-clean <snapshot-file> | --verify <claims.json>)
         [--check-snapshot <snapshot-file>] [--require-clean] [--drop-refuted] [--out <verified.json>]

Execute and verify adversarial review claims without mutating the repository under review.

Options:
  --root <dir>                     Repository root (default: cwd).
  --snapshot <out-file>            Save a pre-review snapshot outside --root and exit 0.
  --verify-clean <snapshot-file>   Verify the repository still matches <snapshot-file>.
  --verify <claims.json>           Validate citations, execute commands in isolated TMPDIR, and
                                   confirm the repository stays clean.
  --check-snapshot <snapshot-file> Compare final state against this pre-review snapshot (--verify).
  --require-clean                  Require git status --porcelain to be empty before and after (--verify).
  --drop-refuted                   Record refuted claims under dropped[] instead of failing exit 1.
  --out <verified.json>            Write verified JSON report outside --root (--verify).
  --timeout-ms <n>                 Per-command timeout in ms (default: 15000).
  --json                           Emit machine-readable JSON.
  --version                        Print the version.
  -h, --help                       Show this help.

Exit codes: 0 ok, 1 proof failure or worktree drift, 2 usage, schema, or environment error.`

class UsageError extends Error {}

function parsePositiveInt(value, flag) {
  if (value === undefined || !/^[1-9]\d*$/u.test(value)) {
    throw new UsageError(`${flag} requires a positive integer, got ${value === undefined ? 'nothing' : value}`)
  }
  const parsed = Number(value)
  if (!Number.isSafeInteger(parsed)) throw new UsageError(`${flag} exceeds safe integer range`)
  return parsed
}

function isOutsideRoot(root, filePath) {
  const rel = relative(resolve(root), resolve(filePath))
  return rel.startsWith('..') || isAbsolute(rel)
}

function parseArgs(argv) {
  const options = {
    root: process.cwd(),
    mode: undefined,
    snapshot: undefined,
    verifyClean: undefined,
    verify: undefined,
    checkSnapshot: undefined,
    requireClean: false,
    dropRefuted: false,
    out: undefined,
    timeoutMs: 15_000,
    json: false,
    help: false,
    version: false,
  }
  const setMode = (mode) => {
    if (options.mode !== undefined) throw new UsageError(`choose one mode: got --${options.mode} and --${mode}`)
    options.mode = mode
  }
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (arg === '-h' || arg === '--help') options.help = true
    else if (arg === '--version') options.version = true
    else if (arg === '--require-clean') options.requireClean = true
    else if (arg === '--drop-refuted') options.dropRefuted = true
    else if (arg === '--json') options.json = true
    else if (arg === '--timeout-ms') options.timeoutMs = parsePositiveInt(argv[++i], '--timeout-ms')
    else if (['--root', '--snapshot', '--verify-clean', '--verify', '--check-snapshot', '--out'].includes(arg)) {
      const value = argv[++i]
      if (value === undefined || value.startsWith('-')) {
        throw new UsageError(`${arg} requires a value${value?.startsWith('-') ? `, not an option: ${value}` : ''}`)
      }
      if (arg === '--root') options.root = value
      else if (arg === '--snapshot') {
        setMode('snapshot')
        options.snapshot = value
      } else if (arg === '--verify-clean') {
        setMode('verify-clean')
        options.verifyClean = value
      } else if (arg === '--verify') {
        setMode('verify')
        options.verify = value
      } else if (arg === '--check-snapshot') options.checkSnapshot = value
      else if (arg === '--out') options.out = value
    } else throw new UsageError(`unknown argument: ${arg}`)
  }
  if (options.help || options.version) return options
  if (options.mode === undefined) throw new UsageError('choose one mode: --snapshot, --verify-clean, or --verify')
  if (options.mode !== 'verify' && (options.checkSnapshot || options.requireClean || options.dropRefuted || options.out)) {
    throw new UsageError('--check-snapshot, --require-clean, --drop-refuted, and --out apply only with --verify')
  }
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

function git(root, args) {
  try {
    return execFileSync('git', args, { cwd: root, encoding: 'utf8', maxBuffer: 256 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'] })
  } catch (error) {
    if (error.code === 'ENOENT') throw new UsageError('git is not installed or not on PATH')
    throw new UsageError(`git ${args[0]} failed: ${String(error.stderr || error.message).trim()}`)
  }
}

function captureState(root) {
  const inGit = isGitWorkTree(root)
  const files = {}
  let paths
  if (inGit) {
    paths = [...new Set(git(root, ['ls-files', '--cached', '--others', '--exclude-standard', '-z']).split('\0').filter(Boolean))].sort()
  } else {
    paths = []
    const walk = (dir) => {
      for (const entry of readdirSync(dir, { withFileTypes: true })) {
        if (entry.name === '.git' || entry.name === 'node_modules') continue
        const full = join(dir, entry.name)
        if (entry.isDirectory()) walk(full)
        else if (entry.isFile()) paths.push(relative(root, full).split(sep).join('/'))
      }
    }
    walk(root)
    paths.sort()
  }
  for (const relPath of paths) {
    const abs = join(root, relPath)
    const stat = lstatSync(abs, { throwIfNoEntry: false })
    if (!stat?.isFile()) continue
    files[relPath] = createHash('sha256').update(readFileSync(abs)).digest('hex')
  }
  const gitStatus = inGit ? git(root, ['status', '--porcelain=v1', '-z']) : null
  return { root: resolve(root), files, gitStatus }
}

function diffStates(before, after) {
  const added = []
  const removed = []
  const modified = []
  const all = new Set([...Object.keys(before.files), ...Object.keys(after.files)])
  for (const path of [...all].sort()) {
    const prev = before.files[path]
    const curr = after.files[path]
    if (prev === undefined) added.push(path)
    else if (curr === undefined) removed.push(path)
    else if (prev !== curr) modified.push(path)
  }
  const statusChanged = before.gitStatus !== after.gitStatus
  return { added, removed, modified, statusChanged, clean: added.length === 0 && removed.length === 0 && modified.length === 0 && !statusChanged }
}

function validateExpectExit(value, where) {
  if (value === undefined) return
  if (value === 'nonzero') return
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new UsageError(`${where}.expectExit must be a non-negative integer or "nonzero"`)
  }
}

function validateClaims(raw) {
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) {
    throw new UsageError('claims JSON must be an object')
  }
  if (raw.intent !== undefined && typeof raw.intent !== 'string') {
    throw new UsageError('claims.intent must be a string')
  }
  if (raw.safetyFact !== undefined) {
    const sf = raw.safetyFact
    if (typeof sf !== 'object' || sf === null || Array.isArray(sf)) throw new UsageError('claims.safetyFact must be an object')
    if (typeof sf.claim !== 'string' || sf.claim.trim() === '') throw new UsageError('claims.safetyFact.claim must be a non-empty string')
    if (!Number.isSafeInteger(sf.proofStep) || sf.proofStep < 1 || sf.proofStep > 5) {
      throw new UsageError('claims.safetyFact.proofStep must be an integer from 1 to 5')
    }
    if (sf.proofStep >= 4 && (typeof sf.command !== 'string' || sf.command.trim() === '')) {
      throw new UsageError('claims.safetyFact.command is required when proofStep >= 4')
    }
    if (sf.command !== undefined && (typeof sf.command !== 'string' || sf.command.trim() === '')) {
      throw new UsageError('claims.safetyFact.command must be a non-empty string')
    }
    validateExpectExit(sf.expectExit, 'claims.safetyFact')
    if (sf.expectOutput !== undefined && typeof sf.expectOutput !== 'string') {
      throw new UsageError('claims.safetyFact.expectOutput must be a string')
    }
  }
  const findings = raw.findings ?? []
  if (!Array.isArray(findings)) throw new UsageError('claims.findings must be an array')
  for (const [idx, item] of findings.entries()) {
    const where = `claims.findings[${idx}]`
    if (typeof item !== 'object' || item === null || Array.isArray(item)) throw new UsageError(`${where} must be an object`)
    if (typeof item.title !== 'string' || item.title.trim() === '') throw new UsageError(`${where}.title must be a non-empty string`)
    if (!VALID_GRADES.has(item.grade)) throw new UsageError(`${where}.grade must be "reproduced", "verified", or "static lead"`)
    if (typeof item.file !== 'string' || item.file.length === 0 || isAbsolute(item.file) || item.file.includes('\\') || item.file.split('/').includes('..')) {
      throw new UsageError(`${where}.file must be a relative forward-slash path inside --root`)
    }
    if (!Number.isSafeInteger(item.line) || item.line < 1) throw new UsageError(`${where}.line must be a positive integer`)
    validateExpectExit(item.expectExit, where)
    if (item.expectOutput !== undefined && typeof item.expectOutput !== 'string') {
      throw new UsageError(`${where}.expectOutput must be a string`)
    }
    if (item.grade === 'static lead') {
      if (item.command !== undefined) throw new UsageError(`${where}: "static lead" findings must not include "command"`)
      if (typeof item.blockedBy !== 'string' || item.blockedBy.trim() === '') {
        throw new UsageError(`${where}: "static lead" findings must specify non-empty "blockedBy"`)
      }
    } else if (typeof item.command !== 'string' || item.command.trim() === '') {
      throw new UsageError(`${where}: "${item.grade}" findings require a non-empty "command"`)
    }
  }
  return { intent: raw.intent ?? null, safetyFact: raw.safetyFact ?? null, findings }
}

function matchesOutput(output, expectOutput) {
  if (expectOutput === undefined) return true
  const regexShape = /^\/(.+)\/([dgimsuvy]*)$/u.exec(expectOutput)
  if (regexShape) {
    try {
      return new RegExp(regexShape[1], regexShape[2]).test(output)
    } catch (error) {
      throw new UsageError(`invalid expectOutput regex ${JSON.stringify(expectOutput)}: ${error.message}`)
    }
  }
  return output.includes(expectOutput)
}

function exitMatches(status, expected) {
  if (expected === 'nonzero') return status !== 0 && status !== null
  return status === expected
}

function runProbe(root, command, timeoutMs) {
  const probeTmp = mkdtempSync(join(tmpdir(), 'adversarial-review-probe-'))
  try {
    const shell = process.platform === 'win32' ? 'cmd.exe' : '/bin/sh'
    const args = process.platform === 'win32' ? ['/d', '/s', '/c', command] : ['-c', command]
    const result = spawnSync(shell, args, {
      cwd: root,
      encoding: 'utf8',
      timeout: timeoutMs,
      maxBuffer: 16 * 1024 * 1024,
      env: { ...process.env, TMPDIR: probeTmp, TMP: probeTmp, TEMP: probeTmp },
    })
    return {
      exitCode: result.status,
      timedOut: result.error?.code === 'ETIMEDOUT',
      error: result.error?.message ?? null,
      output: `${result.stdout ?? ''}${result.stderr ?? ''}`,
    }
  } finally {
    rmSync(probeTmp, { recursive: true, force: true })
  }
}

function verifyCitation(root, relFile, line) {
  const abs = resolve(root, relFile)
  if (isOutsideRoot(root, abs) || !existsSync(abs) || !lstatSync(abs).isFile()) {
    return `missing file ${relFile}`
  }
  const lineCount = readFileSync(abs, 'utf8').split(/\r?\n/u).length
  if (line > lineCount) return `line ${line} exceeds ${relFile} length (${lineCount})`
  return null
}

function loadSnapshot(path) {
  const full = resolve(path)
  if (!existsSync(full)) throw new UsageError(`snapshot not found: ${path}`)
  let data
  try {
    data = JSON.parse(readFileSync(full, 'utf8'))
  } catch (error) {
    throw new UsageError(`cannot parse snapshot ${path}: ${error.message}`)
  }
  if (!data || typeof data.files !== 'object' || data.files === null) {
    throw new UsageError(`invalid snapshot schema: ${path}`)
  }
  return data
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.help) {
    console.log(HELP)
    return 0
  }
  if (options.version) {
    console.log(`verify-review-proof (adversarial-review) ${VERSION}`)
    return 0
  }
  const root = resolve(options.root)
  if (!existsSync(root) || !statSync(root).isDirectory()) throw new UsageError(`root is not a directory: ${options.root}`)

  if (options.mode === 'snapshot') {
    const outPath = resolve(options.snapshot)
    if (!isOutsideRoot(root, outPath)) throw new UsageError(`--snapshot file must be outside --root: ${options.snapshot}`)
    writeFileSync(outPath, `${JSON.stringify(captureState(root), null, 2)}\n`)
    console.log(`verify-review-proof: snapshot saved to ${outPath}`)
    return 0
  }

  if (options.mode === 'verify-clean') {
    const drift = diffStates(loadSnapshot(options.verifyClean), captureState(root))
    if (options.json) console.log(JSON.stringify({ ok: drift.clean, snapshotDrift: drift }, null, 2))
    else if (drift.clean) console.log('verify-review-proof: worktree matches snapshot.')
    else {
      console.error('verify-review-proof: worktree changed since snapshot:')
      for (const p of drift.added) console.error(`  added: ${p}`)
      for (const p of drift.removed) console.error(`  removed: ${p}`)
      for (const p of drift.modified) console.error(`  modified: ${p}`)
    }
    return drift.clean ? 0 : 1
  }

  if (options.out !== undefined && !isOutsideRoot(root, options.out)) {
    throw new UsageError(`--out file must be outside --root: ${options.out}`)
  }
  const claimsPath = resolve(options.verify)
  if (!existsSync(claimsPath)) throw new UsageError(`claims file not found: ${options.verify}`)
  let parsedClaims
  try {
    parsedClaims = JSON.parse(readFileSync(claimsPath, 'utf8'))
  } catch (error) {
    throw new UsageError(`cannot parse claims JSON ${options.verify}: ${error.message}`)
  }
  const claims = validateClaims(parsedClaims)
  const baseline = options.checkSnapshot ? loadSnapshot(options.checkSnapshot) : captureState(root)
  const preCleanFail = options.requireClean && isGitWorkTree(root) && baseline.gitStatus !== ''

  let safetyResult = null
  let safetyFailed = false
  if (claims.safetyFact) {
    const sf = claims.safetyFact
    if (sf.command) {
      const res = runProbe(root, sf.command, options.timeoutMs)
      const expected = sf.expectExit ?? 0
      const ok = !res.timedOut && !res.error && exitMatches(res.exitCode, expected) && matchesOutput(res.output, sf.expectOutput)
      if (!ok) safetyFailed = true
      safetyResult = { claim: sf.claim, proofStep: sf.proofStep, command: sf.command, expectedExit: expected, actualExit: res.exitCode, timedOut: res.timedOut, ok, outputExcerpt: res.output.trim().slice(0, 400) }
    } else {
      safetyResult = { claim: sf.claim, proofStep: sf.proofStep, ok: true, command: null }
    }
  }

  const verified = []
  const staticLeads = []
  const dropped = []
  const invalidCitations = []

  for (const item of claims.findings) {
    const citeError = verifyCitation(root, item.file, item.line)
    if (citeError) {
      invalidCitations.push({ title: item.title, file: item.file, line: item.line, reason: citeError })
      continue
    }
    if (item.grade === 'static lead') {
      staticLeads.push({ title: item.title, file: item.file, line: item.line, blockedBy: item.blockedBy })
      continue
    }
    const res = runProbe(root, item.command, options.timeoutMs)
    const expected = item.expectExit ?? (item.grade === 'reproduced' ? 'nonzero' : 0)
    const exitOk = !res.timedOut && !res.error && exitMatches(res.exitCode, expected)
    const outOk = exitOk && matchesOutput(res.output, item.expectOutput)
    if (outOk) {
      verified.push({ title: item.title, grade: item.grade, file: item.file, line: item.line, command: item.command, exitCode: res.exitCode, outputExcerpt: res.output.trim().slice(0, 400) })
    } else {
      dropped.push({
        title: item.title,
        grade: item.grade,
        file: item.file,
        line: item.line,
        command: item.command,
        expectedExit: expected,
        actualExit: res.exitCode,
        reason: res.timedOut ? 'command timed out' : !exitOk ? `exit ${res.exitCode} did not match expected ${expected}` : `output did not match ${JSON.stringify(item.expectOutput)}`,
      })
    }
  }

  const after = captureState(root)
  const drift = diffStates(baseline, after)
  const postCleanFail = options.requireClean && isGitWorkTree(root) && after.gitStatus !== ''
  const failed = preCleanFail || postCleanFail || !drift.clean || invalidCitations.length > 0 || safetyFailed || (!options.dropRefuted && dropped.length > 0)

  const report = {
    ok: !failed,
    intent: claims.intent,
    safetyFact: safetyResult,
    verified,
    staticLeads,
    dropped,
    invalidCitations,
    snapshotDrift: drift,
    requireCleanFailed: preCleanFail || postCleanFail,
  }
  if (options.out !== undefined) {
    writeFileSync(resolve(options.out), `${JSON.stringify(report, null, 2)}\n`)
  }
  if (options.json) {
    console.log(JSON.stringify(report, null, 2))
  } else if (failed) {
    console.error('verify-review-proof failed:')
    if (preCleanFail || postCleanFail) console.error('  worktree is not clean (--require-clean)')
    if (!drift.clean) {
      console.error(`  worktree mutated during verification (added: ${drift.added.length}, removed: ${drift.removed.length}, modified: ${drift.modified.length})`)
    }
    for (const c of invalidCitations) console.error(`  invalid citation: ${c.title} (${c.file}:${c.line}): ${c.reason}`)
    if (safetyFailed) console.error(`  safetyFact failed: ${safetyResult.claim} (exit ${safetyResult.actualExit})`)
    if (!options.dropRefuted) {
      for (const d of dropped) console.error(`  refuted claim: ${d.title} (${d.file}:${d.line}): ${d.reason}`)
    }
  } else {
    console.log(`verify-review-proof: ${verified.length} verified, ${staticLeads.length} static lead(s), ${dropped.length} dropped; worktree clean.`)
  }
  return failed ? 1 : 0
}

try {
  process.exitCode = main()
} catch (error) {
  if (error instanceof UsageError) {
    console.error(`verify-review-proof: ${error.message}\nRun with --help for usage.`)
    process.exitCode = 2
  } else throw error
}
