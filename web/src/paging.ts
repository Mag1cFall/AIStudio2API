import { computed, onScopeDispose, ref, watch, type Ref } from 'vue'

// gradualRows 是长列表每次补上的行数
const gradualRows = 12

// useGradual 分次给出长列表：先给出占满一屏的行，其余在屏幕以下每画出一帧补 gradualRows 行；补齐前按下任何键立即给出全部，查找、全选与跳到末尾不缺行
function useGradual<T>(list: Readonly<Ref<readonly T[]>>) {
  // screenful 是占满一屏的行数，行高不小于 56 px
  const screenful = () => Math.ceil(window.innerHeight / 56)
  const count = ref(screenful())
  let frame = 0
  let timer: number | undefined
  function stop(): void {
    cancelAnimationFrame(frame)
    window.clearTimeout(timer)
    window.removeEventListener('keydown', finish, true)
  }
  function finish(): void {
    stop()
    count.value = list.value.length
  }
  function grow(): void {
    stop()
    if (count.value >= list.value.length) return
    window.addEventListener('keydown', finish, true)
    frame = requestAnimationFrame(() => {
      timer = window.setTimeout(() => {
        count.value += gradualRows
        grow()
      })
    })
  }
  watch(
    list,
    (_, previous) => {
      count.value = Math.max(screenful(), Math.min(count.value, previous?.length ?? 0))
      grow()
    },
    { immediate: true, flush: 'sync' },
  )
  onScopeDispose(stop)
  return computed(() => list.value.slice(0, count.value))
}

// usePaged 把列表按 size 条分页，page 从 1 开始；列表变短使当前页越界时回到最后一页
export function usePaged<T>(list: Readonly<Ref<readonly T[]>>, size: number) {
  const page = ref(1)
  const pages = computed(() => Math.max(1, Math.ceil(list.value.length / size)))
  watch(pages, (count) => {
    if (page.value > count) page.value = count
  })
  const current = computed(() => list.value.slice((page.value - 1) * size, page.value * size))
  return { page, pages, paged: useGradual(current) }
}
