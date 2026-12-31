import type { Icon } from '@primer/octicons-react'
import { CounterLabel } from '@primer/react'
import { useRef, type KeyboardEvent, type ReactNode } from 'react'
import { useT } from '../i18n/locale'
import css from './SubTabs.module.css'

export interface SubTabItem<T extends string = string> {
  id: T
  label: string
  icon?: Icon
  count?: number
  alertTone?: 'danger' | 'attention'
  controls?: string
}

/**
 * SubTabs 是页内无障碍下划线标签栏（role="tablist"），支持方向键 / Home / End 键盘导航、计数徽标与异常状态点。
 */
export function SubTabs<T extends string>({
  tabs,
  active,
  onChange,
  label,
  trailing,
  idPrefix,
}: {
  tabs: readonly SubTabItem<T>[]
  active: T
  onChange: (id: T) => void
  label: string
  trailing?: ReactNode
  idPrefix?: string
}) {
  const t = useT()
  const btnRefs = useRef<Map<T, HTMLButtonElement>>(new Map())

  const onKeyDown = (e: KeyboardEvent<HTMLButtonElement>, idx: number) => {
    if (tabs.length === 0) return
    let nextIdx = -1
    if (e.key === 'ArrowRight') nextIdx = (idx + 1) % tabs.length
    else if (e.key === 'ArrowLeft') nextIdx = (idx - 1 + tabs.length) % tabs.length
    else if (e.key === 'Home') nextIdx = 0
    else if (e.key === 'End') nextIdx = tabs.length - 1
    if (nextIdx < 0) return

    e.preventDefault()
    const next = tabs[nextIdx]
    if (!next) return
    onChange(next.id)
    btnRefs.current.get(next.id)?.focus()
  }

  const hasActive = tabs.some((tab) => tab.id === active)

  return (
    <div className={css.bar}>
      <div className={css.tabList} role="tablist" aria-label={label}>
        {tabs.map((tab, idx) => {
          const TabIcon = tab.icon
          const selected = active === tab.id
          return (
            <button
              key={tab.id}
              ref={(el) => {
                if (el) btnRefs.current.set(tab.id, el)
                else btnRefs.current.delete(tab.id)
              }}
              id={idPrefix ? `${idPrefix}-tab-${tab.id}` : undefined}
              type="button"
              role="tab"
              aria-selected={selected}
              aria-controls={tab.controls ?? (idPrefix ? `${idPrefix}-panel-${tab.id}` : undefined)}
              tabIndex={selected || (!hasActive && idx === 0) ? 0 : -1}
              className={`${css.tab ?? ''} ${selected ? (css.active ?? '') : ''}`}
              onClick={() => onChange(tab.id)}
              onKeyDown={(e) => onKeyDown(e, idx)}
            >
              {TabIcon && <TabIcon size={16} aria-hidden />}
              <span>{tab.label}</span>
              {tab.count !== undefined && <CounterLabel>{tab.count}</CounterLabel>}
              {tab.alertTone && (
                <span
                  role="img"
                  className={`${css.dot ?? ''} ${tab.alertTone === 'danger' ? (css.dotDanger ?? '') : (css.dotAttention ?? '')}`}
                  aria-label={t('ui.tabHasAttention')}
                />
              )}
            </button>
          )
        })}
      </div>
      {trailing && <div className={css.trailing}>{trailing}</div>}
    </div>
  )
}
