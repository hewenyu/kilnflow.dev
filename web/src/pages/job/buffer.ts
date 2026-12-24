import { maxChars, stripAnsi, type Match } from './log'

// 直接操作 DOM 避免万行日志触发 React 重渲染；行号由 CSS 计数器维护。

export const lineClass = 'kiln-log-line'

export class LogBuffer {
  private pending = ''
  private texts: string[] = []
  private nodes: Text[] = []
  private hasOpenLine = false
  private chars = 0
  private dropped = 0

  constructor(
    private readonly root: HTMLElement,
    private readonly limit = maxChars,
  ) {}

  get shown(): number {
    return this.chars
  }

  get lines(): readonly string[] {
    return this.texts
  }

  get lineCount(): number {
    return this.dropped + this.texts.length
  }

  get truncated(): boolean {
    return this.dropped > 0
  }

  append(chunk: string): boolean {
    const r = stripAnsi(this.pending, chunk)
    this.pending = r.pending
    const text = r.text
    if (!text) return false
    const segs = text.split('\n')
    const doc = this.root.ownerDocument
    const frag = doc.createDocumentFragment()
    segs.forEach((seg, i) => {
      if (i === 0 && this.hasOpenLine) {
        const last = this.texts.length - 1
        this.texts[last] = (this.texts[last] ?? '') + seg
        this.nodes[last]?.appendData(seg)
        return
      }
      if (i === segs.length - 1 && seg === '') return
      const line = doc.createElement('div')
      line.className = lineClass
      const node = doc.createTextNode(seg)
      line.append(node)
      frag.append(line)
      this.texts.push(seg)
      this.nodes.push(node)
    })
    this.root.append(frag)
    this.hasOpenLine = !text.endsWith('\n')
    this.chars += text.length
    return true
  }

  /** 与 append 分离，以便调用方在两步间量出追加后的高度并修正滚动位置。 */
  trim(): number {
    let n = 0
    while (this.chars > this.limit && this.texts.length - n > 1) {
      this.chars -= (this.texts[n] ?? '').length + 1
      n++
    }
    if (n === 0) return 0
    for (let i = 0; i < n; i++) this.root.firstChild?.remove()
    this.texts.splice(0, n)
    this.nodes.splice(0, n)
    this.dropped += n
    this.root.style.counterReset = `kiln-line ${this.dropped}`
    return n
  }

  clear(): void {
    this.root.replaceChildren()
    this.root.style.counterReset = ''
    this.pending = ''
    this.texts = []
    this.nodes = []
    this.hasOpenLine = false
    this.chars = 0
    this.dropped = 0
  }

  range(m: Match): Range | null {
    const node = this.nodes[m.line]
    if (!node) return null
    const r = this.root.ownerDocument.createRange()
    r.setStart(node, m.start)
    r.setEnd(node, m.start + m.length)
    return r
  }
}
