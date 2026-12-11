import type { RenderOptions } from 'beautiful-mermaid'

export interface MermaidRequest {
  id: number
  code: string
  options: RenderOptions
}

const scope = self as unknown as {
  document?: object
  onmessage: ((event: MessageEvent<MermaidRequest>) => void) | null
  postMessage(message: { id: number; svg: string }): void
}

// document 占位使 elkjs 加载页面内的同步布局器
scope.document = {}
// self 定义为可写的自有属性
Object.defineProperty(scope, 'self', { value: scope, writable: true, configurable: true })
// library 是在占位之后加载的 beautiful-mermaid
const library = import('beautiful-mermaid')

scope.onmessage = async (event) => {
  const { id, code, options } = event.data
  const { renderMermaidSVG } = await library
  try {
    scope.postMessage({ id, svg: renderMermaidSVG(code, options) })
  } catch {
    scope.postMessage({ id, svg: '' })
  }
}
