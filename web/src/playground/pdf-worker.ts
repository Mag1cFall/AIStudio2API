// 仅引入经 pdfjsSlim 裁剪后的 PDF.js worker 入口，供 pdfThumbnail 在独立 Worker 中解码首帧
import 'pdfjs-dist/build/pdf.worker.mjs'
