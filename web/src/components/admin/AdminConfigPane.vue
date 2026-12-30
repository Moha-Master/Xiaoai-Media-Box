<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import * as api from '../../api/client'
import type { SSHCredentialPublic } from '../../api/types'
import SshCredentialDialog from './SshCredentialDialog.vue'
import AdminPasswordCard from './AdminPasswordCard.vue'
import type { AdminConfigReply, AdminNeteaseRights } from '../../api/client'
import type { SpeakerConfig, XiaomiDevice } from '../../api/types'
import { player } from '../../stores/player'
import { adminDraft, adminDraftDirty, loadAdminDraft, markAdminDraftSaved } from '../../composables/useAdminDraft'

const props = defineProps<{
  cfg: AdminConfigReply | null
  loading: boolean
  /** 各分栏共享同一份草稿，只渲染各自的卡片 */
  section: 'basic' | 'netease' | 'speakers' | 'dlna'
}>()

const emit = defineEmits<{
  saved: [reply: api.AdminPutReply]
}>()

// 表单本地可变状态：三栏共享同一份草稿（见 useAdminDraft），避免互相覆盖。
const form = adminDraft

// 免费试听权益（只读）。查询用的是**运行期生效**的 netease_identity，
// 草稿里改了身份要保存后才会影响读数，所以保存成功后重新拉一次。
const rights = ref<AdminNeteaseRights | null>(null)
const rightsLoading = ref(false)
const rightsError = ref('')
// 倒计时锚点用**客户端**时刻：上游给的 remaining_ms 在响应到达那一刻是准的，
// 之后按本地流逝递减即可，不依赖服务端与浏览器的时钟是否一致。
const rightsAnchor = ref({ at: 0, remaining: 0 })
const nowTick = ref(Date.now())
const RIGHTS_TICK_MS = 30_000
let rightsTimer: ReturnType<typeof setInterval> | null = null
// 上次真正拿到读数（含失败）的时刻：避免反复切标签页把接口打爆。
let rightsLoadedAt = 0
const RIGHTS_MIN_GAP_MS = 30_000

async function loadRights() {
  if (props.section !== 'netease') return
  rightsLoading.value = true
  rightsError.value = ''
  try {
    const r = await api.adminNeteaseRights()
    rights.value = r
    rightsAnchor.value = { at: Date.now(), remaining: r.remaining_ms }
    nowTick.value = Date.now()
  } catch (e) {
    rights.value = null
    rightsError.value = (e as Error).message
  } finally {
    rightsLoading.value = false
    rightsLoadedAt = Date.now()
  }
}

const rightsRemainingMs = computed(() => {
  if (!rights.value) return 0
  return Math.max(0, rightsAnchor.value.remaining - (nowTick.value - rightsAnchor.value.at))
})

const rightsText = computed(() => {
  if (!rights.value) return ''
  const ms = rightsRemainingMs.value
  if (ms <= 0) return '无可用时长'
  const totalMin = Math.floor(ms / 60_000)
  const h = Math.floor(totalMin / 60)
  const m = totalMin % 60
  if (h > 0) return `剩余 ${h} 小时 ${m} 分钟`
  if (m > 0) return `剩余 ${m} 分钟`
  return '不足 1 分钟'
})

// 页面重新可见时补查一次：在手机上领完权益切回来，读数立刻跟上。
// 这是**事件驱动**，没有任何定时轮询；同一分钟内反复切标签页也不会重复请求。
function onRightsVisibility() {
  if (typeof document === 'undefined' || document.visibilityState !== 'visible') return
  if (props.section !== 'netease') return
  if (Date.now() - rightsLoadedAt < RIGHTS_MIN_GAP_MS) return
  void loadRights()
}

onMounted(() => {
  if (props.section !== 'netease') return
  void loadRights()
  rightsTimer = setInterval(() => {
    nowTick.value = Date.now()
  }, RIGHTS_TICK_MS)
  document.addEventListener('visibilitychange', onRightsVisibility)
})

onUnmounted(() => {
  if (rightsTimer) {
    clearInterval(rightsTimer)
    rightsTimer = null
  }
  document.removeEventListener('visibilitychange', onRightsVisibility)
})

// SSH 凭据（脱敏列表，按 speaker id）；私钥/密码不进配置文件
const sshCreds = ref<Record<string, SSHCredentialPublic>>({})
const sshDialogOpen = ref(false)
const speakerDialogError = ref('')

async function loadSSHCreds() {
  try {
    const r = await api.getSSHCredentials()
    sshCreds.value = r.credentials || {}
  } catch {
    sshCreds.value = {}
  }
}

