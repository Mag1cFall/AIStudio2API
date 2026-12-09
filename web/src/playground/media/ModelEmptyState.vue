<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, useTemplateRef } from 'vue'
import { useI18n } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'

// sparkleIcon 是 28×28 四角星渐变位图，避免首次进入试用页触发 4x MSAA 渐变着色器编译
const sparkleIcon =
  'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAABwAAAAcCAYAAAByDd+UAAAB70lEQVR4Ae3Bv0uUcRzA8ffnBw0N4Wzg5OB4pKSQhES0Kl5Lm21BHETgYBx4B5JB0PIsjv4DDjo2yXHBBSY3KYj7rf2Apue+n9QaHDp9nmdy8PXi1o2wuB1ji9sxRgVKNZPAJBU41Szw1wElKRWkoA7UqUAp6dlW1PKcuZSYW9yOGiUpJeVDsuEQ8iGkREZJRgmPPkUTWEFAuDAxtdQanuy1OxRkFDT9IZ4DGaCcExDOCI+nllrHJ3vtIwowCnjQypuBZCHiwiUCAoqwPLXUipO9dodrCFeYXv1dC9cM13lMCVfUBTcwAzdwBzcwAze6qjR2V6TPCMIlM69/jAGTwAKm9XCdw5UwAVcwJVxRF9zADNzAHdzADNxAlR6wA+wDp7sr8p1/nFFSQnIIQFCCxDkBEkqOMIoLqPBfwhVmGj9rqGRhOo8rYQKuYEq4oi64gRm4gTtdNxqfX0mfEYQCpt/8aqK6jquHCbiCKeGKuuBG7kb7y1vZ4BpGAYPeZmd89t0xwbKIKOcEBAgkD5EXX1dliwKMgga990fjs2tB8EREuCAgsH7YtC0KMkoY9DY79x+uPQUmRIQz3cONOy8pQSkrRUPyBHlC8tSgJKWkg+xen5R6kqfet493+5TkVBHsMExU4VSzT0VONafcuin+AOAtkQTArsizAAAAAElFTkSuQmCC'

// crcTable 用于无压缩 PNG 区块校验，零依赖在纯 CPU 侧生成光晕位图而不初始化 Canvas 图形通道
const crcTable = new Uint32Array(256)
for (let n = 0; n < 256; n++) {
  let c = n
  for (let k = 0; k < 8; k++) c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1
  crcTable[n] = c >>> 0
}
function crc32(bytes: Uint8Array, start: number, end: number): number {
  let c = 0xffffffff
  for (let i = start; i < end; i++) c = crcTable[(c ^ bytes[i]!) & 0xff]! ^ (c >>> 8)
  return (c ^ 0xffffffff) >>> 0
}

const haloStops: readonly [number, readonly [number, number, number]][] = [
  [0, [0x1d, 0x7c, 0xff]],
  [0.22, [0x1d, 0x7c, 0xff]],
  [0.4, [0xff, 0x2e, 0x28]],
  [0.58, [0xff, 0xcc, 0x00]],
  [0.76, [0x00, 0xc8, 0x58]],
  [1, [0x1d, 0x7c, 0xff]],
]
const haloCache = new Map<string, string>()

// edgeFade 对应原 CSS mask-image 在四边 0/12/26/48px 处的透明度曲线
function edgeFade(pos: number, len: number): number {
  const d = Math.min(pos, len - pos)
  if (d <= 0) return 0
  if (d <= 12) return 0.06 * (d / 12)
  if (d <= 26) return 0.06 + 0.18 * ((d - 12) / 14)
  if (d <= 48) return 0.24 + 0.54 * ((d - 26) / 22)
  return 0.78
}

