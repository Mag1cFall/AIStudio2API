// afterTask 在下一个任务中交出已载入的模块，按需载入的块求值与随后的组件挂载分在两个任务里
export function afterTask<T>(module: T): Promise<T> {
  return new Promise((resolve) => setTimeout(() => resolve(module)))
}

// cachedLoader 缓存按需加载模块的结果：首次未预取时经 afterTask 拆开求值与挂载，已预取完成时直接交出避免额外宏任务延迟
export function cachedLoader<T>(loader: () => Promise<T>): {
  load: () => Promise<T>
  prefetch: () => Promise<T>
} {
  let resolved: T | undefined
  let pending: Promise<T> | undefined
  const run = (): Promise<T> => {
    if (resolved !== undefined) return Promise.resolve(resolved)
    if (pending === undefined) {
      pending = loader().then(
        (module) => {
          resolved = module
          return module
        },
        (error: unknown) => {
          pending = undefined
          throw error
        },
      )
    }
    return pending
  }
  return {
    load: () => (resolved !== undefined ? Promise.resolve(resolved) : run().then(afterTask)),
    prefetch: run,
  }
}
