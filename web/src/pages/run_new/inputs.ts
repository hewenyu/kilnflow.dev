import { z } from 'zod'
import { fieldValue, formStateSchema, list, textSchema } from '../../lib/envelope'

export const workflowInputSchema = z.object({
  Name: z.string(),
  Description: z.string(),
  Type: z.string(),
  Default: z.string(),
  Required: z.boolean(),
  Options: list(z.string()),
})
export type WorkflowInput = z.infer<typeof workflowInputSchema>

export const dispatchWorkflowSchema = z.object({
  File: z.string(),
  Name: z.string(),
  Dispatchable: z.boolean(),
  ConfigError: z.string(),
  Inputs: list(workflowInputSchema),
})
export type DispatchWorkflow = z.infer<typeof dispatchWorkflowSchema>

export const repoPickerSchema = z.object({
  Repos: list(z.object({ FullName: z.string(), DefaultBranch: z.string(), Private: z.boolean(), Active: z.boolean() })),
  Query: z.string(),
  Page: z.number(),
  Pages: z.number(),
  Total: z.number(),
  PrevURL: z.string(),
  NextURL: z.string(),
})
export type RepoPicker = z.infer<typeof repoPickerSchema>

export const runNewDataSchema = z.object({
  Picker: repoPickerSchema.nullable(),
  Repo: z.string(),
  FromFilter: z.boolean(),
  DefaultBranch: z.string(),
  Target: z.object({ Ref: z.string(), SHA: z.string(), Workflows: list(dispatchWorkflowSchema) }).nullable(),
  Dispatchable: z.number(),
  TargetErr: textSchema,
  Form: formStateSchema,
  InputProblems: list(textSchema),
  Attempted: z.boolean(),
  RequestID: z.string(),
  ListURL: z.string(),
})
export type RunNewData = z.infer<typeof runNewDataSchema>

const inputNamePattern = /^[A-Za-z_][A-Za-z0-9_-]*$/

export interface ParsedInputs {
  values: Record<string, string>
  invalidLines: string[]
}

export function parseRawInputs(raw: string): ParsedInputs {
  const values: Record<string, string> = {}
  const invalidLines: string[] = []
  const seen = new Set<string>()

  for (const rawLine of raw.replaceAll('\r\n', '\n').split('\n')) {
    const line = rawLine.trim()
    if (!line) continue
    const eq = line.indexOf('=')
    if (eq < 0) {
      invalidLines.push(line)
      continue
    }
    const key = line.slice(0, eq).trim()
    const val = line.slice(eq + 1).trim()
    if (!key || !inputNamePattern.test(key) || seen.has(key)) {
      invalidLines.push(line)
      continue
    }
    seen.add(key)
    values[key] = val
  }

  return { values, invalidLines }
}

export function findWorkflow(workflows: readonly DispatchWorkflow[], name: string): DispatchWorkflow | null {
  if (!name) return null
  return (
    workflows.find((w) => w.File === name || w.File === `${name}.yml` || w.File === `${name}.yaml`) ?? null
  )
}

export function initialWorkflowSelection(data: RunNewData): string {
  const submitted = fieldValue(data.Form, 'workflow')
  const target = data.Target
  if (!target) return submitted
  const dispatchable = target.Workflows.filter((w) => w.Dispatchable)
  if (submitted) {
    const matched = findWorkflow(dispatchable, submitted)
    return matched ? matched.File : submitted
  }
  if (dispatchable.length === 1 && dispatchable[0]) {
    return dispatchable[0].File
  }
  return ''
}

export function initTypedValues(
  workflow: DispatchWorkflow,
  rawValues: Readonly<Record<string, string>>,
): Record<string, string> {
  const out: Record<string, string> = {}
  for (const inp of workflow.Inputs) {
    if (Object.hasOwn(rawValues, inp.Name)) {
      out[inp.Name] = rawValues[inp.Name] ?? ''
    } else if (inp.Default !== '') {
      out[inp.Name] = inp.Default
    } else if (inp.Type === 'boolean') {
      out[inp.Name] = 'false'
    } else {
      out[inp.Name] = ''
    }
  }
  return out
}

export function hasUnparseableInputs(workflow: DispatchWorkflow, rawText: string): boolean {
  if (!rawText.trim()) return false
  const parsed = parseRawInputs(rawText)
  if (parsed.invalidLines.length > 0) return true
  const declared = new Set(workflow.Inputs.map((i) => i.Name))
  for (const key of Object.keys(parsed.values)) {
    if (!declared.has(key)) return true
  }
  return false
}

export function serializeTypedInputs(
  workflow: DispatchWorkflow,
  values: Readonly<Record<string, string>>,
): string {
  const lines: string[] = []
  for (const inp of workflow.Inputs) {
    const raw = values[inp.Name] ?? ''
    if (inp.Type === 'boolean') {
      lines.push(`${inp.Name}=${raw.toLowerCase() === 'true' ? 'true' : 'false'}`)
    } else if (raw !== '') {
      lines.push(`${inp.Name}=${raw}`)
    }
  }
  return lines.join('\n')
}