function sshCredLabel() {
  const c = sshCreds.value[speakerForm.value.id]
  if (!c) return '还没有设置凭据'
  const who = c.username || speakerForm.value.ssh_user || 'root'
  return c.type === 'password' ? `密码 · ${who}` : `私钥 · ${who}`
}

function openSSHDialog() {
  if (!speakerForm.value.ssh_host?.trim()) {
    speakerDialogError.value = '请先填写设备地址（SSH），再设置 SSH 凭据。'
    player.error = '请先填写设备地址（SSH），再设置 SSH 凭据。'
    return
  }
  if (!speakerForm.value.id) {
    speakerForm.value.id = randomId()
  }
  speakerDialogError.value = ''
  sshDialogOpen.value = true
}

// 与向导一致：内部 id 随机生成，用户只关心显示名
function randomId() {
  const b = new Uint8Array(6)
  crypto.getRandomValues(b)
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
}

// 进页面就拿一次凭据状态（只读、很轻），用于音箱卡片上的「已设置/未设置」
void loadSSHCreds()

// 音箱编辑弹窗
const speakerDialog = ref(false)
const editingIndex = ref(-1)
const speakerForm = ref<SpeakerConfig>({
  id: '',
  name: '',
  runtime: 'stock',
  control: 'cloud',
  status_mode: 'cloud',
  device_id: '',
  ssh_host: '',
  ssh_user: 'root',
  ubus_timeout: 5,
  media: 'app_ios',
  use_window: true,
  status_poll: 0,
  poll_burst: 0,
  poll_rounds: 0,
})

const showAdvancedSpeaker = ref(false)
const saving = ref(false)
const xiaomiDevices = ref<XiaomiDevice[]>([])
const loadingDevices = ref(false)

const qualityOptions = [
  { title: '极高 (320kbps - exhigh)', value: 'exhigh' },
  { title: '较高 (192kbps - higher)', value: 'higher' },
  { title: '标准 (128kbps - standard)', value: 'standard' },
  { title: '无损 (FLAC - lossless)', value: 'lossless' },
  { title: 'Hi-Res (hires)', value: 'hires' },
  { title: '高清环绕声 (sky)', value: 'sky' },
  { title: '沉浸环绕声 (jyeffect)', value: 'jyeffect' },
  { title: '超清母带 (jymaster)', value: 'jymaster' },
]

// 取直链时声明的客户端身份。上游按 os/appver 两个 header 判定客户端类型，
// 只有判成客户端才按账号的畅听权益结算 VIP 曲；网页端一律只给 20-35 秒试听。
// 默认 pc-client：与登录 jar、播放记录写回保持同一套桌面端身份。
const identityOptions = [
  { title: 'PC 桌面客户端 (pc-client) - 推荐', value: 'pc-client' },
  { title: '安卓客户端 (android)', value: 'android' },
  { title: 'iOS 客户端 (ios)', value: 'ios' },
  { title: '网页端 (web) - VIP 曲可能无法播放', value: 'web' },
]

const loopOptions = [  { title: '列表循环 (list)', value: 'list' },
  { title: '单曲循环 (single)', value: 'single' },
  { title: '随机播放 (shuffle)', value: 'shuffle' },
  { title: '不循环 (none)', value: 'none' },
]

const streamModeOptions = [
  { title: '重定向到 CDN (redirect - 推荐)', value: 'redirect' },
  { title: '代理转发音频流 (proxy - 适合音箱与外网隔离环境)', value: 'proxy' },
  { title: '服务端中继转码 (relay - ffmpeg 转 audio-only，设备最省内存)', value: 'relay' },
]

// 中继转码模式：DLNA 投屏 /dm/、直播与网易云 /sr/ 共用（顶层 relay 块）。
const relayModeOptions = [
  { title: '自动（按 URL 判定，推荐）', value: 'auto' },
  { title: '有界（点播/单文件，播完即停）', value: 'bounded' },
  { title: '无界（直播流，滚动窗口）', value: 'unbounded' },
]

const controlOptions = [
  { title: '小米云端控制 (cloud - 官方通道)', value: 'cloud' },
  { title: '局域网 SSH 控制 (ssh - 需要音箱 root 权限)', value: 'ssh' },
]

const runtimeOptions = [
  { title: '原厂固件 (stock - 官方 mediaplayer)', value: 'stock' },
  { title: '增强固件 (enhanced - 替换为自研 mediaplayer 壳)', value: 'enhanced' },
]

const statusModeOptions = [
  { title: '音箱主动推送 (push - 需要增强固件或上报脚本)', value: 'push' },
  { title: '小米云端轮询 (cloud - 每 60 秒回读状态)', value: 'cloud' },
  { title: 'SSH 定时轮询 (ssh)', value: 'ssh' },
  { title: '关闭状态感知 (none - 仅本地计时)', value: 'none' },
]

