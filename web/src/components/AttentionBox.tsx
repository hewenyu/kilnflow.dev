import { AlertFillIcon } from '@primer/octicons-react'
import { CounterLabel, Label } from '@primer/react'
import { useId, type ReactNode } from 'react'
import { Box, BoxFooter, BoxHeader, BoxRow } from './Box'
import css from './AttentionBox.module.css'

export type AttentionSeverity = 'danger' | 'attention'

export interface AttentionItem {
  key: string
  severity: AttentionSeverity
  badge: ReactNode
  title: ReactNode
  detail?: ReactNode
  action?: ReactNode
}

/**
 * AttentionBox 聚合需要立即处理的异常项；没有异常（items 为空）时返回 null，不占首屏空间。
 */
export function AttentionBox({
  title,
  count,
  tone,
  items,
  footer,
  id,
  level = 2,
}: {
  title: ReactNode
  count?: number
  tone?: AttentionSeverity
  items: readonly AttentionItem[]
  footer?: ReactNode
  id?: string
  level?: 2 | 3
}) {
  const headingId = useId()
  if (items.length === 0) return null

  const effectiveTone: AttentionSeverity =
    tone ?? (items.some((item) => item.severity === 'danger') ? 'danger' : 'attention')

  return (
    <Box
      as="section"
      id={id}
      aria-labelledby={headingId}
      className={effectiveTone === 'danger' ? css.boxDanger : css.boxAttention}
    >
      <BoxHeader
        id={headingId}
        level={level}
        title={
          <span className={css.headerTitle}>
            <AlertFillIcon
              size={16}
              className={effectiveTone === 'danger' ? css.iconDanger : css.iconAttention}
              aria-hidden
            />
            <span>{title}</span>
            <CounterLabel>{count ?? items.length}</CounterLabel>
          </span>
        }
      />
      {items.map((item) => (
        <BoxRow key={item.key} className={css.row}>
          <div className={css.main}>
            <div className={css.top}>
              <Label variant={item.severity === 'danger' ? 'danger' : 'attention'}>{item.badge}</Label>
              <span className={css.itemTitle}>{item.title}</span>
            </div>
            {item.detail && (
              <div className={item.severity === 'danger' ? css.detailDanger : css.detailAttention}>{item.detail}</div>
            )}
          </div>
          {item.action && <div className={css.action}>{item.action}</div>}
        </BoxRow>
      ))}
      {footer && <BoxFooter>{footer}</BoxFooter>}
    </Box>
  )
}
