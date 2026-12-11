import type { OrbState } from 'thinking-orbs/engine'
import { useI18n, type TranslationKey } from '@/i18n'
import type { VoiceDetail } from '@/types'

interface SpeechVoice {
  id: string
  title: string
  description: string
  sample: string
  orb: OrbState
}

const { t } = useI18n()

// valueKeys 是目录音色音高与性别取值的翻译键，未列出的取值原样显示
const valueKeys: Partial<Record<string, TranslationKey>> = {
  Deep: 'pg.pitch.deep',
  Lower: 'pg.pitch.lower',
  Low: 'pg.pitch.low',
  'Lower middle': 'pg.pitch.lowerMiddle',
  'Medium-low': 'pg.pitch.mediumLow',
  Middle: 'pg.pitch.middle',
  Medium: 'pg.pitch.medium',
  'Medium-high': 'pg.pitch.mediumHigh',
  High: 'pg.pitch.high',
  Higher: 'pg.pitch.higher',
  'Very high': 'pg.pitch.veryHigh',
  Masculine: 'pg.gender.masculine',
  Feminine: 'pg.gender.feminine',
}

export function voiceValue(value: string): string {
  const key = valueKeys[value]
  return key ? t(key) : value
}

export function voiceTraits(voice: VoiceDetail): string[] {
  return [
    ...(voice.descriptions ?? []),
    ...(voice.pitch ? [t('pg.pitchValue').replace('{pitch}', voiceValue(voice.pitch))] : []),
  ]
}

export function speechVoices(): SpeechVoice[] {
  return [
    {
      id: 'voice-grizzled-detective',
      title: t('zero.voiceDetective.title'),
      description: t('zero.voiceDetective.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-grizzled-detective.m4a',
      orb: 'shaping',
    },
    {
      id: 'voice-meditation-guide',
      title: t('zero.voiceMeditation.title'),
      description: t('zero.voiceMeditation.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-meditation-guide.m4a',
      orb: 'breathing',
    },
    {
      id: 'voice-hype-announcer',
      title: t('zero.voiceAnnouncer.title'),
      description: t('zero.voiceAnnouncer.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-hype-announcer.m4a',
      orb: 'working',
    },
    {
      id: 'voice-regal-monarch',
      title: t('zero.voiceMonarch.title'),
      description: t('zero.voiceMonarch.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-regal-monarch.m4a',
      orb: 'composing',
    },
    {
      id: 'voice-late-night-dj',
      title: t('zero.voiceDj.title'),
      description: t('zero.voiceDj.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-late-night-dj.m4a',
      orb: 'weaving',
    },
    {
      id: 'voice-cheeky-sidekick',
      title: t('zero.voiceSidekick.title'),
      description: t('zero.voiceSidekick.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-cheeky-sidekick.m4a',
      orb: 'solving',
    },
    {
      id: 'voice-mad-scientist',
      title: t('zero.voiceScientist.title'),
      description: t('zero.voiceScientist.description'),
      sample: 'https://www.gstatic.com/aistudio/voices/samples/the-mad-scientist.m4a',
      orb: 'searching',
    },
  ]
}
