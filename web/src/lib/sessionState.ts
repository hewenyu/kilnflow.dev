import { useCallback, useEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react'

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function matchesInitialShape<T>(raw: unknown, initial: T): raw is T {
  if (initial === null) return raw === null
  if (typeof initial === 'string') return typeof raw === 'string'
  if (typeof initial === 'boolean') return typeof raw === 'boolean'
  if (typeof initial === 'number') return typeof raw === 'number' && Number.isFinite(raw)
  if (Array.isArray(initial)) {
    if (!Array.isArray(raw)) return false
    if (initial.length === 0) return true
    const sample: unknown = initial[0]
    return raw.every((item) => matchesInitialShape(item, sample))
  }
  if (isPlainObject(initial)) {
    if (!isPlainObject(raw)) return false
    for (const [k, sample] of Object.entries(initial)) {
      if (!Object.hasOwn(raw, k)) return false
      if (!matchesInitialShape(raw[k], sample)) return false
    }
    return true
  }
  return false
}

function isUpdater<T>(action: SetStateAction<T>): action is (prev: T) => T {
  return typeof action === 'function'
}

function readSessionState<T>(key: string, initial: T, parse?: (raw: unknown) => T | null): T {
  try {
    const raw = window.sessionStorage.getItem(key)
    if (raw === null) return initial
    const decoded: unknown = JSON.parse(raw)
    if (parse) {
      const parsed = parse(decoded)
      return parsed !== null ? parsed : initial
    }
    return matchesInitialShape(decoded, initial) ? decoded : initial
  } catch {
    return initial
  }
}

function writeSessionState(key: string, value: unknown): void {
  try {
    window.sessionStorage.setItem(key, JSON.stringify(value))
  } catch {
    // 隐私模式或配额不足时退化为内存状态
  }
}

/**
 * useSessionState 将页面 UI 状态持久化到 sessionStorage，跨 POST 重定向（view.seq 重挂载）保留筛选、标签页与折叠态。
 * 联合类型、可空类型或强约束对象请传入 parse 校验函数；存储不可用或 JSON 损坏时自动回退到 initial。
 */
export function useSessionState<T>(
  key: string,
  initial: T,
  parse?: (raw: unknown) => T | null,
): [T, Dispatch<SetStateAction<T>>] {
  const [entry, setEntry] = useState<{ key: string; value: T }>(() => ({
    key,
    value: readSessionState(key, initial, parse),
  }))

  const initialRef = useRef(initial)
  const parseRef = useRef(parse)
  useEffect(() => {
    initialRef.current = initial
    parseRef.current = parse
  }, [initial, parse])

  const current = entry.key === key ? entry.value : readSessionState(key, initial, parse)
  if (entry.key !== key) {
    setEntry({ key, value: current })
  }

  const setState: Dispatch<SetStateAction<T>> = useCallback(
    (action) => {
      setEntry((prev) => {
        const base = prev.key === key ? prev.value : readSessionState(key, initialRef.current, parseRef.current)
        const next = isUpdater(action) ? action(base) : action
        writeSessionState(key, next)
        return { key, value: next }
      })
    },
    [key],
  )

  return [current, setState]
}
