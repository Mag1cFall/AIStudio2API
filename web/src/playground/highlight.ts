let worker: Worker | undefined
let nextID = 0
const pending = new Map<number, (html: string) => void>()

export function highlightCode(code: string, language: string): Promise<string> {
  if (!worker) {
    worker = new Worker(new URL('./highlight-worker.ts', import.meta.url), { type: 'module' })
    worker.onmessage = (event: MessageEvent<{ id: number; html: string }>) => {
      pending.get(event.data.id)?.(event.data.html)
      pending.delete(event.data.id)
    }
  }
  const id = ++nextID
  return new Promise((resolve) => {
    pending.set(id, resolve)
    worker!.postMessage({ id, code, language })
  })
}

const chunkLines = 8
const tagOrNewline = /<span\b[^>]*>|<\/span>|\n/g

// splitHighlighted 把高亮 HTML 按行切成块，只在没有未闭合标签且有可见文字的行末切开，块之间的换行由块元素承担
export function splitHighlighted(html: string): string[] {
  const blocks: string[] = []
  let depth = 0
  let lines = 0
  let start = 0
  let lineStart = 0
  for (const match of html.matchAll(tagOrNewline)) {
    const token = match[0]
    if (token === '</span>') depth--
    else if (token !== '\n') depth++
    else {
      const line = html.slice(lineStart, match.index).replace(/<[^>]*>/g, '')
      if (++lines >= chunkLines && depth === 0 && /\S/.test(line)) {
        blocks.push(html.slice(start, match.index))
        start = match.index + 1
        lines = 0
      }
      lineStart = match.index + 1
    }
  }
  blocks.push(html.slice(start))
  return blocks
}