// buildHaloDataUrl 以 64×40 无压缩 PNG 纯 JS 合成与原 CSS 等价的锥形光晕与双轴羽化，零 Canvas IPC 且零 Dawn 着色器编译
function buildHaloDataUrl(cssWidth: number, cssHeight: number): string {
  const key = `${Math.round(cssWidth / 8)}x${Math.round(cssHeight / 8)}`
  const cached = haloCache.get(key)
  if (cached !== undefined) return cached
  const w = 64
  const h = 40
  const stride = 1 + w * 4
  const raw = new Uint8Array(h * stride)
  const cx = w * 0.5
  const cy = h * 0.5
  for (let py = 0; py < h; py++) {
    const rowOff = py * stride
    raw[rowOff] = 0
    const fy = edgeFade(((py + 0.5) / h) * cssHeight, cssHeight)
    const dy = (py + 0.5 - cy) * (cssHeight / h)
    for (let px = 0; px < w; px++) {
      const fx = edgeFade(((px + 0.5) / w) * cssWidth, cssWidth)
      const dx = (px + 0.5 - cx) * (cssWidth / w)
      const deg = (Math.atan2(dy, dx) * 180) / Math.PI + 90
      const t = ((((deg - 220) % 360) + 360) % 360) / 360
      let i = 0
      while (i < haloStops.length - 2 && t > haloStops[i + 1]![0]) i++
      const [t0, c0] = haloStops[i]!
      const [t1, c1] = haloStops[i + 1]!
      const f = t1 > t0 ? (t - t0) / (t1 - t0) : 0
      const o = rowOff + 1 + px * 4
      raw[o] = Math.round(c0[0] + (c1[0] - c0[0]) * f)
      raw[o + 1] = Math.round(c0[1] + (c1[1] - c0[1]) * f)
      raw[o + 2] = Math.round(c0[2] + (c1[2] - c0[2]) * f)
      raw[o + 3] = Math.round(fx * fy * 255)
    }
  }
  let s1 = 1
  let s2 = 0
  for (let i = 0; i < raw.length; i++) {
    s1 = (s1 + raw[i]!) % 65521
    s2 = (s2 + s1) % 65521
  }
  const adler = ((s2 << 16) | s1) >>> 0
  const zlib = new Uint8Array(2 + 5 + raw.length + 4)
  zlib[0] = 0x78
  zlib[1] = 0x01
  zlib[2] = 0x01
  zlib[3] = raw.length & 0xff
  zlib[4] = (raw.length >> 8) & 0xff
  zlib[5] = ~raw.length & 0xff
  zlib[6] = (~raw.length >> 8) & 0xff
  zlib.set(raw, 7)
  const zv = new DataView(zlib.buffer)
  zv.setUint32(7 + raw.length, adler, false)

  const ihdr = new Uint8Array(13)
  const iv = new DataView(ihdr.buffer)
  iv.setUint32(0, w, false)
  iv.setUint32(4, h, false)
  ihdr[8] = 8
  ihdr[9] = 6

  const out = new Uint8Array(8 + (12 + 13) + (12 + zlib.length) + 12)
  out.set([137, 80, 78, 71, 13, 10, 26, 10], 0)
  const dv = new DataView(out.buffer)
  const writeChunk = (pos: number, type: string, data: Uint8Array): number => {
    dv.setUint32(pos, data.length, false)
    for (let i = 0; i < 4; i++) out[pos + 4 + i] = type.charCodeAt(i)
    out.set(data, pos + 8)
    dv.setUint32(pos + 8 + data.length, crc32(out, pos + 4, pos + 8 + data.length), false)
    return pos + 12 + data.length
  }
  let p = writeChunk(8, 'IHDR', ihdr)
  p = writeChunk(p, 'IDAT', zlib)
  writeChunk(p, 'IEND', new Uint8Array(0))

  let bin = ''
  for (let i = 0; i < out.length; i += 0x4000) {
    bin += String.fromCharCode(...out.subarray(i, Math.min(i + 0x4000, out.length)))
  }
  const url = `data:image/png;base64,${btoa(bin)}`
  haloCache.set(key, url)
  return url
}

