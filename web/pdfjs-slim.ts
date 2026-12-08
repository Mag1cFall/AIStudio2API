import type { Plugin } from 'vite-plus'

// mainDrop 是 pdf.mjs 中渲染第一页缩略图不需要的交互层、编辑器、网络流与 Node 适配模块
const mainDrop = [
  '/src/display/editor/',
  '/src/display/annotation_layer.js',
  '/src/display/draw_layer.js',
  '/src/display/text_layer.js',
  '/src/display/text_layer_images.js',
  '/src/display/xfa_layer.js',
  '/src/display/xfa_text.js',
  '/src/display/touch_manager.js',
  '/src/display/annotation_storage.js',
  '/src/display/renderer_worker_proxy.js',
  '/src/display/webgpu.js',
  '/src/display/svg_factory.js',
  '/src/shared/scripting_utils.js',
  '/src/display/node_stream.js',
  '/src/display/node_utils.js',
  '/src/display/network.js',
  '/src/display/fetch_stream.js',
  '/src/display/transport_stream.js',
  '/src/display/content_disposition.js',
  '/src/display/network_utils.js',
  '/src/display/dom_utils.js',
  '/src/pdf.js',
]

const mainStub = `
const isDataScheme = (u) => typeof u === 'string' && /^data:/i.test(u.trim());
const isValidFetchUrl = () => false;
const SerializableEmpty = { map: null, hash: '', transfer: [] };
class AnnotationStorage { size = 0; get serializable() { return SerializableEmpty; } get modifiedIds() { return { ids: new Set(), hash: '' }; } resetModified() {} }
class PrintAnnotationStorage {}
const initGPU = () => null, isGPUReady = () => false, loadMeshShader = () => {}, drawMeshWithGPU = () => null;
const NodeFilterFactory = null, NodeCanvasFactory = null, NodeBinaryDataFactory = null;
const PDFFetchStream = null, PDFDataTransportStream = null, PDFNetworkStream = null, PDFNodeStream = null;
const RendererWorker = { create: () => null };
const TextLayer = { cleanup() {} };
const XfaText = { textContent: () => null };
`

// workerDrop 是 pdf.worker.mjs 中渲染首帧缩略图不需要的 XFA、编辑器、批注、结构树、Brotli 与 WASM PostScript 编译模块
const workerDrop = [
  '/src/core/xfa/',
  '/src/core/xfa_fonts.js',
  '/src/core/calibri_factors.js',
  '/src/core/helvetica_factors.js',
  '/src/core/liberationsans_widths.js',
  '/src/core/myriadpro_factors.js',
  '/src/core/segoeui_factors.js',
  '/src/core/editor/',
  '/src/core/writer.js',
  '/external/brotli/decode.js',
  '/src/core/brotli_stream.js',
  '/src/core/annotation.js',
  '/src/core/default_appearance.js',
  '/src/shared/scripting_utils.js',
  '/src/core/struct_tree.js',
  '/src/core/xml_parser.js',
  '/src/core/metadata_parser.js',
  '/src/core/dataset_reader.js',
  '/src/core/sound.js',
  '/src/core/postscript/wasm_compiler.js',
  '/src/core/worker_stream.js',
]

const workerStub = `
class BrotliStream { constructor() { throw new Error('BrotliStream unsupported'); } }
const getXfaFontName = () => null, getXfaFontDict = () => null;
const buildPostScriptWasmFunction = () => null;
class MetadataParser { constructor() { this.serializable = { parsedData: new Map(), rawData: '' }; } }
const soundStreamToWav = () => null;
class StructTreeRoot { init() {} }
class StructTreePage { parse() {} get serializable() { return null; } }
class XFAFactory { constructor() {} isValid() { return false; } }
class DatasetReader { constructor() {} getValue() { return ''; } }
class WidgetAnnotation {}
class PopupAnnotation {}
const AnnotationFactory = {
  create: async () => null,
  createGlobals: async () => null,
  saveNewAnnotations: async () => [],
  generateImages: async () => new Map(),
  printNewAnnotations: async () => null,
};
class PDFEditor {}
class PDFWorkerStream {}
`

function pruneSections(code: string, drops: string[], stub: string, footer = ''): string {
  const parts = code.split(/^;\/\/ /m)
  const kept = [parts[0]!, stub]
  for (const part of parts.slice(1)) {
    const nl = part.indexOf('\n')
    const name = (nl >= 0 ? part.slice(0, nl) : part).trim()
    if (drops.some((item) => name.includes(item))) continue
    kept.push(`;// ${part}`)
  }
  if (footer) kept.push(footer)
  return kept.join('\n')
}

// pdfjsSlim 在构建与开发阶段按模块段裁剪 pdfjs-dist 中缩略图渲染不需要的交互/编辑/XFA 模块，保留完整首帧 Canvas 渲染能力
export function pdfjsSlim(): Plugin {
  return {
    name: 'pdfjs-slim',
    enforce: 'pre',
    transform(code, id) {
      const normalized = id.split('?')[0]!.replaceAll('\\', '/')
      if (normalized.endsWith('/pdfjs-dist/build/pdf.mjs')) {
        return {
          code: pruneSections(
            code,
            mainDrop,
            mainStub,
            '\nexport { GlobalWorkerOptions, getDocument };\n',
          ),
          map: null,
        }
      }
      if (normalized.endsWith('/pdfjs-dist/build/pdf.worker.mjs')) {
        return {
          code: pruneSections(code, workerDrop, workerStub),
          map: null,
        }
      }
      return null
    },
  }
}
