import type { Icon } from '@primer/octicons-react'
import { Button } from '@primer/react'
import { Blankslate } from '@primer/react/experimental'
import type { ReactNode } from 'react'
import css from './EmptyState.module.css'

export type EmptyStateAction =
  | { label: string; href: string; onClick?: never }
  | {
      label: string
      onClick: () => void
      href?: never
      icon?: Icon
      disabled?: boolean
      variant?: 'primary' | 'default' | 'invisible' | 'danger'
    }

/**
 * EmptyState 是列表为空时的说明（GitHub 的 Blankslate）：图标、标题（不加句号）、一句说明和下一步。
 * 页头已经有同样的主要操作时不要再放 action；设置页中一组列表里的某一小类为空时用一行灰字（BoxRow），不用 EmptyState。
 */
export function EmptyState({
  icon: I,
  title,
  children,
  action,
  secondary,
  narrow = true,
  size = 'medium',
}: {
  icon?: Icon
  title: string
  children?: ReactNode
  action?: EmptyStateAction
  /** 次要的下一步（链接或按钮），例如"清空筛选"。 */
  secondary?: EmptyStateAction
  narrow?: boolean
  /** small 用于页面中并列的几个分区（总览），medium 用于整页的列表。 */
  size?: 'small' | 'medium'
}) {
  const buttonSize = size === 'small' ? 'small' : undefined

  return (
    <Blankslate narrow={narrow} size={size}>
      {I && (
        <Blankslate.Visual>
          <I size={24} />
        </Blankslate.Visual>
      )}
      <Blankslate.Heading as="h3">{title}</Blankslate.Heading>
      {children && <Blankslate.Description>{children}</Blankslate.Description>}
      {action &&
        (action.href !== undefined ? (
          <Blankslate.PrimaryAction href={action.href}>{action.label}</Blankslate.PrimaryAction>
        ) : (
          <div className={css.action}>
            <Button
              type="button"
              variant={action.variant ?? 'primary'}
              size={buttonSize}
              leadingVisual={action.icon}
              disabled={action.disabled}
              onClick={action.onClick}
            >
              {action.label}
            </Button>
          </div>
        ))}
      {secondary &&
        (secondary.href !== undefined ? (
          <Blankslate.SecondaryAction href={secondary.href}>{secondary.label}</Blankslate.SecondaryAction>
        ) : (
          <div className={css.action}>
            <Button
              type="button"
              variant={secondary.variant ?? 'invisible'}
              size={buttonSize}
              leadingVisual={secondary.icon}
              disabled={secondary.disabled}
              onClick={secondary.onClick}
            >
              {secondary.label}
            </Button>
          </div>
        ))}
    </Blankslate>
  )
}
