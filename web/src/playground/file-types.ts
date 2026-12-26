// extensionMIME 浏览器没有给出类型时按扩展名取的 MIME，包含官网扩展名表与后端支持的图片格式
const extensionMIME: Record<string, string> = {
  csv: 'text/csv',
  txt: 'text/plain',
  html: 'text/html',
  htm: 'text/html',
  css: 'text/css',
  xml: 'text/xml',
  apng: 'image/png',
  arw: 'image/x-sony-arw',
  avif: 'image/avif',
  bmp: 'image/bmp',
  cr2: 'image/x-canon-cr2',
  cr3: 'image/x-canon-cr3',
  dng: 'image/x-adobe-dng',
  gif: 'image/gif',
  heic: 'image/heic',
  heif: 'image/heif',
  ico: 'image/x-icon',
  j2k: 'image/jp2',
  jp2: 'image/jp2',
  jpeg: 'image/jpeg',
  jpg: 'image/jpeg',
  jxl: 'image/jxl',
  mpo: 'image/jpeg',
  nef: 'image/x-nikon-nef',
  orf: 'image/x-olympus-orf',
  pbm: 'image/x-portable-pixmap',
  pef: 'image/x-pentax-pef',
  pgm: 'image/x-portable-pixmap',
  png: 'image/png',
  pnm: 'image/x-portable-pixmap',
  ppm: 'image/x-portable-pixmap',
  psb: 'image/vnd.adobe.photoshop',
  psd: 'image/vnd.adobe.photoshop',
  raf: 'image/x-fuji-raf',
  rw2: 'image/x-panasonic-rw2',
  srw: 'image/x-samsung-srw',
  svg: 'image/svg+xml',
  tga: 'image/x-tga',
  tif: 'image/tiff',
  tiff: 'image/tiff',
  webp: 'image/webp',
  rtf: 'text/rtf',
  pdf: 'application/pdf',
  hwp: 'application/hwp',
  hwpx: 'application/hwp+zip',
  doc: 'application/msword',
  xls: 'application/vnd.ms-excel',
  ppt: 'application/vnd.ms-powerpoint',
  docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  dotx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.template',
  xlsx: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  pptx: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
  odt: 'application/vnd.oasis.opendocument.text',
  ods: 'application/vnd.oasis.opendocument.spreadsheet',
  odp: 'application/vnd.oasis.opendocument.presentation',
  ipynb: 'application/x-ipynb+json',
  md: 'text/markdown',
  ts: 'text/x-typescript',
  tsx: 'text/x-typescript',
  js: 'text/javascript',
  jsx: 'text/javascript',
  vue: 'text/html',
  svelte: 'text/html',
  json: 'application/json',
  java: 'text/x-java',
  zip: 'application/zip',
  mov: 'video/quicktime',
  aac: 'audio/aac',
  aif: 'audio/aiff',
  aiff: 'audio/aiff',
  alaw: 'audio/alaw',
  flac: 'audio/flac',
  m4a: 'audio/m4a',
  mp3: 'audio/mp3',
  mulaw: 'audio/mulaw',
  ogg: 'audio/ogg',
  oga: 'audio/ogg',
  opus: 'audio/opus',
  wav: 'audio/wav',
}

// textExtensions 与官网一致：浏览器没有给出类型时作为 text/plain 读取的代码与文本文件扩展名
const textExtensions = new Set(
  'ada adb ansible appcache as ascii ascx asp aspx authors awk bashrc bat bazel build bzl c cbl cc cdf cfc cff cfg cfm changelog class clj cljs cmd cob code_of_conduct codeowners coffee conf config contributors cpp cs csh cshtml csproj css csv cu cuh cxx dart django dockerfile dtl editorconfig ejs elm env erb eslintignore eslintrc eta example exs f f90 for fsproj gemfile gemspec gitattributes gitignore gitkeep go gql gradle gs h haml handlebars hgignore hocon hpp hs htaccess htm html hxx in ini inputrc ipynb ixx java jinja jl js json jsp jsx ksh kt kts less license liquid litcoffee lock log lua m mailcap make makefile manifest markdown md mdown mjs mkdn mustache mxml notice npmrc nse nuspec org oss pas patents pbtxt php php3 php4 php5 pl pm po postcss pot pp prettierrc profile properties proto protoascii ps1 pug puppet py r rake rb rdata readme rkt rs rst rtf rules sass scala scss sh shtml slim sln sql srt styl support svelte svg swift tcl tex texi textproto todo toml ts tsv tsx txt txtpb vala vash vb vbhtml vbproj vbs vimrc vue webmanifest workspace xinitrc xml yaml yml zshrc'.split(
    ' ',
  ),
)

// acceptOf 返回一类文件的 accept 值：类型通配与 extensionMIME 中的扩展名
function acceptOf(prefix: string): string {
  return [
    `${prefix}*`,
    ...Object.entries(extensionMIME)
      .filter(([, mime]) => mime.startsWith(prefix))
      .map(([ext]) => `.${ext}`),
  ].join(',')
}

// imageAccept 供图片选择框使用的 accept 值，包含 image/* 与 extensionMIME 中的图片扩展名
export const imageAccept = acceptOf('image/')
// audioAccept 供音频选择框使用的 accept 值，包含 audio/* 与 extensionMIME 中的音频扩展名
export const audioAccept = acceptOf('audio/')

// fileMIME 取浏览器给出的类型，浏览器给出非 image/* 但扩展名表为 image/* 时优先扩展名表，没有类型时按扩展名表或文本扩展名判断
export function fileMIME(file: File): string {
  const extension = file.name.split('.').pop()!.toLowerCase()
  const byExtension = extensionMIME[extension]
  if (byExtension?.startsWith('image/') && !file.type.startsWith('image/')) return byExtension
  return (
    file.type ||
    byExtension ||
    (textExtensions.has(extension) ? 'text/plain' : 'application/octet-stream')
  )
}
