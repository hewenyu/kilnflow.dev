import { CopyButton } from './CopyButton'
import css from './CodeSnippet.module.css'

/** CodeSnippet 展示等宽代码块，右上角内置一键复制按钮。 */
export function CodeSnippet({
  code,
  copyLabel,
  className,
}: {
  code: string
  copyLabel?: string
  className?: string
}) {
  return (
    <div className={className ? `${css.wrap ?? ''} ${className}` : css.wrap}>
      <pre className={css.pre}>
        <code>{code}</code>
      </pre>
      <div className={css.copy}>
        <CopyButton value={code} label={copyLabel} />
      </div>
    </div>
  )
}