// defaultHaloUrl 与首张 16:9 卡片的默认尺寸匹配，首帧直接显示无闪动
const defaultHaloWidth = 520
const defaultHaloHeight = 326
const defaultHaloUrl = buildHaloDataUrl(defaultHaloWidth, defaultHaloHeight)
const haloImages = useTemplateRef<HTMLImageElement[]>('haloImages')
// syncHalo 按元素实际尺寸更新光晕位图，尺寸与默认图相近时直接复用避免首帧重算
function syncHalo(img: HTMLImageElement, width: number, height: number): void {
  if (width <= 0 || height <= 0) return
  if (
    img.src === defaultHaloUrl &&
    Math.abs(width - defaultHaloWidth) <= 16 &&
    Math.abs(height - defaultHaloHeight) <= 16
  ) {
    return
  }
  const next = buildHaloDataUrl(width, height)
  if (img.src !== next) img.src = next
}
function activateTile(index: number): void {
  played.value.add(index)
  const img = haloImages.value?.[index]
  if (!img) return
  const rect = img.getBoundingClientRect()
  syncHalo(img, rect.width, rect.height)
}
let haloObserver: ResizeObserver | undefined
onMounted(() => {
  haloObserver = new ResizeObserver((entries) => {
    for (const entry of entries) {
      const { width, height } = entry.contentRect
      syncHalo(entry.target as HTMLImageElement, width, height)
    }
  })
  const first = haloImages.value?.[0]
  if (first) haloObserver.observe(first)
})
onBeforeUnmount(() => haloObserver?.disconnect())

// Starter 是标题下方的示例提示词
export interface Starter {
  title: string
  prompt: string
}

// Example 是右侧的示例卡片
export interface Example {
  title: string
  prompt: string
  preview: string
  video?: string
  detection?: { label: string; inset?: string }
}

defineProps<{
  kind: 'music' | 'chat' | 'images' | 'robotics' | 'live' | 'video'
  title: string
  description: string
  starters: readonly Starter[]
  examples: readonly Example[]
  clickableTitle?: boolean
  docs?: string | undefined
  caption?: string | undefined
}>()
const emit = defineEmits<{ starter: [item: Starter]; example: [item: Example]; title: [] }>()
const { t } = useI18n()
// played 是指针或焦点到过的示例卡下标，卡片第一次被指向时才载入它的示例视频
const played = ref(new Set<number>())
</script>

<template>
  <div class="ms-model-empty-state">
    <section class="empty-state" :data-kind="kind">
      <div class="empty-state__heading">
        <h3 v-if="clickableTitle" id="empty-state-heading">
          <button type="button" class="empty-state__title" @click="emit('title')">
            {{ title }}
          </button>
        </h3>
        <h3 v-else id="empty-state-heading">{{ title }}</h3>
        <p class="empty-state__description">{{ description }}</p>
        <ul v-if="starters.length" class="starters" :aria-label="t('pg.promptsToTry')">
          <li v-for="(item, index) in starters" :key="item.title" :style="{ '--i': index }">
            <button type="button" class="starter" @click="emit('starter', item)">
              <span>{{ item.title }}</span>
            </button>
          </li>
        </ul>
        <a
          v-if="docs"
          class="empty-state__docs-link"
          :href="docs"
          target="_blank"
          rel="noopener noreferrer"
          aria-describedby="empty-state-heading"
        >
          {{ t('pg.learnMore') }}
          <UiIcon name="external" :size="14" class="empty-state__external-icon" />
        </a>
      </div>
      <div class="empty-state__showcase">
        <p v-if="caption" class="empty-state__examples-caption">
          <img
            class="empty-state__examples-caption-icon"
            :src="sparkleIcon"
            alt=""
            aria-hidden="true"
          />
          {{ caption }}
        </p>
        <div class="empty-state__examples" :data-count="examples.length">
          <div
            v-for="(item, index) in examples"
            :key="item.title"
            class="tile"
            :style="{ '--i': index }"
            @pointerenter="activateTile(index)"
            @focusin="activateTile(index)"
          >
            <button type="button" class="tile__frame" @click="emit('example', item)">
              <span class="tile__media">
                <img
                  ref="haloImages"
                  class="tile__halo"
                  :src="defaultHaloUrl"
                  alt=""
                  aria-hidden="true"
                />
                <span class="tile__window">
                  <img :src="item.preview" alt="" />
                  <video
                    v-if="item.video"
                    class="tile__video"
                    :src="played.has(index) ? item.video : undefined"
                    autoplay
                    muted
                    loop
                    playsinline
                    preload="none"
                    aria-hidden="true"
                  ></video>
                  <span
                    v-if="item.detection"
                    class="detection"
                    :style="item.detection.inset ? { inset: item.detection.inset } : undefined"
                    aria-hidden="true"
                  >
                    <b>{{ item.detection.label }}</b>
                  </span>
                </span>
              </span>
              <span class="tile__label">
                <UiIcon v-if="item.video" name="playFill" :size="14" class="tile__play-icon" />
                {{ item.title }}
              </span>
            </button>
          </div>
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.ms-model-empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  width: 100%;
  min-width: 0;
  container-type: inline-size;
}

