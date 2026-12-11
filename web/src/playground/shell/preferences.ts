import { ref, watch } from 'vue'
import { readPreference, writePreference } from '@/preference'

const microphoneKey = 'studio_microphone'

// microphone 是 User settings 中所选麦克风的设备 ID，空字符串为系统默认设备
export const microphone = ref(
  readPreference(microphoneKey, '', (value) => typeof value === 'string'),
)

watch(microphone, (value) => writePreference(microphoneKey, value))

export type SubmitKey = 'ctrl-enter' | 'enter'

const submitKeyKey = 'studio_submit_key'

export const submitKey = ref<SubmitKey>(
  readPreference(
    submitKeyKey,
    'ctrl-enter',
    (value) => value === 'ctrl-enter' || value === 'enter',
  ),
)

watch(submitKey, (value) => writePreference(submitKeyKey, value))

// audioInput 返回按所选麦克风打开音频输入的约束，设备不可用时浏览器改用其他设备
export function audioInput(): MediaTrackConstraints | true {
  return microphone.value === '' ? true : { deviceId: microphone.value }
}
