export const protocols = ['socks5', 'http', 'https'] as const
export type Protocol = (typeof protocols)[number]
export interface ProxyFields {
  protocol: Protocol
  host: string
  port: string
  username: string
  password: string
}

// Keep saved strings intact. The backend uses the whole URL as a binding key.
export function proxyList(value: string): string[] {
  return [
    ...new Set(
      value
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean),
    ),
  ]
}

export function emptyProxy(protocol: Protocol = 'socks5'): ProxyFields {
  return { protocol, host: '', port: '', username: '', password: '' }
}

export function proxyURL(fields: ProxyFields): string {
  const { protocol, host, port, username, password } = fields
  const auth = username
    ? encodeURIComponent(username) + (password ? ':' + encodeURIComponent(password) : '') + '@'
    : ''
  const address = host.includes(':') && !host.startsWith('[') ? '[' + host + ']' : host
  return protocol + '://' + auth + address + (port ? ':' + port : '')
}

// Parse the authority before decoding credentials so escaped delimiters stay part of the password.
export function parseProxy(value: string): ProxyFields | null {
  const parts =
    /^(https?|socks5):\/\/(?:([^/?#\s,]*)@)?(\[[\da-f:.]+\]|[^\s,/:@?#\\%]+)(?::(\d{1,5}))?\/?$/i.exec(
      value.trim(),
    )
  if (!parts) return null
  const protocol = parts[1]!.toLowerCase() as Protocol
  const host = parts[3]!
  const port = parts[4] ?? ''
  if ((!port && protocol === 'socks5') || (port && (+port > 65535 || +port < 1))) return null
  try {
    const parsed = new URL('http://' + host)
    if (!parsed.hostname || parsed.pathname !== '/') return null
    const auth = parts[2]
    const fields = { ...emptyProxy(protocol), host, port }
    if (auth === undefined) return fields
    const sep = auth.indexOf(':')
    fields.username = decodeURIComponent(sep < 0 ? auth : auth.slice(0, sep))
    fields.password = sep < 0 ? '' : decodeURIComponent(auth.slice(sep + 1))
    if (!fields.username || /[\r\n\0]/.test(fields.username + fields.password)) return null
    return fields
  } catch {
    return null
  }
}

export function validFields(f: ProxyFields): boolean {
  if (
    !f.host ||
    (f.password && !f.username) ||
    !/^\d{0,5}$/.test(f.port) ||
    /[\s,@/?#\\]/.test(f.host)
  )
    return false
  return parseProxy(proxyURL(f)) !== null
}

// Only use a normalized identity for duplicate detection. Preserve URLs already bound to accounts.
export function proxyIdentity(raw: string): string {
  const fields = parseProxy(raw)
  if (!fields) return raw
  fields.host = fields.host.toLowerCase()
  if (!fields.port) fields.port = fields.protocol === 'https' ? '443' : '80'
  fields.port = String(Number(fields.port))
  return proxyURL(fields)
}

export function parseImport(text: string, protocol: Protocol, existing: string[]) {
  const seen = new Set(existing.map(proxyIdentity))
  const added: string[] = []
  const invalid: number[] = []
  let duplicates = 0
  const items = text
    .split(/[\r\n,，]+/)
    .map((v) => v.trim())
    .filter(Boolean)
  items.forEach((value, i) => {
    const scheme = value.includes('://')
    const shorthand = !scheme && /^([^:@/\s]+):(\d+):([^:]+):(.+)$/.exec(value)
    const fields = shorthand
      ? {
          protocol,
          host: shorthand[1]!,
          port: shorthand[2]!,
          username: shorthand[3]!,
          password: shorthand[4]!,
        }
      : parseProxy(scheme ? value : protocol + '://' + value)
    if (!fields || !validFields(fields)) {
      invalid.push(i + 1)
      return
    }
    const url = proxyURL(fields)
    const key = proxyIdentity(url)
    if (seen.has(key)) {
      duplicates++
      return
    }
    seen.add(key)
    added.push(url)
  })
  return { added, invalid, duplicates }
}
