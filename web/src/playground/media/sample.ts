import { ref } from 'vue'

const playingSample = ref('')
const loadingSample = ref('')
let player: HTMLAudioElement | undefined

function stopSample(): void {
  player?.pause()
  playingSample.value = ''
  loadingSample.value = ''
}

async function toggleSample(url: string): Promise<void> {
  if (playingSample.value === url) {
    stopSample()
    return
  }
  stopSample()
  player ??= new Audio()
  player.onended = stopSample
  player.onerror = stopSample
  player.src = url
  playingSample.value = url
  loadingSample.value = url
  try {
    await player.play()
  } catch {
    stopSample()
    return
  }
  if (loadingSample.value === url) loadingSample.value = ''
}

// useSamplePlayer 返回全局共享的单例试听播放器
export function useSamplePlayer() {
  return { playingSample, loadingSample, toggleSample, stopSample }
}