.empty-state {
  --empty-duration: 10s;
  --fill: var(--color-v3-hover);
  --halo: light-dark(0.9, 1);
  --ink: var(--color-v3-text);
  --line: var(--color-v3-outline);
  --muted: var(--color-v3-text-var);
  --surface: var(--color-v3-surface);
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.15fr);
  align-items: center;
  gap: 56px;
  box-sizing: border-box;
  width: 100%;
  max-width: 976px;
  margin: auto;
  padding: 40px;
  color: var(--ink);
}

.empty-state__title {
  padding: 0;
  border: none;
  background: none;
  color: inherit;
  font: inherit;
  text-align: inherit;
  cursor: pointer;
}

.empty-state h3 {
  margin: 0;
  font-size: 28px;
  font-weight: 500;
  letter-spacing: -0.6px;
  line-height: 1.2;
  text-wrap: balance;
}

.empty-state button {
  color: inherit;
  cursor: pointer;
  font: inherit;
  letter-spacing: inherit;
}

.empty-state button:focus-visible {
  outline: 2px solid var(--color-v3-outline-accent);
  outline-offset: 2px;
}

.empty-state__description {
  max-width: 38ch;
  margin: 12px 0 0;
  color: var(--muted);
  font-size: 14px;
  font-weight: 400;
  line-height: 21px;
}

.empty-state h3,
.empty-state__description,
.starters li,
.tile {
  animation: empty-arrive 0.7s cubic-bezier(0.22, 1, 0.36, 1) both;
}

.empty-state__description {
  animation-delay: 60ms;
}

.starters li {
  animation-delay: calc(0.14s + var(--i) * 50ms);
}

.tile {
  animation-delay: calc(0.12s + var(--i) * 90ms);
}

@keyframes empty-arrive {
  0% {
    opacity: 0;
    transform: translateY(10px);
  }

  to {
    opacity: 1;
    transform: none;
  }
}

.starters {
  display: grid;
  justify-items: start;
  gap: 2px;
  margin: 18px 0 0 -12px;
  padding: 0;
  list-style: none;
}

.starter {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 12px;
  border: 0;
  border-radius: 10px;
  background: none;
  font-size: 14px;
  line-height: 1.4;
  text-align: left;
  transition: background 0.2s;
}

.starter:hover {
  background: var(--fill);
}

.empty-state__showcase {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}

.empty-state__examples-caption {
  display: flex;
  align-items: center;
  gap: 4px;
  margin: 0;
  color: var(--muted);
  font-size: 14px;
  font-weight: 500;
  line-height: 21px;
  animation: empty-arrive 0.7s cubic-bezier(0.22, 1, 0.36, 1) both;
  animation-delay: 0.1s;
}

.empty-state__examples-caption-icon {
  flex: none;
  width: 14px;
  height: 14px;
}

.empty-state__examples {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}

.empty-state__examples[data-count='1'] {
  grid-template-columns: 1fr;
}

.tile {
  position: relative;
  min-width: 0;
}

