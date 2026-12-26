// basePath 是管理端所在的路径，以 / 结尾；经反向代理放在子目录下时为该子目录，取自服务写入入口页的 <base>
export const basePath = new URL(document.baseURI).pathname

// serviceURL 是浏览器访问本服务的根地址，不以 / 结尾，写入客户端配置与示例代码
export const serviceURL = window.location.origin + basePath.slice(0, -1)

// appURL 把以 / 开头的服务路径换成 basePath 下的路径
export function appURL(path: string): string {
  return basePath + path.slice(1)
}

// pagePath 是当前页面在 basePath 下的路径与查询参数，以 / 开头
export function pagePath(): string {
  return window.location.pathname.slice(basePath.length - 1) + window.location.search
}

// socketURL 是服务路径的 WebSocket 地址
export function socketURL(path: string): URL {
  const url = new URL(serviceURL + path)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  return url
}

// serviceFetch 请求本服务的路径；在子目录下以 X-Forwarded-Prefix 告诉服务这段前缀，用于登录 Cookie 的路径与应答中的媒体地址
export function serviceFetch(path: string, init: RequestInit = {}): Promise<Response> {
  if (basePath === '/') return fetch(path, init)
  const headers = new Headers(init.headers)
  headers.set('X-Forwarded-Prefix', basePath.slice(0, -1))
  return fetch(appURL(path), { ...init, headers })
}

// storageKey 是浏览器本地存储的键名，同一域名下各子目录的实例各用各的
export function storageKey(name: string): string {
  return basePath === '/' ? name : basePath + name
}
