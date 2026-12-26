import type { Model } from '@/types'
import { Capability, hasCode } from './catalog'

// ImageUpscale 是提高分辨率的目标档位
export type ImageUpscale = '2K' | '4K' | '8K'

// longestEdges 是各档位的长边像素，长边达到该值的图片不提供这一档
const longestEdges: Record<ImageUpscale, number> = { '2K': 2048, '4K': 4096, '8K': 8192 }

// upscaleOptions 按官网规则列出一张图片可选的档位与放大后的宽高：模型支持提高分辨率，且档位在它的输出分辨率中
export function upscaleOptions(
  model: Model | undefined,
  width: number,
  height: number,
): { size: ImageUpscale; width: number; height: number }[] {
  if (!hasCode(model, Capability.ImageUpscale) || width === 0) return []
  const resolutions = model?.capability_options?.image_output_resolutions ?? []
  return (['2K', '4K', '8K'] as const)
    .filter((size) => resolutions.includes(size) && Math.max(width, height) < longestEdges[size])
    .map((size) => ({ size, ...upscaledSize(size, width, height) }))
}

// upscaledSize 与官网相同：先把图片缩放到该档位的输入图块数，再乘以放大倍数；图块边长 32 像素
function upscaledSize(size: ImageUpscale, width: number, height: number) {
  const tile = 32
  const tiles = Math.ceil(width / tile) * Math.ceil(height / tile)
  const [limit, scale] =
    size === '2K' ? [1024, 2] : size === '8K' ? [4096, 4] : tiles <= 1024 ? [1024, 4] : [4096, 2]
  if (tiles === limit) return { width: width * scale, height: height * scale }
  const ratio = Math.sqrt((limit * tile * tile) / (width * height))
  let fitWidth = Math.floor((ratio * width) / tile) * tile
  let fitHeight = Math.floor((ratio * height) / tile) * tile
  if (fitHeight === 0) {
    fitHeight = tile
    fitWidth = Math.floor(Math.min((tile * width) / height, limit * tile) / tile) * tile
  } else if (fitWidth === 0) {
    fitWidth = tile
    fitHeight = Math.floor(Math.min((tile * height) / width, limit * tile) / tile) * tile
  }
  fitWidth = Math.min(fitWidth, 8 * fitHeight)
  fitHeight = Math.min(fitHeight, 8 * fitWidth)
  const grow = tiles < limit
  const used =
    grow && !(fitWidth > width && fitHeight > height)
      ? { width, height }
      : grow
        ? { width: fitWidth, height: fitHeight }
        : { width: Math.min(fitWidth, width), height: Math.min(fitHeight, height) }
  return { width: used.width * scale, height: used.height * scale }
}
