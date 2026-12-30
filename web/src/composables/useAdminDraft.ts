import { computed, ref } from 'vue'
import type { AdminConfigReply } from '../api/client'
import type { AppConfig, SpeakerConfig } from '../api/types'

// 设置页各栏（基本 / 音箱 / 网易云 / 电视直播）编辑的仍是**同一份** AppConfig：
// 各栏各存一份快照会让「在 A 栏改完不保存、去 B 栏保存」把 A 的改动覆盖掉。
// 这里放一份模块级单例草稿，全部分栏共享；保存动作也写同一份，一次全提交，即时生效。

function defaults(): AppConfig {
  return {
    listen: '0.0.0.0:8088',
    public_base: 'http://127.0.0.1:8088',
    cookie_file: 'cookie.json',
    quality: 'exhigh',
    netease_identity: 'pc-client',
    window: 20,
    loop: 'list',
    stream_mode: 'redirect',
    hotmode_extend_below: 20,
    hotmode_extend_max_fail: 3,
    queue_persist: true,
    scrobble: true,
    scrobble_min_seconds: 30,
    speakers: [],
    live: {
      subscriptions: [],
      refresh_minutes: 360,
      display: 'channel',
      relay: true,
    },
    dlna: {
      enabled: true,
      advertise_ip: '',
      relay: true,
    },
    relay: {
      mode: 'auto',
      max_seconds: 86400,
      segment_seconds: 6,
      window_size: 20,
      ffmpeg: '/usr/bin/ffmpeg',
      allow_private_upstream: true,
    },
  }
}

/** 全部分栏共享的可编辑草稿。 */
export const adminDraft = ref<AppConfig>(defaults())

/** 上次从服务端载入（或保存后重载）的快照，用于判断「有没有未保存的改动」。 */
const baseline = ref(JSON.stringify(adminDraft.value))

export const adminDraftDirty = computed(
  () => JSON.stringify(adminDraft.value) !== baseline.value,
)

/** 上次从服务端配置初始化的来源对象：同一个 cfg 只载入一次。
 *  v-window 的分栏是懒挂载的，切到其他栏时才 mount 其组件，
 *  若每个实例都无条件重置草稿，用户在「基本」里没保存的改动会被悄悄抹掉。 */
let loadedFrom: AdminConfigReply | null = null

/** 用服务端配置重置草稿。Save / Restore 后 AdminView 会重新 load()，各栏据此同步。 */
export function loadAdminDraft(cfg: AdminConfigReply | null) {
  if (!cfg || cfg === loadedFrom) return
  loadedFrom = cfg
  const raw = cfg.config
  const live = raw.live || {}
  const dlna = raw.dlna || {}
  const relay = raw.relay || {}
  adminDraft.value = {
    listen: raw.listen || '0.0.0.0:8088',
    public_base: raw.public_base || 'http://127.0.0.1:8088',
    cookie_file: raw.cookie_file || 'cookie.json',
    cookie_key_file: raw.cookie_key_file,
    quality: raw.quality || 'exhigh',
    netease_identity: raw.netease_identity || 'pc-client',
    window: raw.window || 20,
    loop: raw.loop || 'list',
    stream_mode: raw.stream_mode || 'redirect',
    hotmode_extend_below: raw.hotmode_extend_below ?? 20,
    hotmode_extend_max_fail: raw.hotmode_extend_max_fail ?? 3,
    queue_persist: raw.queue_persist ?? true,
    scrobble: raw.scrobble ?? true,
    scrobble_min_seconds: raw.scrobble_min_seconds ?? 30,
    speakers: (raw.speakers || []).map((s: SpeakerConfig) => ({ ...s })),
    live: {
      subscriptions: (live.subscriptions || []).map((x) => ({ ...x })),
      refresh_minutes: live.refresh_minutes ?? 360,
      display: live.display === 'program' ? 'program' : 'channel',
      relay: live.relay ?? true,
    },
    dlna: {
      enabled: dlna.enabled ?? true,
      advertise_ip: dlna.advertise_ip || '',
      relay: dlna.relay ?? true,
    },
    relay: {
      mode: relay.mode || 'auto',
      max_seconds: relay.max_seconds ?? 86400,
      segment_seconds: relay.segment_seconds ?? 6,
      window_size: relay.window_size ?? 20,
      ffmpeg: relay.ffmpeg || '/usr/bin/ffmpeg',
      allow_private_upstream: relay.allow_private_upstream ?? true,
    },
  }
  baseline.value = JSON.stringify(adminDraft.value)
}

/** 保存成功后把当前值当作新基线（AdminView 随后还会 load 一次，双保险）。 */
export function markAdminDraftSaved() {
  baseline.value = JSON.stringify(adminDraft.value)
}