watch(
  () => props.cfg,
  (c) => loadAdminDraft(c),
  { immediate: true },
)

async function loadCloudDevices() {
  loadingDevices.value = true
  try {
    const res = await api.getXiaomiDevices()
    xiaomiDevices.value = res.devices || []
  } catch {
    xiaomiDevices.value = []
  } finally {
    loadingDevices.value = false
  }
}

function openAddSpeaker() {
  editingIndex.value = -1
  speakerDialogError.value = ''
  const nextIdx = form.value.speakers.length + 1
  speakerForm.value = {
    id: randomId(),
    name: `音箱 ${nextIdx}`,
    runtime: 'stock',
    control: 'cloud',
    status_mode: 'cloud',
    device_id: '',
    ssh_host: '192.168.1.20',
    ssh_user: 'root',
    ubus_timeout: 5,
    media: 'app_ios',
    use_window: true,
    status_poll: 0,
    poll_burst: 0,
    poll_rounds: 0,
  }
  showAdvancedSpeaker.value = false
  speakerDialog.value = true
  loadCloudDevices()
}

function openEditSpeaker(idx: number) {
  editingIndex.value = idx
  speakerDialogError.value = ''
  const target = form.value.speakers[idx]
  speakerForm.value = {
    ...target,
    runtime: target.runtime || 'stock',
    status_mode:
      target.status_mode ||
      (target.runtime === 'enhanced' ? 'push' : target.control === 'ssh' ? 'ssh' : 'cloud'),
    use_window: target.use_window ?? true,
    status_poll: target.status_poll ?? 0,
    poll_burst: target.poll_burst ?? 0,
    poll_rounds: target.poll_rounds ?? 0,
  }
  showAdvancedSpeaker.value = false
  speakerDialog.value = true
  loadCloudDevices()
}

function saveSpeaker() {
  speakerDialogError.value = ''
  const sp = { ...speakerForm.value }
  sp.id = sp.id.trim()
  sp.name = sp.name.trim()

  if (!sp.name) {
    speakerDialogError.value = '必须填写音箱名称。'
    return
  }
  if (!sp.id) {
    sp.id = randomId()
  }

  // 检查 ID 重复
  const duplicate = form.value.speakers.some((item, i) => i !== editingIndex.value && item.id === sp.id)
  if (duplicate) {
    speakerDialogError.value = `音箱内部 ID 重复：${sp.id}`
    return
  }

  // 控制通道决定 media；SSH 轮询只是状态通道，不需要改 media。
  if (sp.control === 'ssh') {
    sp.media = sp.media || 'common'
  } else if (sp.control === 'cloud') {
    sp.media = sp.media || 'app_ios'
  }
  // 只要有一根轴用到 SSH（控制或状态），就必须有地址和凭据。
  if (sp.control === 'ssh' || sp.status_mode === 'ssh') {
    if (!sp.ssh_host?.trim()) {
      speakerDialogError.value = '当前音箱的控制或状态通道使用 SSH，请填写设备地址（SSH）。'
      return
    }
    // 凭据状态严格门禁：缺凭据绝对不允许退出音箱配置
    const cred = sshCreds.value[sp.id]
    if (!cred || !cred.type) {
      speakerDialogError.value = '当前音箱还没有 SSH 凭据。请在下方点击「设置 SSH 凭据」完成设置。'
      return
    }
  }
  if (sp.status_mode === 'cloud' && sp.control !== 'cloud' && !sp.device_id?.trim()) {
    speakerDialogError.value = '状态感知选择云端轮询时，需要填写小米 Device ID。'
    return
  }

  if (editingIndex.value >= 0) {
    form.value.speakers[editingIndex.value] = sp
  } else {
    form.value.speakers.push(sp)
  }
  speakerDialog.value = false
}

function removeSpeaker(idx: number) {
  if (form.value.speakers.length <= 1) {
    player.error = '至少需要保留一台音箱。'
    return
  }
  form.value.speakers.splice(idx, 1)
}

function moveSpeaker(idx: number, delta: number) {
  const target = idx + delta
  if (target < 0 || target >= form.value.speakers.length) return
  const item = form.value.speakers.splice(idx, 1)[0]
  form.value.speakers.splice(target, 0, item)
}

