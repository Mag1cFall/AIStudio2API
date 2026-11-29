// truncateCodePoints 按 Unicode 码点截断文字，不在 UTF-16 代理对中间切断；超出上限时追加 suffix
export function truncateCodePoints(text: string, limit: number, suffix = ''): string {
  const chars = Array.from(text)
  return chars.length > limit ? `${chars.slice(0, limit).join('')}${suffix}` : text
}

// decodeUTF8Prefix 解码按字节截断的 UTF-8 前缀，忽略末尾不完整的多字节序列，不产生 U+FFFD
export function decodeUTF8Prefix(bytes: Uint8Array): string {
  return new TextDecoder().decode(bytes, { stream: true })
}
