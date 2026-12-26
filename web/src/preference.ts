import { ref, watch, type Ref } from 'vue'
import { storageKey } from '@/base'

// readPreference 读取浏览器保存的界面偏好，没有保存或取值不合法时返回默认值
export function readPreference<T>(key: string, fallback: T, valid: (value: unknown) => boolean): T {
  const raw = window.localStorage.getItem(storageKey(key))
  if (raw === null) return fallback
  const value: unknown = JSON.parse(raw)
  return valid(value) ? (value as T) : fallback
}

// preference 返回随浏览器保存的界面偏好，改动立即写入
export function preference<T>(
  key: string,
  fallback: T,
  valid: (value: unknown) => boolean,
): Ref<T> {
  const value = ref(readPreference(key, fallback, valid)) as Ref<T>
  watch(value, (next) => writePreference(key, next), { deep: true })
  return value
}

export function writePreference(key: string, value: unknown): void {
  window.localStorage.setItem(storageKey(key), JSON.stringify(value))
}
