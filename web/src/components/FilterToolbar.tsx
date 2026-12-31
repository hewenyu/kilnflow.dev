import { SearchIcon, XIcon } from '@primer/octicons-react'
import { Button, CounterLabel, TextInput } from '@primer/react'
import type { ReactNode } from 'react'
import { useT } from '../i18n/locale'
import css from './FilterToolbar.module.css'

export type FilterPillTone = 'default' | 'accent' | 'ok' | 'warn' | 'danger'

export interface FilterPill<T extends string = string> {
  value: T
  label: string
  count?: number
  tone?: FilterPillTone
}

export interface FilterSearchProps {
  value: string
  onChange: (value: string) => void
  placeholder: string
  label?: string
}

const pillToneDot: Readonly<Record<Exclude<FilterPillTone, 'default'>, string | undefined>> = {
  ok: css.toneOk,
  warn: css.toneWarn,
  danger: css.toneDanger,
  accent: css.toneAccent,
}

/**
 * FilterToolbar 统一搜索框、分段状态胶囊筛选、下拉/分组插槽、自动更新提示与清空筛选按钮。
 */
export function FilterToolbar<T extends string = string>({
  search,
  pills,
  pillsLabel,
  activePill,
  onPillChange,
  children,
  liveSeconds,
  hasActiveFilters,
  onClear,
  clearLabel,
  label,
}: {
  search?: FilterSearchProps
  pills?: readonly FilterPill<T>[]
  pillsLabel?: string
  activePill?: T
  onPillChange?: (value: T) => void
  children?: ReactNode
  liveSeconds?: number
  hasActiveFilters?: boolean
  onClear?: () => void
  clearLabel?: string
  label?: string
}) {
  const t = useT()

  return (
    <div className={css.toolbar} role="region" aria-label={label ?? t('ui.filterToolbar')}>
      {search && (
        <div className={css.searchBox}>
          <TextInput
            size="small"
            block
            leadingVisual={SearchIcon}
            value={search.value}
            onChange={(e) => search.onChange(e.target.value)}
            placeholder={search.placeholder}
            aria-label={search.label ?? search.placeholder}
            trailingAction={
              search.value ? (
                <TextInput.Action
                  onClick={() => search.onChange('')}
                  icon={XIcon}
                  aria-label={t('ui.clearSearch')}
                />
              ) : undefined
            }
          />
        </div>
      )}

      {pills && pills.length > 0 && onPillChange && (
        <div className={css.pills} role="group" aria-label={pillsLabel ?? t('ui.filterOptions')}>
          {pills.map((pill) => {
            const selected = activePill === pill.value
            const dotClass = !selected && pill.tone && pill.tone !== 'default' ? pillToneDot[pill.tone] : undefined
            return (
              <Button
                key={pill.value}
                type="button"
                size="small"
                variant={selected ? 'primary' : 'default'}
                aria-pressed={selected}
                onClick={() => onPillChange(pill.value)}
              >
                <span className={css.pillInner}>
                  {dotClass && <span className={`${css.toneDot ?? ''} ${dotClass}`} aria-hidden />}
                  <span>{pill.label}</span>
                  {pill.count !== undefined &&
                    (selected ? (
                      <span className={css.pillCount}>{pill.count}</span>
                    ) : (
                      <CounterLabel>{pill.count}</CounterLabel>
                    ))}
                </span>
              </Button>
            )
          })}
        </div>
      )}

      {children}

      {hasActiveFilters && onClear && (
        <Button type="button" size="small" variant="invisible" leadingVisual={XIcon} onClick={onClear}>
          {clearLabel ?? t('ui.clearFilters')}
        </Button>
      )}

      {liveSeconds !== undefined && liveSeconds > 0 && (
        <>
          <span className={css.spacer} />
          <span className={css.liveHint}>{t('ui.liveEvery', { seconds: liveSeconds })}</span>
        </>
      )}
    </div>
  )
}
