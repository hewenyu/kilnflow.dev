import { Dialog } from '@primer/react'
import type { ReactNode } from 'react'
import { useRefreshLock } from '../app/live'
import css from './InspectorDialog.module.css'

export interface InspectorItem {
  label: string
  value: ReactNode
  mono?: boolean
  fullWidth?: boolean
}

export interface InspectorSection {
  title: string
  items: readonly InspectorItem[]
}

/**
 * InspectorDialog 是统一的详情检查弹窗（Primer Dialog xlarge），打开时自动调用 useRefreshLock 暂停定时刷新。
 */
export function InspectorDialog({
  open,
  title,
  subtitle,
  onClose,
  sections,
  children,
  footer,
}: {
  open: boolean
  title: ReactNode
  subtitle?: ReactNode
  onClose: () => void
  sections?: readonly InspectorSection[]
  children?: ReactNode
  footer?: ReactNode
}) {
  useRefreshLock(open)
  if (!open) return null

  return (
    <Dialog title={title} subtitle={subtitle} onClose={onClose} width="xlarge">
      <div className={css.body}>
        {sections?.map((section, idx) => (
          <section key={`${section.title}-${idx}`} className={css.section}>
            <h3 className={css.heading}>{section.title}</h3>
            <dl className={css.grid}>
              {section.items.map((item, itemIdx) => (
                <div key={`${item.label}-${itemIdx}`} className={item.fullWidth ? css.full : undefined}>
                  <dt>{item.label}</dt>
                  <dd className={item.mono ? 'mono' : undefined}>{item.value}</dd>
                </div>
              ))}
            </dl>
          </section>
        ))}
        {children}
        {footer && <div className={css.footer}>{footer}</div>}
      </div>
    </Dialog>
  )
}
