import { ArrowRightIcon } from '@primer/octicons-react'
import { Link } from '@primer/react'
import type { ReactNode } from 'react'
import css from './KpiDeck.module.css'

export type KpiTone = 'default' | 'ok' | 'warn' | 'danger' | 'accent'

export interface KpiItem {
  key: string
  label: ReactNode
  value: ReactNode
  icon?: ReactNode
  tone?: KpiTone
  active?: boolean
  href?: string
  onClick?: () => void
  sub?: ReactNode
  progress?: ReactNode
}

const cx = (...parts: (string | false | undefined)[]) => parts.filter(Boolean).join(' ')

const toneClass: Readonly<Record<KpiTone, string | undefined>> = {
  default: undefined,
  ok: css.toneOk,
  warn: css.toneWarn,
  danger: css.toneDanger,
  accent: css.toneAccent,
}

function columnClass(count: number, columns?: 2 | 3 | 4): string {
  const n = columns ?? Math.min(Math.max(count, 2), 4)
  if (n === 2) return css.cols2 ?? ''
  if (n === 3) return css.cols3 ?? ''
  return css.cols4 ?? ''
}

function TileContent({ item, interactive }: { item: KpiItem; interactive: boolean }) {
  const tone = item.tone ?? 'default'
  return (
    <>
      <span className={css.head}>
        <span className={css.label}>{item.label}</span>
        {interactive && <ArrowRightIcon size={12} className={css.arrow} aria-hidden />}
      </span>
      <span className={cx(css.value, toneClass[tone])}>
        {item.icon}
        <span>{item.value}</span>
      </span>
      {item.progress && <span className={css.progress}>{item.progress}</span>}
      {item.sub && <span className={css.sub}>{item.sub}</span>}
    </>
  )
}

/**
 * KpiDeck 展示 2–4 列响应式平铺指标卡，支持只读、按钮筛选（aria-pressed）和链接跳转。
 */
export function KpiDeck({
  items,
  label,
  columns,
}: {
  items: readonly KpiItem[]
  label?: string
  columns?: 2 | 3 | 4
}) {
  if (items.length === 0) return null
  return (
    <div className={cx(css.deck, columnClass(items.length, columns))} role={label ? 'region' : undefined} aria-label={label}>
      {items.map((item) => {
        if (item.href) {
          return (
            <Link
              key={item.key}
              href={item.href}
              className={cx(css.tile, css.interactive, item.active && css.active)}
              aria-current={item.active ? 'page' : undefined}
            >
              <TileContent item={item} interactive />
            </Link>
          )
        }
        if (item.onClick) {
          return (
            <button
              key={item.key}
              type="button"
              className={cx(css.tile, css.interactive, item.active && css.active)}
              aria-pressed={Boolean(item.active)}
              onClick={item.onClick}
            >
              <TileContent item={item} interactive />
            </button>
          )
        }
        return (
          <div key={item.key} className={cx(css.tile, item.active && css.active)}>
            <TileContent item={item} interactive={false} />
          </div>
        )
      })}
    </div>
  )
}