.tile__halo {
  position: absolute;
  inset: -40px;
  display: block;
  width: calc(100% + 80px);
  max-width: none;
  height: calc(100% + 80px);
  max-height: none;
  opacity: 0;
  pointer-events: none;
  transition: opacity 0.35s;
}

.tile:first-child .tile__halo,
.tile:focus-within .tile__halo,
.tile:hover .tile__halo {
  opacity: var(--halo);
}

.empty-state__examples:has(.tile:focus-within) .tile:not(:focus-within) .tile__halo,
.empty-state__examples:has(.tile:hover) .tile:not(:hover) .tile__halo {
  opacity: 0;
}

.tile__frame {
  position: relative;
  display: block;
  width: 100%;
  height: 100%;
  padding: 0;
  border: 0;
  border-radius: 16px;
  background: none;
  text-align: left;
  transition: transform 0.35s cubic-bezier(0.22, 1, 0.36, 1);
}

.tile:hover .tile__frame {
  transform: translateY(-2px);
}

.tile__media {
  position: relative;
  display: block;
  height: 100%;
  aspect-ratio: 3 / 2;
}

.tile__window {
  position: absolute;
  inset: 0;
  isolation: isolate;
  overflow: hidden;
  border-radius: 16px;
  background: var(--fill);
  box-shadow: 0 0 0 1px var(--line);
}

