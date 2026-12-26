import { parseProxy } from './proxyPool'

// 无法解析的旧地址也不回显到账号列表和提示框。
export function maskedProxy(value: string): string {
  if (!value) return ''
  const address = parseProxy(value)
  if (!address) return '•••'
  return address.protocol + '://' + address.host + (address.port ? ':' + address.port : '')
}
