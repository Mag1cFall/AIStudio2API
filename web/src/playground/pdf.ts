import workerURL from './pdf-worker?worker&url'

// pdfThumbnail 把 PDF 地址的第一页按给定的 CSS 宽度画成图片，返回 PNG data URL
export async function pdfThumbnail(url: string, width: number): Promise<string> {
  const [{ GlobalWorkerOptions, getDocument }, response] = await Promise.all([
    import('pdfjs-dist'),
    fetch(url),
  ])
  if (!response.ok) throw new Error(`HTTP ${response.status}`)
  const data = new Uint8Array(await response.arrayBuffer())
  GlobalWorkerOptions.workerSrc = workerURL
  const task = getDocument({ data })
  try {
    const pdf = await task.promise
    const page = await pdf.getPage(1)
    const scale = (width * window.devicePixelRatio) / page.getViewport({ scale: 1 }).width
    const viewport = page.getViewport({ scale })
    const canvas = document.createElement('canvas')
    canvas.width = Math.ceil(viewport.width)
    canvas.height = Math.ceil(viewport.height)
    await page.render({ canvas, viewport, annotationMode: 0 }).promise
    return canvas.toDataURL('image/png')
  } finally {
    await task.destroy()
  }
}
