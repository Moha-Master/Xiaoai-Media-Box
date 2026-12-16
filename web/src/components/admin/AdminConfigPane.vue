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
  /** 当前分栏：三栏共享同一份草稿，只渲染各自的卡片 */
  section: 'basic' | 'netease' | 'speakers'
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
  if (!c) return '未设置凭据'
  const who = c.username || speakerForm.value.ssh_user || 'root'
  return c.type === 'password' ? `密码 · ${who}` : `私钥 · ${who}`
}

function openSSHDialog() {
  if (!speakerForm.value.ssh_host?.trim()) {
    speakerDialogError.value = '先填设备地址（ssh_host），再设置 SSH 凭据'
    player.error = '先填设备地址（ssh_host），再设置 SSH 凭据'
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
  { title: 'PC 桌面客户端 (pc-client) —— 推荐', value: 'pc-client' },
  { title: '安卓客户端 (android)', value: 'android' },
  { title: 'iOS 客户端 (ios)', value: 'ios' },
  { title: '网页端 (web) —— 仅 30 秒试听', value: 'web' },
]

const loopOptions = [  { title: '列表循环 (list)', value: 'list' },
  { title: '单曲循环 (single)', value: 'single' },
  { title: '随机播放 (shuffle)', value: 'shuffle' },
  { title: '不循环 (none)', value: 'none' },
]

const streamModeOptions = [
  { title: '302 重定向到 CDN (redirect - 推荐，NAS 零带宽消耗)', value: 'redirect' },
  { title: '代理转发音频流 (proxy - 适合音箱与外网隔离环境)', value: 'proxy' },
]

const controlOptions = [
  { title: '小米云端控制 (cloud - 官方通道，免 SSH/免破解固件)', value: 'cloud' },
  { title: '局域网 SSH 控制 (ssh - 直接 ubus 指令，需音箱 root)', value: 'ssh' },
]

const runtimeOptions = [
  { title: '原厂固件 (stock - 官方 mediaplayer)', value: 'stock' },
  { title: '增强固件 (enhanced - 替换为自研 mediaplayer 壳)', value: 'enhanced' },
]

const statusModeOptions = [
  { title: '设备主动推送 (push - 需增强固件/上报脚本，毫秒级感知)', value: 'push' },
  { title: '小米云端轮询 (cloud - 官方通道，每 60 秒稳态回读)', value: 'cloud' },
  { title: 'SSH 定时轮询 (ssh - 传统 SSH 轮询通道)', value: 'ssh' },
  { title: '关闭状态感知 (none - 纯本地推算计时)', value: 'none' },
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
    speakerDialogError.value = '必须填写音箱显示名称'
    return
  }
  if (!sp.id) {
    sp.id = randomId()
  }

  // 检查 ID 重复
  const duplicate = form.value.speakers.some((item, i) => i !== editingIndex.value && item.id === sp.id)
  if (duplicate) {
    speakerDialogError.value = `音箱内部 ID 重复: ${sp.id}`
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
      speakerDialogError.value = '当前音箱的控制或状态通道使用 SSH，但未填写设备地址 (ssh_host)'
      return
    }
    // 凭据状态严格门禁：缺凭据绝对不允许退出音箱配置
    const cred = sshCreds.value[sp.id]
    if (!cred || !cred.type) {
      speakerDialogError.value = '当前音箱未设置 SSH 凭据（私钥或密码）。请点击下方「设置 SSH 凭据」完成设置后方可确定退出。'
      return
    }
  }
  if (sp.status_mode === 'cloud' && sp.control !== 'cloud' && !sp.device_id?.trim()) {
    speakerDialogError.value = '状态感知选了「云端轮询」但控制方式不是云端，需要填写小米 Device ID'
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
    player.error = '至少需要保留一台音箱'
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
    player.error = '音箱列表不能为空'
    return
  }
  const seenIds = new Set<string>()
  for (const sp of form.value.speakers) {
    if (!sp.id) {
      player.error = '音箱 ID 不能为空'
      return
    }
    if (seenIds.has(sp.id)) {
      player.error = `音箱 ID 重复: ${sp.id}`
      return
    }
    seenIds.add(sp.id)
    if (sp.control === 'ssh' || sp.status_mode === 'ssh') {
      if (!sp.ssh_host?.trim()) {
        player.error = `音箱 ${sp.name} 的控制或状态通道使用 SSH，但未填写 SSH 目标主机`
        return
      }
      const cred = sshCreds.value[sp.id]
      if (!cred || !cred.type) {
        player.error = `音箱 ${sp.name} 未设置 SSH 凭据，请点击卡片上的「设置 SSH 凭据」设置后再保存`
        return
      }
    }
    if (sp.status_mode === 'cloud' && sp.control !== 'cloud' && !sp.device_id?.trim()) {
      player.error = `音箱 ${sp.name} 的状态感知选了云端轮询，需要填写小米 Device ID`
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
              label="监听地址 (listen)"
              density="compact"
              hint="例如 0.0.0.0:8088 或 127.0.0.1:8088"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.public_base"
              label="设备访问基地址 (public_base)"
              density="compact"
              hint="音箱拉取歌曲流访问的 HTTP 地址，如 http://192.168.1.10:8088"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-select
              v-model="form.loop"
              label="默认循环模式 (loop)"
              :items="loopOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="初始播放列表模式"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-select
              v-model="form.stream_mode"
              label="音频取流通道 (stream_mode)"
              :items="streamModeOptions"
              item-title="title"
              item-value="value"
              density="compact"
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.window"
              type="number"
              label="设备播放窗口大小 (window)"
              density="compact"
              min="1"
              max="200"
              hint="一次下发给设备的曲目数，默认 20 首（与小爱硬件容量一致）"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-switch
              v-model="form.queue_persist"
              label="播放队列快照持久化 (queue_persist)"
              color="primary"
              density="compact"
              hint="重启后自动恢复列表与进度（恢复时不自动出声）"
              persistent-hint
            />
          </v-col>
        </v-row>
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
          按当前生效的客户端身份（{{ form.netease_identity }}）查询网易云「看广告免费听」权益；额度用完后 VIP 曲只会播放试听片段。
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
              label="音质级别 (quality)"
              :items="qualityOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="网易云解析时的目标音质（畅听权益内的 VIP 曲固定给标准 128k）"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-select
              v-model="form.netease_identity"
              label="客户端身份 (netease_identity)"
              :items="identityOptions"
              item-title="title"
              item-value="value"
              density="compact"
              hint="决定按哪一端申领播放权益；换身份会改变可播范围，改完立即生效"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model="form.cookie_file"
              label="网易云 Cookie 存储路径 (cookie_file)"
              density="compact"
              hint="加密存储的认证文件，默认 cookie.json"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.hotmode_extend_below"
              type="number"
              label="心动续杯触发阈值 (hotmode_extend_below)"
              density="compact"
              hint="当前曲之后剩余歌曲不足该数值时自动追加一批推荐，0=跟随 window"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.hotmode_extend_max_fail"
              type="number"
              label="心动续杯最大重试 (hotmode_extend_max_fail)"
              density="compact"
              hint="推荐 API 连续失败达此前缀次后退出续杯，默认 3"
              persistent-hint
            />
          </v-col>

          <v-col cols="12" md="6">
            <v-switch
              v-model="form.scrobble"
              label="写回播放记录 (scrobble)"
              color="primary"
              density="compact"
              hint="把真实播放写入网易云「最近播放 / 听歌排行」；走桌面客户端 NCBL 通道，非官方接口"
              persistent-hint
            />
          </v-col>
          <v-col cols="12" md="6">
            <v-text-field
              v-model.number="form.scrobble_min_seconds"
              type="number"
              label="上报最低播放秒数 (scrobble_min_seconds)"
              density="compact"
              min="1"
              max="3600"
              hint="不足该时长的切歌/试听不计入，默认 30 秒（网易云的计数口径）；整首不足该时长的按完整播完算"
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
                      SSH 局域网 · 目标: {{ sp.ssh_host || '—' }} · 通道: {{ sp.media || 'common' }}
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
                      {{ sp.status_mode === 'push' ? '主动推送' : sp.status_mode === 'none' ? '关闭回读' : sp.status_mode === 'ssh' ? 'SSH轮询' : '云端轮询' }}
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

    <!-- 保存按钮条：三栏共享同一份草稿，保存会一次性提交所有设置分栏；
         电视直播订阅是唯一热生效的独立配置块，在它自己的分栏里保存。 -->
    <div class="d-flex align-center justify-end ga-3 py-2 flex-wrap">
      <span v-if="adminDraftDirty" class="text-caption" style="color: rgb(var(--v-theme-warning))">
        有未保存的改动
      </span>
      <span class="text-caption mb-dim">保存会写入全部分栏；除修改监听地址外均即时热生效</span>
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
                hint="自动生成的内部标识，仅 HA 与快照文件名使用"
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
                label="运行模式 (runtime)"
                :items="runtimeOptions"
                item-title="title"
                item-value="value"
                density="compact"
                hint="设备上跑的是什么固件；增强固件才支持增量加歌"
                persistent-hint
              />
            </v-col>
            <v-col cols="12" md="6">
              <v-select
                v-model="speakerForm.control"
                label="控制方式 (control)"
                :items="controlOptions"
                item-title="title"
                item-value="value"
                density="compact"
                hint="指令走哪条路：小米云 / 局域网 SSH"
                persistent-hint
              />
            </v-col>

            <v-col cols="12">
              <v-select
                v-model="speakerForm.status_mode"
                label="状态感知方式 (status_mode)"
                :items="statusModeOptions"
                item-title="title"
                item-value="value"
                density="compact"
                :hint="speakerForm.status_mode === 'push'
                  ? (speakerForm.runtime === 'enhanced'
                      ? '增强壳自带内置上报，免轮询、机身按键当拍跟手；需在音箱填 /data/etc/mediaplayer_shell.conf 的 report_url / report_token（值不要加引号），该 conf 同时开启窗口主动拉取；缺失时固件会退回 shell 脚本'
                      : '原厂壳不会自己推，靠音箱端运行 scripts/state_reporter.sh，免轮询、机身按键 1~2s 跟手；配置在 /data/etc/state_reporter.conf')
                  : speakerForm.status_mode === 'cloud'
                  ? '通过小米云端回读（每 60 秒稳态；刚操作过会临时加密到 5 秒）'
                  : speakerForm.status_mode === 'ssh'
                  ? '服务端定时通过 SSH 发起 ubus 轮询（需要 ssh_host 与凭据）'
                  : '彻底关闭状态感知，仅依赖服务端本地计时'"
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
                  hint="可从下拉列表选择名下音箱，或直接粘贴 UUID；留空在只有 1 台在线时自动选"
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
                  label="音频播放通道 (media)"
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
                  label="设备地址 (ssh_host)"
                  density="compact"
                  hint="局域网 IP 或 域名[:端口]，不用写 user@"
                  persistent-hint
                />
              </v-col>
              <v-col cols="12" md="6">
                <v-text-field
                  v-model="speakerForm.ssh_user"
                  label="SSH 用户名 (ssh_user)"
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
                  私钥/密码加密保存在服务端 ssh.json，不再使用磁盘上的 ssh_key 路径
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
                  label="音频通道 (media)"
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
                  label="整窗下发 (use_window)"
                  color="primary"
                  density="compact"
                  hint="开启后一次下发整组播放列表（推荐开启）"
                  persistent-hint
                />
              </v-col>
              <v-col cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.status_poll"
                  type="number"
                  label="稳态回读间隔秒数 (status_poll)"
                  density="compact"
                  :disabled="speakerForm.status_mode === 'push' || speakerForm.status_mode === 'none'"
                  :hint="speakerForm.status_mode === 'push'
                    ? '主动推送模式下无需配置回读间隔（由音箱心跳保活）'
                    : speakerForm.status_mode === 'none'
                    ? '已关闭回读'
                    : '0=跟随通道默认 (60s)，-1=彻底关闭探测'"
                  persistent-hint
                />
              </v-col>
              <v-col v-if="speakerForm.status_mode !== 'push' && speakerForm.status_mode !== 'none'" cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.poll_burst"
                  type="number"
                  label="操作后加密回读间隔秒数 (poll_burst)"
                  density="compact"
                  hint="0=默认 5 秒；仅轮询模式生效"
                  persistent-hint
                />
              </v-col>
              <v-col v-if="speakerForm.status_mode !== 'push' && speakerForm.status_mode !== 'none'" cols="12" md="6">
                <v-text-field
                  v-model.number="speakerForm.poll_rounds"
                  type="number"
                  label="加密回读轮数 (poll_rounds)"
                  density="compact"
                  hint="0=默认 3 轮；仅轮询模式生效"
                  persistent-hint
                />
              </v-col>

              <!-- 推送模式：这四项是「服务端判定用的期望值」，必须与音箱上
                   /data/etc/state_reporter.conf 一致，否则会把正常心跳误判成离线 -->
              <template v-if="speakerForm.status_mode === 'push'">
                <v-col cols="12">
                  <div class="text-caption mb-dim">
                    设备上报节奏（需与音箱 <code>/data/etc/state_reporter.conf</code> 一致；静默阈值由心跳推出 =
                    max(3×播放心跳, 2×空闲心跳)）
                  </div>
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_interval"
                    type="number"
                    label="daemon 采样间隔秒数 (report_interval)"
                    density="compact"
                    hint="0=默认 5 秒"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_hb_play"
                    type="number"
                    label="播放中心跳秒数 (report_hb_play)"
                    density="compact"
                    hint="0=默认 15 秒"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_hb_idle"
                    type="number"
                    label="暂停/空闲心跳秒数 (report_hb_idle)"
                    density="compact"
                    hint="0=默认 30 秒"
                    persistent-hint
                  />
                </v-col>
                <v-col cols="12" md="6">
                  <v-text-field
                    v-model.number="speakerForm.report_seek_tol_ms"
                    type="number"
                    label="位置异常容差毫秒 (report_seek_tol_ms)"
                    density="compact"
                    hint="0=默认 8000；seek 复核的允许偏差"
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