async function submitConfig() {
  // 基础校验
  if (!form.value.speakers.length) {
    player.error = '还没有音箱，至少添加一台。'
    return
  }
  const seenIds = new Set<string>()
  for (const sp of form.value.speakers) {
    if (!sp.id) {
      player.error = '音箱 ID 不能为空。'
      return
    }
    if (seenIds.has(sp.id)) {
      player.error = `音箱 ID 重复：${sp.id}`
      return
    }
    seenIds.add(sp.id)
    if (sp.control === 'ssh' || sp.status_mode === 'ssh') {
      if (!sp.ssh_host?.trim()) {
        player.error = `音箱 ${sp.name} 的控制或状态通道使用 SSH，请填写设备地址（SSH）。`
        return
      }
      const cred = sshCreds.value[sp.id]
      if (!cred || !cred.type) {
        player.error = `音箱 ${sp.name} 还没有 SSH 凭据，请在卡片上点击「设置 SSH 凭据」。`
        return
      }
    }
    if (sp.status_mode === 'cloud' && sp.control !== 'cloud' && !sp.device_id?.trim()) {
      player.error = `音箱 ${sp.name} 的状态感知选择了云端轮询，需要填写小米 Device ID。`
      return
    }
  }

  saving.value = true
  try {
    const res = await api.adminPutConfig(form.value as unknown as Record<string, unknown>)
    markAdminDraftSaved()
    emit('saved', res)
    // 身份/账号相关项可能刚改过（netease_identity 是热生效），重新读一次权益。
    if (props.section === 'netease') void loadRights()
  } catch (e) {
    player.error = (e as Error).message
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="d-flex flex-column ga-4">
    <!-- 基本：服务级设置（监听 / 取流 / 播放窗口 / 持久化） -->
    <v-card v-if="section === 'basic'" variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2">
        <v-icon icon="$settings" size="20" color="primary" /> 全局服务设置
      </v-card-title>
      <v-card-text>
        <v-row dense>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.listen"
              label="监听地址"
              density="compact"
              hint="例如 0.0.0.0:8088 或 127.0.0.1:8088"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.public_base"
              label="音箱取流地址"
              density="compact"
              hint="音箱访问音频流使用的地址，例如 http://192.168.1.10:8088"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-select
              v-model="form.loop"
              label="默认循环模式"
              :items="loopOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="新音箱使用的默认循环模式。"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-select
              v-model="form.stream_mode"
              label="音频取流通道"
              :items="streamModeOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="relay 会把音乐也走服务端 ffmpeg 转码，起播多等 2~6 秒。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.window"
              type="number"
              label="音箱播放窗口大小"
              density="compact"
              min="1"
              max="200"
              hint="一次下发给音箱的曲目数，默认 20 首。"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-switch
              v-model="form.queue_persist"
              label="播放队列快照持久化"
              color="primary"
              density="compact"
              hint="重启后恢复播放队列和进度，不自动开始播放。"
              persistent-hint
            />
          </v-col>
        </v-row>
        <!-- 中继转码参数：DLNA 投屏 /dm/、直播与网易云 /sr/ 共用；保存即热生效 -->
        <v-expansion-panels variant="accordion" class="mt-2">
          <v-expansion-panel title="中继转码参数（高级）">
            <v-expansion-panel-text>
              <v-row dense>
                <v-col cols="12" md="6">
                  <v-select
                    v-model="form.relay!.mode"
                    label="转码模式"
                    :items="relayModeOptions"
                    item-title="title"
                    item-value="value"
                    density="compact"
                    hint="自动：URL 含 .m3u8/.ts 按无界直播转，其余按有界点播转。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="form.relay!.segment_seconds"
                    type="number"
                    label="分片长度（秒）"
                    density="compact"
                    min="2"
                    max="30"
                    hint="HLS 分片时长，默认 6 秒。调大可降低设备端内存占用（10 秒实测更稳），代价是起播/换线慢几秒。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="form.relay!.window_size"
                    type="number"
                    label="滚动窗口（分片数）"
                    density="compact"
                    min="5"
                    max="100"
                    hint="无界流保留的分片数，默认 20。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="form.relay!.max_seconds"
                    type="number"
                    label="转码时长上限（秒）"
                    density="compact"
                    min="0"
                    max="86400"
                    hint="有界流转码上限（ffmpeg -t），0 = 86400（24h）。不要调小——长视频会被截断。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-switch
                    v-model="form.relay!.allow_private_upstream"
                    label="允许私网上游"
                    color="primary"
                    density="compact"
                    hint="投局域网 NAS 等内容需要开启；回环、链路本地、组播地址永远禁止。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model="form.relay!.ffmpeg"
                    label="ffmpeg 路径"
                    density="compact"
                    hint="需支持 aac 编码与 HLS muxer；留空 = /usr/bin/ffmpeg。"
                    persistent-hint
                  />
                </v-col>
              </v-row>
            </v-expansion-panel-text>
          </v-expansion-panel>
        </v-expansion-panels>
      </v-card-text>
    </v-card>

    <!-- 访问密码（基本）：独立于 config.json，改完立即生效 -->
    <AdminPasswordCard v-if="section === 'basic'" />

    <!-- 免费试听权益（只读）：「看广告免费听」剩余时长，决定 VIP 曲能否整首播放 -->
    <v-card v-if="section === 'netease'" variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2">
        <v-icon icon="$time" size="20" color="primary" /> 免费试听权益
        <v-spacer />
        <v-btn
          size="small"
          variant="text"
          prepend-icon="$refresh"
          :loading="rightsLoading"
          @click="loadRights"
        >
          刷新
        </v-btn>
      </v-card-title>
      <v-card-text>
        <div class="d-flex align-center flex-wrap ga-2">
          <span v-if="rightsLoading && !rights" class="text-body-2 mb-dim">正在查询…</span>
          <span v-else-if="rightsError" class="text-body-2 text-error">{{ rightsError }}</span>
          <v-chip
            v-else-if="rights"
            size="small"
            variant="tonal"
            :color="rightsRemainingMs > 0 ? 'primary' : 'surface-variant'"
          >
            {{ rightsText }}
          </v-chip>
          <span v-else class="text-body-2 mb-dim">尚未查询</span>
          <span v-if="rights && rights.upper_limit" class="text-caption mb-dim">（已达今日上限）</span>
        </div>
        <div class="text-caption mb-dim mt-2">
          按当前客户端身份查询网易云「看广告免费听」权益；额度用完后 VIP 曲只提供试听片段。
        </div>
      </v-card-text>
    </v-card>

    <!-- 网易云：音质 / 心动续杯 / 播放记录写回 / 认证文件 -->
    <v-card v-if="section === 'netease'" variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2">
        <v-icon icon="$music" size="20" color="primary" /> 网易云播放设置
      </v-card-title>
      <v-card-text>
        <v-row dense>
          <v-col cols="12" md="6">
            <v-select
              v-model="form.quality"
              label="音质级别"
              :items="qualityOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="设置希望获得的最高音质；实际音质取决于歌曲和账号权益。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-select
              v-model="form.netease_identity"
              label="客户端身份"
              :items="identityOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="请求网易云直链时使用的客户端身份。影响可播放的曲目与音质，保存后立即生效。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.cookie_file"
              label="网易云 Cookie 存储路径"
              density="compact"
              hint="加密存储的认证文件，默认 cookie.json"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.hotmode_extend_below"
              type="number"
              label="心动模式追加阈值"
              density="compact"
              hint="剩余曲目不足该数量时自动追加推荐。填 0 时使用播放窗口大小。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.hotmode_extend_max_fail"
              type="number"
              label="心动模式最大重试次数"
              density="compact"
              hint="推荐接口连续失败达到该次数后停止心动模式，默认 3 次。"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-switch
              v-model="form.scrobble"
              label="写回播放记录"
              color="primary"
              density="compact"
              hint="将播放记录写入网易云「最近播放 / 听歌排行」。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.scrobble_min_seconds"
              type="number"
              label="上报最低播放秒数"
              density="compact"
              min="1"
              max="3600"
              hint="播放达到该时长后计入记录，默认 30 秒。"
              persistent-hint
            />
          </v-col>
        </v-row>
      </v-card-text>
    </v-card>

    <!-- 音箱列表管理卡片 -->
    <v-card v-if="section === 'speakers'" variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2">
        <v-icon icon="$device" size="20" color="primary" /> 音箱配置列表 (speakers)
        <v-spacer />
        <v-btn color="primary" variant="tonal" size="small" prepend-icon="$plus" @click="openAddSpeaker">
          添加音箱
        </v-btn>
      </v-card-title>
      <v-card-text>
        <div class="d-flex flex-column ga-2">
          <v-card
            v-for="(sp, idx) in form.speakers"
            :key="sp.id || idx"
            variant="outlined"
            class="pa-3 mb-speaker-card"
          >
            <div class="d-flex align-center justify-space-between flex-wrap ga-2">
              <div class="d-flex align-center ga-2 min-w-0">
                <v-avatar size="28" :color="sp.runtime === 'enhanced' ? 'secondary' : sp.control === 'ssh' ? 'accent' : sp.control === 'cloud' ? 'primary' : 'surface-variant'">
                  <v-icon size="16" :icon="sp.runtime === 'enhanced' ? '$laptop' : sp.control === 'ssh' ? '$device' : sp.control === 'cloud' ? '$phone' : '$musicNote'" />
                </v-avatar>
                <div>
                  <div class="text-body-medium font-weight-medium">
                    {{ sp.name }}
                    <span class="text-caption mb-dim font-weight-regular ml-1">({{ sp.id }})</span>
                  </div>
                  <div class="text-caption mb-dim d-flex align-center flex-wrap ga-1 mt-0-5">
                    <v-chip size="x-small" variant="tonal" :color="sp.runtime === 'enhanced' ? 'secondary' : 'surface-variant'">
                      {{ sp.runtime === 'enhanced' ? '增强固件' : '原厂固件' }}
                    </v-chip>
                    <span v-if="sp.control === 'cloud'">
                      云端通道 · {{ sp.device_id || '（自动匹配在线音箱）' }} · 通道: {{ sp.media || 'app_ios' }}
                    </span>
                    <span v-else-if="sp.control === 'ssh'">
                      SSH 局域网 · 目标：{{ sp.ssh_host || '—' }} · 通道：{{ sp.media || 'common' }}
                    </span>
                    <span v-else>
                      虚拟模式 (noop)
                    </span>
                    <v-chip
                      size="x-small"
                      variant="tonal"
                      class="ml-1"
                      :color="sp.status_mode === 'push' ? 'accent' : sp.status_mode === 'none' ? 'surface-variant' : 'primary'"
                    >
                      {{ sp.status_mode === 'push' ? '主动推送' : sp.status_mode === 'none' ? '关闭回读' : sp.status_mode === 'ssh' ? 'SSH 轮询' : '云端轮询' }}
                    </v-chip>
                  </div>
                </div>
              </div>

              <div class="d-flex align-center ga-1">
                <v-btn icon="$up" size="x-small" variant="text" :disabled="idx === 0" @click="moveSpeaker(idx, -1)" />
                <v-btn
                  icon="$down"
                  size="x-small"
                  variant="text"
                  :disabled="idx === form.speakers.length - 1"
                  @click="moveSpeaker(idx, 1)"
                />
                <v-btn icon="$edit" size="x-small" variant="text" color="primary" @click="openEditSpeaker(idx)" />
                <v-btn
                  icon="$remove"
                  size="x-small"
                  variant="text"
                  color="error"
                  :disabled="form.speakers.length <= 1"
                  @click="removeSpeaker(idx)"
                />
              </div>
            </div>
          </v-card>
        </div>
      </v-card-text>
    </v-card>

    <!-- DLNA 投屏：控制点（B站/电视系统等）把内容投给音箱时，本服务充当
         DLNA 渲染器（DMR）。转码参数在「基本」栏的中继转码参数里（共用管线）；
         本栏只有 SSDP 绑定相关的两项需要重启。 -->
    <v-card v-if="section === 'dlna'" variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2">
        <v-icon icon="$cast" size="20" color="primary" /> DLNA 投屏（电视投屏）
      </v-card-title>
      <v-card-text>
        <v-alert type="info" variant="tonal" density="compact" class="mb-3">
          手机/电视上的投屏入口（如 B站的「投屏」）会把本服务当作 DLNA 渲染器发现并投放内容；
          服务端转成纯音频 HLS 后由音箱播放。转码参数（分片长度等）在「基本」栏的
          「中继转码参数」里，保存即生效；本栏的<strong>启用开关与广播地址</strong>修改后需要重启服务。
        </v-alert>
        <v-row dense>
          <v-col cols="12" md="6">
            <v-switch
              v-model="form.dlna!.enabled"
              label="启用 DLNA 投屏"
              color="primary"
              density="compact"
              hint="关闭后不监听 SSDP/SOAP、不转码，投屏入口消失。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.dlna!.advertise_ip"
              label="广播地址"
              density="compact"
              hint="SSDP 广播与分片拉流使用的局域网 IP；留空自动探测，不要填回环地址。"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-switch
              v-model="form.dlna!.relay"
              label="服务端转码（推荐）"
              color="primary"
              density="compact"
              hint="开启后投屏内容经 ffmpeg 转成纯音频再送音箱，视频流不会把紧内存设备压到 OOM。关闭则设备直连原始 URL——只建议性能充裕的设备（智能屏等）关闭，设备稳定性由自己负责。"
              persistent-hint
            />
          </v-col>
        </v-row>
      </v-card-text>
    </v-card>

    <!-- 保存按钮条：各栏共享同一份草稿，保存会一次性提交所有设置分栏；
         电视直播订阅是唯一热生效的独立配置块，在它自己的分栏里保存。 -->
    <div class="d-flex align-center justify-end ga-3 py-2 flex-wrap">
      <span v-if="adminDraftDirty" class="text-caption" style="color: rgb(var(--v-theme-warning))">
        有未保存的改动
      </span>
      <span class="text-caption mb-dim">保存会提交全部分栏的配置并热生效；仅监听地址、DLNA 投屏开关/广播地址需要重启。</span>
      <v-btn color="primary" variant="flat" size="large" prepend-icon="$ok" :loading="saving" @click="submitConfig">
        保存配置
      </v-btn>
    </div>

    <!-- 编辑音箱对话框 -->
    <v-dialog v-model="speakerDialog" max-width="600" persistent>
      <v-card :title="editingIndex >= 0 ? `编辑音箱: ${speakerForm.name}` : '添加新音箱'" variant="flat" color="surface">
        <v-card-text>
          <v-alert
            v-if="speakerDialogError"
            type="error"
            variant="tonal"
            density="compact"
            class="mb-3"
            closable
            @click:close="speakerDialogError = ''"
          >
            {{ speakerDialogError }}
          </v-alert>
          <v-row dense>
            <v-col cols="12" md="6">
              <v-text-field
                v-model="speakerForm.id"
                label="内部 ID（一般不用改）"
                density="compact"
                hint="自动生成，用于 HA 集成和快照文件名。"
                persistent-hint
              />
            </v-col>
            <v-col cols="12" md="6">
              <v-text-field
                v-model="speakerForm.name"
                label="显示名称"
                density="compact"
                hint="例如 客厅、书房小爱"
                persistent-hint
              />
            </v-col>

            <v-col cols="12" md="6">
              <v-select
                v-model="speakerForm.runtime"
                label="运行模式"
                :items="runtimeOptions"
                item-title="title"
                item-value="value"
                density="compact"
                hint="音箱上运行的固件类型。增强固件支持增量加歌。"
                persistent-hint
              />
            </v-col>
            <v-col cols="12" md="6">
              <v-select
                v-model="speakerForm.control"
                label="控制方式"
                :items="controlOptions"
                item-title="title"
                item-value="value"
                density="compact"
                hint="控制指令通过小米云端或局域网 SSH 下发。"
                persistent-hint
              />
            </v-col>

            <v-col cols="12">
              <v-select
                v-model="speakerForm.status_mode"
                label="状态感知方式"
                :items="statusModeOptions"
                item-title="title"
                item-value="value"
                density="compact"
                :hint="speakerForm.status_mode === 'push'
                  ? (speakerForm.runtime === 'enhanced'
                      ? '增强固件内置状态上报。请在音箱的 /data/etc/mediaplayer_shell.conf 中填写 report_url 和 report_token。'
                      : '原厂固件需要在音箱上运行 scripts/state_reporter.sh，配置位于 /data/etc/state_reporter.conf。')
                  : speakerForm.status_mode === 'cloud'
                  ? '通过小米云端每 60 秒回读一次状态。'
                  : speakerForm.status_mode === 'ssh'
                  ? '通过 SSH 定时回读状态，需要填写设备地址（SSH）和凭据。'
                  : '关闭状态回读，仅按服务端本地计时估算。'"
                persistent-hint
              />
            </v-col>

            <!-- 云端专属配置 -->
            <template v-if="speakerForm.control === 'cloud'">
              <v-col cols="12">
                <v-combobox
                  v-model="speakerForm.device_id"
                  label="小米云端 Device ID (UUID)"
                  :items="xiaomiDevices.map((d) => ({ title: `${d.name} (${d.device_id}) [${d.presence}]`, value: d.device_id }))"
                  item-title="title"
                  item-value="value"
                  :return-object="false"
                  density="compact"
                  hint="可从列表选择名下音箱，或直接填写 UUID。留空时自动选择唯一在线的音箱。"
                  persistent-hint
                  :loading="loadingDevices"
                >
                  <template #append>
                    <v-btn size="x-small" variant="text" icon="$refresh" :loading="loadingDevices" @click="loadCloudDevices" />
                  </template>
                </v-combobox>
              </v-col>
              <v-col cols="12" md="6">
                <v-text-field
                  v-model="speakerForm.media"
                  label="音频播放通道"
                  density="compact"
                  hint="云端默认 app_ios"
                  persistent-hint
                />
              </v-col>
            </template>

            <!-- SSH 相关配置：控制走 SSH 或状态走 SSH 轮询，任一成立都要填 -->
            <template v-if="speakerForm.control === 'ssh' || speakerForm.status_mode === 'ssh'">
              <v-col cols="12" md="6">
                <v-text-field
                  v-model="speakerForm.ssh_host"
                  label="设备地址"
                  density="compact"
                  hint="局域网 IP 或 域名[:端口]，不用写 user@"
                  persistent-hint
                />
              </v-col>
              <v-col cols="12" md="6">
                <v-text-field
                  v-model="speakerForm.ssh_user"
                  label="SSH 用户名"
                  density="compact"
                  hint="默认 root"
                  persistent-hint
                />
              </v-col>
              <v-col cols="12" md="8">
                <div class="d-flex align-center ga-2 mt-2 flex-wrap">
                  <v-chip size="small" variant="tonal" :color="sshCreds[speakerForm.id] ? 'accent' : 'warning'">
                    {{ sshCredLabel() }}
                  </v-chip>
                  <v-btn size="small" variant="tonal" prepend-icon="$key" @click="openSSHDialog">
                    设置 SSH 凭据
                  </v-btn>
                </div>
                <div class="text-caption mb-dim mt-1">
                  私钥和密码加密保存在服务端，不会写入配置文件。
                </div>
              </v-col>
              <v-col cols="12" md="4">
                <v-text-field
                  v-model.number="speakerForm.ubus_timeout"
                  type="number"
                  label="ubus 超时秒数"
                  density="compact"
                  hint="默认 5 秒"
                  persistent-hint
                />
              </v-col>
              <v-col v-if="speakerForm.control === 'ssh'" cols="12" md="4">
                <v-text-field
                  v-model="speakerForm.media"
                  label="音频通道"
                  density="compact"
                  hint="SSH 默认 common"
                  persistent-hint
                />
              </v-col>
            </template>

            <!-- 高级选项折叠 -->
            <v-col cols="12">
              <v-btn
                variant="text"
                size="small"
                :prepend-icon="showAdvancedSpeaker ? '$up' : '$down'"
                class="px-0 mt-2"
                @click="showAdvancedSpeaker = !showAdvancedSpeaker"
              >
                {{ showAdvancedSpeaker ? '收起高级回读设置' : '展开高级回读设置' }}
              </v-btn>
            </v-col>

            <template v-if="showAdvancedSpeaker">
              <v-col cols="12" md="6">
                <v-switch
                  v-model="speakerForm.use_window"
                  label="整窗下发"
                  color="primary"
                  density="compact"
                  hint="开启后一次下发整组曲目。默认开启。"
                  persistent-hint
                />
              </v-col>
              <v-col cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.status_poll"
                  type="number"
                  label="稳态回读间隔秒数"
                  density="compact"
                  :disabled="speakerForm.status_mode === 'push' || speakerForm.status_mode === 'none'"
                  :hint="speakerForm.status_mode === 'push'
                    ? '主动推送模式由音箱心跳保活，无需回读。'
                    : speakerForm.status_mode === 'none'
                    ? '状态回读已关闭。'
                    : '填 0 使用通道默认间隔 60 秒；填 -1 关闭探测。'"
                  persistent-hint
                />
              </v-col>
              <v-col v-if="speakerForm.status_mode !== 'push' && speakerForm.status_mode !== 'none'" cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.poll_burst"
                  type="number"
                  label="操作后加密回读间隔秒数"
                  density="compact"
                  hint="填 0 使用默认值 5 秒。仅轮询模式生效。"
                  persistent-hint
                />
              </v-col>
              <v-col v-if="speakerForm.status_mode !== 'push' && speakerForm.status_mode !== 'none'" cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.poll_rounds"
                  type="number"
                  label="加密回读轮数"
                  density="compact"
                  hint="填 0 使用默认值 3 轮。仅轮询模式生效。"
                  persistent-hint
                />
              </v-col>

              <!-- 推送模式：这四项是「服务端判定用的期望值」，必须与音箱上
                   /data/etc/state_reporter.conf 一致，否则会把正常心跳误判成离线 -->
              <template v-if="speakerForm.status_mode === 'push'">
                <v-col cols="12">
                  <div class="text-caption mb-dim">
                    音箱上报节奏需与 <code>/data/etc/state_reporter.conf</code> 一致。静默判离线阈值按
                    max(3×播放心跳, 2×空闲心跳) 计算。
                  </div>
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_interval"
                    type="number"
                    label="上报脚本采样间隔秒数"
                    density="compact"
                    hint="填 0 使用默认值 5 秒。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_hb_play"
                    type="number"
                    label="播放中心跳秒数"
                    density="compact"
                    hint="填 0 使用默认值 15 秒。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_hb_idle"
                    type="number"
                    label="暂停/空闲心跳秒数"
                    density="compact"
                    hint="填 0 使用默认值 30 秒。"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_seek_tol_ms"
                    type="number"
                    label="位置异常容差毫秒"
                    density="compact"
                    hint="填 0 使用默认值 8 秒。用于校正位置偏差。"
                    persistent-hint
                  />
                </v-col>
              </template>
            </template>
          </v-row>
        </v-card-text>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="speakerDialog = false">取消</v-btn>
          <v-btn color="primary" variant="flat" @click="saveSpeaker">确定</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>

    <SshCredentialDialog
      v-model="sshDialogOpen"
      :speaker-id="speakerForm.id"
      :host="speakerForm.ssh_host || ''"
      :username="speakerForm.ssh_user || 'root'"
      @saved="loadSSHCreds()"
    />
  </div>
</template>

<style scoped>
.mb-speaker-card {
  border-color: var(--mb-line-weak);
  background: var(--mb-tint);
}
</style>
