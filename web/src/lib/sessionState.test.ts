import { act, renderHook } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { useSessionState } from './sessionState'

describe('useSessionState', () => {
  it('存储为空时返回初始值，更新后写入 sessionStorage 并在重新挂载后恢复', () => {
    const key = 'test.session.basic'
    const first = renderHook(() => useSessionState(key, 'all'))
    expect(first.result.current[0]).toBe('all')
    expect(window.sessionStorage.getItem(key)).toBeNull()

    act(() => {
      first.result.current[1]('failed')
    })
    expect(first.result.current[0]).toBe('failed')
    expect(window.sessionStorage.getItem(key)).toBe(JSON.stringify('failed'))
    first.unmount()

    const second = renderHook(() => useSessionState(key, 'all'))
    expect(second.result.current[0]).toBe('failed')
  })

  it('支持函数式更新并连续累加', () => {
    const key = 'test.session.updater'
    const { result } = renderHook(() => useSessionState(key, 1))
    act(() => {
      result.current[1]((prev) => prev + 1)
      result.current[1]((prev) => prev + 2)
    })
    expect(result.current[0]).toBe(4)
    expect(window.sessionStorage.getItem(key)).toBe('4')
  })

  it('支持自定义 parse 校验，非法值或损坏 JSON 回退到 initial', () => {
    const key = 'test.session.parse'
    type Mode = 'all' | 'active' | 'failed'
    const parseMode = (raw: unknown): Mode | null => (raw === 'all' || raw === 'active' || raw === 'failed' ? raw : null)

    window.sessionStorage.setItem(key, JSON.stringify('bogus'))
    const invalid = renderHook(() => useSessionState<Mode>(key, 'all', parseMode))
    expect(invalid.result.current[0]).toBe('all')
    invalid.unmount()

    window.sessionStorage.setItem(key, '{corrupt json')
    const corrupt = renderHook(() => useSessionState<Mode>(key, 'all', parseMode))
    expect(corrupt.result.current[0]).toBe('all')
    corrupt.unmount()

    window.sessionStorage.setItem(key, JSON.stringify('active'))
    const valid = renderHook(() => useSessionState<Mode>(key, 'all', parseMode))
    expect(valid.result.current[0]).toBe('active')
  })

  it('未传 parse 时校验基础类型与对象形状，不匹配时回退', () => {
    const key = 'test.session.shape'
    window.sessionStorage.setItem(key, JSON.stringify({ query: 123, open: true }))
    const { result } = renderHook(() => useSessionState(key, { query: '', open: false }))
    expect(result.current[0]).toEqual({ query: '', open: false })
  })

  it('sessionStorage 读写抛错（隐私模式或配额满）时安全降级为内存状态', () => {
    const getSpy = vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError')
    })
    const setSpy = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('quota', 'QuotaExceededError')
    })

    const { result } = renderHook(() => useSessionState('test.session.blocked', false))
    expect(result.current[0]).toBe(false)
    act(() => {
      result.current[1](true)
    })
    expect(result.current[0]).toBe(true)
    expect(getSpy).toHaveBeenCalled()
    expect(setSpy).toHaveBeenCalled()
  })

  it('key 变化时读取新 key 的状态且不覆盖新 key 的原有值', () => {
    window.sessionStorage.setItem('test.session.k1', JSON.stringify('one'))
    window.sessionStorage.setItem('test.session.k2', JSON.stringify('two'))

    const { result, rerender } = renderHook(({ k }) => useSessionState(k, 'init'), {
      initialProps: { k: 'test.session.k1' },
    })
    expect(result.current[0]).toBe('one')

    rerender({ k: 'test.session.k2' })
    expect(result.current[0]).toBe('two')
    expect(window.sessionStorage.getItem('test.session.k2')).toBe(JSON.stringify('two'))
  })
})