.tile__window img {
  position: absolute;
  inset: 0;
  display: block;
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.tile__label {
  position: absolute;
  bottom: 10px;
  left: 10px;
  display: flex;
  align-items: center;
  gap: 6px;
  max-width: calc(100% - 20px);
  padding: 5px 10px;
  border-radius: 12px;
  background: rgb(0 0 0 / 74%);
  color: var(--color-v3-text-on-button-reverse);
  font-size: 12px;
  line-height: 1.3;
  hyphens: auto;
  overflow-wrap: anywhere;
}

.empty-state[data-kind='chat'] .tile:first-child {
  grid-column: 1 / -1;
}

.empty-state[data-kind='chat'] .tile:first-child .tile__media {
  aspect-ratio: 16 / 9;
}

.empty-state[data-kind='chat'] .tile__window img {
  object-position: 45% center;
}

.empty-state[data-kind='images'] .empty-state__examples {
  grid-template-rows: 1fr 1fr;
}

.empty-state[data-kind='images'] .tile:first-child {
  grid-row: 1 / -1;
}

.empty-state[data-kind='images'] .tile:first-child .tile__media {
  aspect-ratio: 3 / 4;
}

.empty-state[data-kind='images'] .tile:not(:first-child) .tile__media {
  aspect-ratio: auto;
}

.empty-state[data-kind='live'] .tile__media {
  aspect-ratio: 16 / 11;
}

.empty-state[data-kind='live'] .tile__window img {
  object-position: center 47%;
}

.empty-state[data-kind='robotics'] .tile__media {
  aspect-ratio: 1280 / 875;
}

.empty-state__docs-link {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin-top: 16px;
  padding: 8px 16px;
  border-radius: 9999px;
  background: var(--surface);
  box-shadow: 0 0 0 1px var(--line);
  color: var(--ink);
  font-size: 14px;
  font-weight: 500;
  line-height: 21px;
  text-decoration: none;
  transition: background 0.2s;
  animation: empty-arrive 0.7s cubic-bezier(0.22, 1, 0.36, 1) both;
  animation-delay: 0.29s;
}

.empty-state__docs-link:hover {
  background: var(--fill);
}

.empty-state__docs-link:focus-visible {
  outline: 2px solid var(--color-v3-outline-accent);
  outline-offset: 2px;
}

.empty-state__external-icon {
  color: var(--muted);
  transition:
    color 0.2s,
    transform 0.25s cubic-bezier(0.23, 1, 0.32, 1);
}

.empty-state__docs-link:hover .empty-state__external-icon {
  color: var(--ink);
  transform: translate(2px, -2px);
}

.detection {
  position: absolute;
  inset: 54% 46% 33.5% 45.5%;
  border: 1.5px solid var(--color-v3-text-on-button-reverse);
  border-radius: 8px;
  box-shadow: 0 0 0 1px rgb(0 0 0 / 35%);
  animation: empty-detect 0.6s cubic-bezier(0.22, 1, 0.36, 1) 0.9s both;
}

.detection b {
  position: absolute;
  bottom: calc(100% + 4px);
  left: -1.5px;
  padding: 2px 6px;
  border-radius: 8px;
  background: var(--color-v3-surface);
  color: var(--color-v3-text);
  font-size: 11px;
  font-weight: 500;
  line-height: 1.3;
  white-space: nowrap;
}

@keyframes empty-detect {
  0% {
    opacity: 0;
    transform: scale(1.6);
  }

  to {
    opacity: 1;
    transform: none;
  }
}

.empty-state[data-kind='music'] .tile__media {
  aspect-ratio: 1;
}

.tile__video {
  position: absolute;
  inset: 0;
  display: block;
  width: 100%;
  height: 100%;
  object-fit: cover;
  opacity: 0;
  pointer-events: none;
  transition: opacity 0.25s ease;
}

.tile:focus-within .tile__video,
.tile:hover .tile__video {
  opacity: 1;
}

.tile__play-icon {
  flex: none;
}

.empty-state[data-kind='video'] .empty-state__examples {
  grid-template-columns: 1.4fr 1fr;
}

.empty-state[data-kind='video'] .tile__media {
  aspect-ratio: 4 / 3;
}

.empty-state[data-kind='video'] .tile:nth-child(2) .tile__media {
  aspect-ratio: auto;
}

.empty-state[data-kind='video'] .empty-state__examples[data-count='3'] {
  grid-template-columns: 1fr 1.25fr;
  grid-template-rows: 1fr 1fr;
}

.empty-state[data-kind='video'] .empty-state__examples[data-count='3'] .tile:first-child {
  grid-row: 1 / -1;
}

.empty-state[data-kind='video']
  .empty-state__examples[data-count='3']
  .tile:first-child
  .tile__media {
  aspect-ratio: 9 / 16;
}

.empty-state[data-kind='video']
  .empty-state__examples[data-count='3']
  .tile:not(:first-child)
  .tile__media {
  aspect-ratio: auto;
}

.empty-state[data-kind='video'] .tile__window img {
  animation: empty-push-in calc(var(--empty-duration) * 2.5) ease-in-out infinite alternate;
}

@keyframes empty-push-in {
  0% {
    transform: scale(1.02);
  }

  to {
    transform: scale(1.1) translate(-1.5%, 1%);
  }
}

@container (max-width: 640px) {
  .empty-state {
    grid-template-columns: minmax(0, 1fr);
    gap: 28px;
    padding: 32px 40px;
  }

  .empty-state h3 {
    font-size: 24px;
  }

  .empty-state__examples {
    row-gap: 16px;
  }

  .empty-state__examples[data-count='3'] .tile:first-child {
    grid-column: 1 / -1;
  }

  .empty-state[data-kind='images'] .empty-state__examples {
    grid-template-rows: none;
  }

  .empty-state[data-kind='images'] .tile:first-child {
    grid-row: auto;
  }

  .empty-state[data-kind='images'] .tile:first-child .tile__media {
    aspect-ratio: 4 / 3;
  }

  .empty-state[data-kind='images'] .tile:not(:first-child) .tile__media {
    aspect-ratio: 1;
  }

  .tile__media {
    height: auto;
  }
}

@media (prefers-contrast: more) {
  .tile__label {
    background: var(--color-v3-surface);
    color: var(--color-v3-text);
  }
}

@media (prefers-reduced-motion: reduce) {
  .empty-state h3,
  .empty-state[data-kind='video'] img,
  .empty-state__examples-caption,
  .detection,
  .empty-state__docs-link,
  .empty-state__description,
  .starter,
  .starters li,
  .tile,
  .tile__frame,
  .tile__halo {
    animation: none;
    transition: none;
  }

  .tile:hover .tile__frame {
    transform: none;
  }
}
</style>
