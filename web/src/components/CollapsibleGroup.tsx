import { ChevronDownIcon, ChevronRightIcon } from '@primer/octicons-react'
import { CounterLabel } from '@primer/react'
import { useId, useState, type ReactNode } from 'react'
import { useT } from '../i18n/locale'
import { Box } from './Box'
import css from './CollapsibleGroup.module.css'

const cx = (...parts: (string | false | undefined)[]) => parts.filter(Boolean).join(' ')

/**
 * CollapsibleGroup 是可折叠的 Box 分组：浅灰标题栏支持计数、右侧摘要、状态芯片与独立操作按钮。
 */
export function CollapsibleGroup({
  title,
  count,
  summary,
  chips,
  headerActions,
  open,
  onToggle,
  children,
  className,
  label,
}: {
  title: ReactNode
  count?: number
  summary?: ReactNode
  chips?: ReactNode
  headerActions?: ReactNode
  open: boolean
  onToggle: () => void
  children: ReactNode
  className?: string
  label?: string
}) {
  const panelId = useId()
  return (
    <Box as="section" aria-label={label} className={className}>
      <div className={cx(css.header, open && css.headerOpen)}>
        <button
          type="button"
          className={css.toggle}
          aria-expanded={open}
          aria-controls={panelId}
          onClick={onToggle}
        >
          <span className={css.titleGroup}>
            {open ? <ChevronDownIcon size={16} aria-hidden /> : <ChevronRightIcon size={16} aria-hidden />}
            <span className={css.title}>{title}</span>
            {count !== undefined && <CounterLabel>{count}</CounterLabel>}
          </span>
          {(summary || chips) && (
            <span className={css.meta}>
              {summary && <span className={css.summary}>{summary}</span>}
              {chips && <span className={css.chips}>{chips}</span>}
            </span>
          )}
        </button>
        {headerActions && <div className={css.headerActions}>{headerActions}</div>}
      </div>
      {open && (
        <div id={panelId} className={css.body}>
          {children}
        </div>
      )}
    </Box>
  )
}

export interface DisclosureFact {
  label: ReactNode
  value: ReactNode
  mono?: boolean
}

/**
 * DisclosurePanel 是行内展开详情面板：支持受控与非受控模式，可渲染结构化键值事实和自定义内容。
 */
export function DisclosurePanel({
  label,
  openLabel,
  open: controlledOpen,
  defaultOpen = false,
  onToggle,
  items,
  children,
  className,
}: {
  label?: string
  openLabel?: string
  open?: boolean
  defaultOpen?: boolean
  onToggle?: (next: boolean) => void
  items?: readonly DisclosureFact[]
  children?: ReactNode
  className?: string
}) {
  const t = useT()
  const panelId = useId()
  const [uncontrolledOpen, setUncontrolledOpen] = useState(defaultOpen)
  const isOpen = controlledOpen ?? uncontrolledOpen

  const handleToggle = () => {
    const next = !isOpen
    if (controlledOpen === undefined) setUncontrolledOpen(next)
    onToggle?.(next)
  }

  const toggleText = isOpen ? (openLabel ?? label ?? t('ui.hideDetails')) : (label ?? t('ui.showDetails'))

  return (
    <div className={cx(css.disclosure, className)}>
      <button
        type="button"
        className={css.disclosureToggle}
        aria-expanded={isOpen}
        aria-controls={panelId}
        onClick={handleToggle}
      >
        {isOpen ? <ChevronDownIcon size={14} aria-hidden /> : <ChevronRightIcon size={14} aria-hidden />}
        <span>{toggleText}</span>
      </button>
      {isOpen && (
        <div id={panelId} className={css.disclosureBody}>
          {items && items.length > 0 && (
            <dl className={css.facts}>
              {items.map((item, idx) => (
                <div key={idx}>
                  <dt>{item.label}</dt>
                  <dd className={item.mono ? 'mono' : undefined}>{item.value}</dd>
                </div>
              ))}
            </dl>
          )}
          {children && <div className={css.disclosureExtra}>{children}</div>}
        </div>
      )}
    </div>
  )
}
