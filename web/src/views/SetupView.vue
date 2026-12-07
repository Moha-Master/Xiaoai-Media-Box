<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import * as api from '../api/client'
import type { SetupState, SSHCredentialPublic, SpeakerConfig, XiaomiDevice } from '../api/types'
import { useNcmQrLogin, useXiaomiQrLogin } from '../composables/useQrLogin'
import { auth } from '../stores/auth'
import SshCredentialDialog from '../components/admin/SshCredentialDialog.vue'

// 首次启动配置向导。
//
// 前端攒整份配置，最后一步一次提交：中途退出不会在磁盘上留下半成品
// （半成品配置比没有更难诊断）。两处例外是登录，它们本来就落独立凭据文件。
//
// 校验前移的原因：cloud 音箱在没有小米凭据时，服务重启会在
// config.CheckCloudReady 直接 log.Fatal——用户看到的是「保存后服务挂了」。

const stepTitles = ['服务地址', '网易云账号', '音箱', '确认']
// 访问密码是向导第 1 步（由网关页完成）；-no-password 时没有这一步，编号从 1 开始
const stepBase = computed(() => (auth.noPassword ? 1 : 2))
const step = ref(0)
const loading = ref(true)
const err = ref('')
const st = ref<SetupState | null>(null)

const form = reactive({
  listen: '0.0.0.0:8088',
  public_base: '',
  quality: 'exhigh',
  window: 20,
  loop: 'list',
  stream_mode: 'redirect',
  cookie_file: 'cookie.json',
  hotmode_extend_below: 0,
  hotmode_extend_max_fail: 3,
  queue_persist: true,
})

const speakers = ref<SpeakerConfig[]>([])
const ncmLoggedIn = ref(false)
// SSH 凭据（只含脱敏信息，按 speaker id）
const sshCreds = ref<Record<string, SSHCredentialPublic>>({})
const sshDialog = ref(false)
const sshTarget = ref<SpeakerConfig | null>(null)
const xiaomiLoggedIn = ref(false)
const xiaomiDevices = ref<XiaomiDevice[]>([])
const loadingDevices = ref(false)
// 预映射成 Vuetify 的 items 形状：模板里写内联 item-title 函数在 vue-tsc 下容易报类型错
const xiaomiChoices = computed(() =>
  xiaomiDevices.value.map((d) => ({ title: `${d.name}（${d.hardware}）`, value: d.device_id })),
)

// ---- 扫码（与设置页共用同一份实现）----
const {
  image: ncmImage,
  status: ncmStatus,
  open: openNcmQR,
} = useNcmQrLogin(async () => {
  ncmLoggedIn.value = true
})

const {
  dialog: miDialog,
  session: miSession,
  status: miStatus,
  open: openXiaomiQR,
} = useXiaomiQrLogin(async () => {
  xiaomiLoggedIn.value = true
  await loadDevices()
})

// ---- 端口检测 ----
const probeState = reactive<{ checking: boolean; ok?: boolean; msg: string }>({
  checking: false,
  ok: undefined,
  msg: '',
})

async function doProbe() {
  probeState.checking = true
  probeState.ok = undefined
  probeState.msg = ''
  try {
    const r = await api.setupProbe(form.listen)
    probeState.ok = r.available === true || r.current === true
    probeState.msg = r.current
      ? r.hint || '这是当前服务正在使用的端口'
      : r.available
        ? '端口可用'
        : r.error || '端口不可用'
  } catch (e) {
    probeState.ok = false
    probeState.msg = (e as Error).message
  } finally {
    probeState.checking = false
  }
}

// ---- 音箱 ----
// 向导里就把 id 生成好（12 位十六进制，与服务端规则一致）：SSH 凭据是按
// speaker id 索引的，必须能在 finish 之前先存进去。
function randomId() {
  const b = new Uint8Array(6)
  crypto.getRandomValues(b)
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
}

function addSpeaker() {
  speakers.value.push({
    id: randomId(),
    name: `音箱 ${speakers.value.length + 1}`,
    runtime: 'stock',
    control: 'cloud',
    status_mode: 'cloud',
    device_id: '',
    ssh_host: '',
    ssh_user: 'root',
  })
}

const runtimeOptions = [
  { title: '原厂固件', value: 'stock' },
  { title: '增强固件（自研 mediaplayer）', value: 'enhanced' },
]

const statusModeOptions = [
  { title: '设备主动推送', value: 'push' },
  { title: '小米云端轮询', value: 'cloud' },
  { title: 'SSH 轮询', value: 'ssh' },
]

// 控制方式变化时，如果状态感知还停在"跟随控制"的默认值上，就一起切；
// push/none 是用户显式选择，不动。
function onControlChange(sp: SpeakerConfig, value: string) {
  sp.control = value
  if (sp.status_mode === 'ssh' || sp.status_mode === 'cloud') {
    sp.status_mode = value === 'ssh' ? 'ssh' : 'cloud'
  }
  if (value === 'ssh' && !sp.ssh_host) sp.ssh_host = '192.168.1.20'
}

async function loadCreds() {
  try {
    const r = await api.getSSHCredentials()
    sshCreds.value = r.credentials || {}
  } catch {
    sshCreds.value = {}
  }
}

function openSSH(sp: SpeakerConfig) {
  if (!sp.ssh_host?.trim()) {
    err.value = '先填 SSH 地址（如 192.168.1.201）'
    return
  }
  sshTarget.value = sp
  sshDialog.value = true
}

function credLabel(sp: SpeakerConfig) {
  const c = sshCreds.value[sp.id]
  if (!c) return '未设置凭据'
  const who = c.username || sp.ssh_user || 'root'
  return c.type === 'password' ? `密码 · ${who}` : `私钥 · ${who}`
}

function removeSpeaker(i: number) {
  speakers.value.splice(i, 1)
}

async function loadDevices() {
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

// ---- 校验 ----
function isLoopback(base: string) {
  try {
    const h = new URL(base).hostname.replace(/^\[|\]$/g, '')
    return h === 'localhost' || h === '127.0.0.1' || h === '::1'
  } catch {
    return false
  }
}

function baseProblem(base: string): string {
  if (!base.trim()) return '请填写设备能访问到的地址'
  if (!/^https?:\/\//.test(base.trim())) return 'public_base 必须以 http:// 或 https:// 开头'
  if (isLoopback(base)) return '不能填回环地址：音箱访问不到 127.0.0.1，请填这台机器的局域网地址'
  return ''
}

function speakersProblem(): string {
  if (!speakers.value.length) return '至少添加一台音箱'
  for (const sp of speakers.value) {
    if (!sp.name?.trim()) return '每台音箱都要填名称'
    if (sp.control === 'ssh' || sp.status_mode === 'ssh') {
      if (!sp.ssh_host?.trim()) {
        return `「${sp.name}」的控制或状态通道使用 SSH，必须填设备地址（如 192.168.1.201）`
      }
      if (!sshCreds.value[sp.id]) {
        return `「${sp.name}」还没有 SSH 凭据：点「设置凭据」上传私钥或填密码（会先测试连通性）`
      }
    }
    if (sp.status_mode === 'cloud' && sp.control !== 'cloud' && !sp.device_id?.trim()) {
      return `「${sp.name}」的状态感知选了云端轮询，需要选择或填写小米云端设备`
    }
  }
  // 云端（控制或状态）需要小米凭据：否则服务重启时 CheckCloudReady 会直接退出。
  if (
    speakers.value.some((s) => s.control === 'cloud' || s.status_mode === 'cloud') &&
    !xiaomiLoggedIn.value
  ) {
    return '有音箱使用小米云端（控制或状态），需要先登录小米账号（否则服务重启后会启动失败）'
  }
  return ''
}

function next() {
  err.value = ''
  if (step.value === 0) {
    const p = baseProblem(form.public_base)
    if (p) {
      err.value = p
      return
    }
  }
  if (step.value === 2) {
    const p = speakersProblem()
    if (p) {
      err.value = p
      return
    }
  }
  if (step.value < 3) step.value++
}

function back() {
  err.value = ''
  if (step.value > 0) step.value--
}

// ---- 提交 ----
const finishing = ref(false)
const restarting = ref(false)
const restartMsg = ref('')

function targetOrigin(newListen: string): string {
  const oldPort = (st.value?.listen || '').split(':').pop()
  const newPort = newListen.split(':').pop()
  if (!newPort || newPort === oldPort) return location.origin
  return `${location.protocol}//${location.hostname}:${newPort}`
}

async function waitHealthy(origin: string): Promise<boolean> {
  for (let i = 0; i < 30; i++) {
    await new Promise((r) => setTimeout(r, 600))
    try {
      const res = await fetch(origin + '/healthz', { cache: 'no-store' })
      if (res.ok) return true
    } catch {
      /* 还在重启 */
    }
  }
  return false
}

async function finish() {
  err.value = ''
  const p = baseProblem(form.public_base) || speakersProblem()
  if (p) {
    err.value = p
    return
  }
  finishing.value = true
  try {
    const res = await api.setupFinish({
      ...form,
      speakers: speakers.value.map((sp) => ({ ...sp })),
    })
    restarting.value = true
    step.value = 4
    const origin = targetOrigin(res.listen)
    const alive = await waitHealthy(origin)
    if (!alive) {
      restartMsg.value =
        '配置已保存，但服务在 20 秒内没有恢复。请到服务器上执行 systemctl restart xiaoai-mb 后刷新页面。'
      return
    }
    location.replace(origin + '/#/music')
  } catch (e) {
    err.value = (e as Error).message
    finishing.value = false
  }
}

const xiaomiName = (deviceId: string) =>
  xiaomiDevices.value.find((d) => d.device_id === deviceId)?.name || deviceId

onMounted(async () => {
  try {
    const s = await api.setupState()
    st.value = s
    form.listen = s.listen || form.listen
    // 优先用「浏览器此刻访问的地址」：用户从局域网 IP 打开时它就是正确答案。
    form.public_base =
      s.public_base && !isLoopback(s.public_base) ? s.public_base : s.suggested_public_base || s.public_base
    if (s.defaults) {
      form.quality = s.defaults.quality || form.quality
      form.window = s.defaults.window || form.window
      form.loop = s.defaults.loop || form.loop
      form.stream_mode = s.defaults.stream_mode || form.stream_mode
      form.cookie_file = s.defaults.cookie_file || form.cookie_file
    }
    ncmLoggedIn.value = s.ncm_logged_in
    xiaomiLoggedIn.value = s.xiaomi_logged_in
    if (s.xiaomi_logged_in) await loadDevices()
    await loadCreds()
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    loading.value = false
  }
})
</script>

<template>
  <div class="mb-setup-page">
    <div class="setup-shell">
      <header class="mb-5">
        <div class="d-flex align-center ga-2">
          <v-icon icon="$music" color="primary" size="28" />
          <h1 class="text-h6 font-weight-medium ma-0">小爱盒子 · 首次配置</h1>
        </div>
        <div class="text-caption mb-dim mt-1">
          <template v-if="!auth.noPassword">访问密码已设置。接下来四步完成配置，</template>
          <template v-else>四步完成配置，</template>
          不需要手工编辑 config.json；配置会写入
          <code>{{ st?.config_path || 'config.json' }}</code>
        </div>
        <div class="setup-steps mt-4">
          <!-- 访问密码是向导第 1 步（由网关页完成），这里显示为已完成 -->
          <div v-if="!auth.noPassword" class="setup-step done">
            <span class="setup-step-num">✓</span>
            <span>访问密码</span>
          </div>
          <div
            v-for="(t, i) in stepTitles"
            :key="t"
            class="setup-step"
            :class="{ active: step === i, done: step > i }"
          >
            <span class="setup-step-num">{{ step > i ? '✓' : i + stepBase }}</span>
            <span>{{ t }}</span>
          </div>
        </div>
      </header>

      <v-progress-linear v-if="loading" indeterminate height="2" color="primary" class="mb-3" />

      <v-alert v-if="err" type="error" variant="tonal" density="compact" class="mb-4" closable @click:close="err = ''">
        {{ err }}
      </v-alert>

      <!-- ① 服务地址 -->
      <v-card v-if="step === 0 && !loading" variant="flat" color="surface" rounded="lg">
        <v-card-title class="text-body-large">服务地址</v-card-title>
        <v-card-text class="d-flex flex-column ga-4">
          <div>
            <v-text-field
              v-model="form.listen"
              label="监听地址 (listen)"
              density="compact"
              persistent-hint
              hint="本服务在哪个端口接受连接；浏览器和反向代理都连这里。改端口后向导会自动跳转"
            />
            <div class="d-flex align-center ga-2 mt-2">
              <v-btn size="small" variant="tonal" :loading="probeState.checking" @click="doProbe">
                检测端口
              </v-btn>
              <v-chip
                v-if="probeState.ok !== undefined"
                size="small"
                variant="tonal"
                :color="probeState.ok ? 'accent' : 'error'"
              >
                {{ probeState.msg }}
              </v-chip>
            </div>
          </div>

          <v-text-field
            v-model="form.public_base"
            label="音箱取流地址 (public_base)"
            density="compact"
            persistent-hint
            :hint="`音箱实际请求的是 ${form.public_base || '<这里填的地址>'}/s/<songID>`"
          />
          <v-alert type="info" variant="tonal" density="compact">
            这个地址是给<strong>音箱</strong>用的，必须是音箱能访问到的位置：直连填
            <code>http://&lt;本机局域网IP&gt;:端口</code>；走反向代理填对外域名（如
            <code>https://music.example.com</code>）。填 127.0.0.1 一定会播放失败。
          </v-alert>

          <v-select
            v-model="form.quality"
            :items="[
              { title: '标准 (standard)', value: 'standard' },
              { title: '较高 (higher)', value: 'higher' },
              { title: '极高 (exhigh，推荐)', value: 'exhigh' },
              { title: '无损 (lossless，需会员)', value: 'lossless' },
            ]"
            label="音质"
            density="compact"
            hint="试听曲会被服务端降到 128k，这是上游行为"
            persistent-hint
          />
        </v-card-text>
      </v-card>

      <!-- ② 网易云 -->
      <v-card v-if="step === 1 && !loading" variant="flat" color="surface" rounded="lg">
        <v-card-title class="d-flex align-center ga-2 text-body-large">
          网易云音乐账号
          <v-spacer />
          <v-chip size="small" variant="tonal" :color="ncmLoggedIn ? 'accent' : 'warning'">
            {{ ncmLoggedIn ? '已登录' : '未登录' }}
          </v-chip>
        </v-card-title>
        <v-card-text class="d-flex flex-column ga-4">
          <v-alert v-if="ncmLoggedIn" type="success" variant="tonal" density="compact">
            已登录。可以继续下一步；需要换号就在设置页重新扫码。
          </v-alert>

          <template v-else>
            <div class="d-flex align-center ga-3 flex-wrap">
              <v-btn color="primary" variant="flat" prepend-icon="$qrcode" @click="openNcmQR">
                用网易云 App 扫码登录
              </v-btn>
              <span class="text-caption mb-dim">扫码后手机点确认，通常 3 秒内完成</span>
            </div>
            <div v-if="ncmImage" class="bg-white pa-2 rounded-lg" style="width: fit-content">
              <img :src="ncmImage" width="220" height="220" alt="网易云登录二维码" style="display: block" />
            </div>
            <div v-if="ncmStatus" class="text-caption">{{ ncmStatus }}</div>
            <v-alert type="warning" variant="tonal" density="compact">
              不登录也能继续，但完成配置后无法播放网易云音乐（设置页可随时补登录）。
            </v-alert>
          </template>
        </v-card-text>
      </v-card>

      <!-- ③ 音箱 -->
      <v-card v-if="step === 2 && !loading" variant="flat" color="surface" rounded="lg">
        <v-card-title class="text-body-large">音箱</v-card-title>
        <v-card-text class="d-flex flex-column ga-4">
          <!-- 小米账号：cloud 音箱的前提 -->
          <v-alert
            v-if="!xiaomiLoggedIn"
            type="info"
            variant="tonal"
            density="compact"
            class="d-flex align-center flex-wrap ga-3"
          >
            <span>原厂音箱走云端通道，需要小米账号授权（刷机音箱可用 SSH，不需要）。</span>
            <v-btn size="small" variant="tonal" prepend-icon="$qrcode" @click="openXiaomiQR">登录小米账号</v-btn>
          </v-alert>
          <v-alert v-else type="success" variant="tonal" density="compact">
            小米账号已授权，可选 {{ xiaomiDevices.length }} 台云端设备。
          </v-alert>

          <div v-for="(sp, i) in speakers" :key="i" class="setup-speaker">
            <div class="d-flex align-center ga-2 mb-2">
              <v-icon icon="$device" size="18" class="mb-dim" />
              <span class="text-body-medium">第 {{ i + 1 }} 台</span>
              <v-spacer />
              <v-btn size="x-small" variant="text" color="error" @click="removeSpeaker(i)">移除</v-btn>
            </div>
            <v-row dense>
              <v-col cols="12" md="4">
                <v-text-field v-model="sp.name" label="名称（显示用）" density="compact" />
              </v-col>
              <v-col cols="12" md="2">
                <v-select
                  v-model="sp.runtime"
                  :items="runtimeOptions"
                  label="固件"
                  density="compact"
                />
              </v-col>
              <v-col cols="12" md="3">
                <v-select
                  :model-value="sp.control"
                  :items="[
                    { title: '小米云端控制', value: 'cloud' },
                    { title: 'SSH 控制', value: 'ssh' },
                  ]"
                  label="控制方式"
                  density="compact"
                  @update:model-value="(v) => onControlChange(sp, v as string)"
                />
              </v-col>
              <v-col cols="12" md="3">
                <v-select
                  v-model="sp.status_mode"
                  :items="statusModeOptions"
                  label="状态感知"
                  density="compact"
                  :hint="sp.status_mode === 'push' && sp.runtime !== 'enhanced' ? '需在设备上安装上报脚本' : undefined"
                />
              </v-col>
              <template v-if="sp.control === 'ssh' || sp.status_mode === 'ssh'">
                <v-col cols="12" md="4">
                  <v-text-field
                    v-model="sp.ssh_host"
                    label="设备地址"
                    placeholder="192.168.1.201"
                    density="compact"
                    persistent-hint
                    hint="局域网 IP 或 域名[:端口]，不用写 user@"
                  />
                </v-col>
                <v-col cols="12" md="3">
                  <v-text-field v-model="sp.ssh_user" label="SSH 用户名" placeholder="root" density="compact" />
                </v-col>
                <v-col cols="12" md="5">
                  <div class="d-flex align-center ga-2 mt-2 flex-wrap">
                    <v-chip size="small" variant="tonal" :color="sshCreds[sp.id] ? 'accent' : 'warning'">
                      {{ credLabel(sp) }}
                    </v-chip>
                    <v-btn size="small" variant="tonal" prepend-icon="$key" @click="openSSH(sp)">
                      设置凭据
                    </v-btn>
                  </div>
                </v-col>
              </template>
              <v-col v-if="sp.control === 'cloud' || sp.status_mode === 'cloud'" cols="12" md="4">
                <v-combobox
                  v-model="sp.device_id"
                  :items="xiaomiChoices"
                  label="云端设备"
                  density="compact"
                  :loading="loadingDevices"
                  hint="登录小米后自动列出；留空则由服务端自动选在线设备"
                  persistent-hint
                />
              </v-col>
            </v-row>
          </div>

          <v-btn variant="tonal" prepend-icon="$plus" @click="addSpeaker">添加音箱</v-btn>
          <div v-if="!speakers.length" class="text-caption mb-dim">还没有音箱，至少添加一台。</div>
        </v-card-text>
      </v-card>

      <!-- ④ 确认 -->
      <v-card v-if="step === 3 && !loading" variant="flat" color="surface" rounded="lg">
        <v-card-title class="text-body-large">确认</v-card-title>
        <v-card-text class="d-flex flex-column ga-3">
          <div class="setup-summary">
            <div><span class="mb-dim">监听</span><code>{{ form.listen }}</code></div>
            <div><span class="mb-dim">音箱取流</span><code>{{ form.public_base }}/s/&lt;songID&gt;</code></div>
            <div><span class="mb-dim">音质</span><code>{{ form.quality }}</code></div>
            <div><span class="mb-dim">网易云</span>{{ ncmLoggedIn ? '已登录' : '未登录（之后无法播放）' }}</div>
            <div><span class="mb-dim">小米</span>{{ xiaomiLoggedIn ? '已授权' : '未授权' }}</div>
          </div>
          <v-divider />
          <div v-for="(sp, i) in speakers" :key="i" class="d-flex align-center ga-2 flex-wrap">
            <v-icon :icon="sp.runtime === 'enhanced' ? '$laptop' : sp.control === 'ssh' ? '$device' : '$musicNote'" size="16" class="mb-dim" />
            <span>{{ sp.name }}</span>
            <v-chip size="x-small" variant="tonal">
              {{ sp.runtime === 'enhanced' ? '增强' : '原厂' }}
            </v-chip>
            <v-chip size="x-small" variant="tonal">
              {{ sp.control === 'cloud' ? '云端控制' : 'SSH 控制' }}
            </v-chip>
            <v-chip size="x-small" variant="tonal">
              {{ sp.status_mode === 'push' ? '主动推送' : sp.status_mode === 'ssh' ? 'SSH 轮询' : '云端轮询' }}
            </v-chip>
            <span v-if="sp.control === 'ssh' || sp.status_mode === 'ssh'" class="text-caption mb-dim">
              {{ sp.ssh_user || 'root' }}@{{ sp.ssh_host }} · {{ credLabel(sp) }}
            </span>
            <span v-if="(sp.control === 'cloud' || sp.status_mode === 'cloud') && sp.device_id" class="text-caption mb-dim">
              {{ xiaomiName(sp.device_id) }}
            </span>
          </div>
          <v-alert type="info" variant="tonal" density="compact">
            点击「开始使用」会写入配置并<strong>自动重启</strong>服务（约 1~2 秒）。如果改了监听端口，页面会自动跳到新地址。
          </v-alert>
        </v-card-text>
      </v-card>

      <!-- ⑤ 重启中 -->
      <v-card v-if="step === 4" variant="flat" color="surface" rounded="lg">
        <v-card-text class="d-flex flex-column align-center ga-4 py-10">
          <template v-if="!restartMsg">
            <v-progress-circular indeterminate color="primary" size="48" />
            <div>配置已保存，正在重启服务…</div>
            <div class="text-caption mb-dim">完成后会自动进入首页</div>
          </template>
          <template v-else>
            <v-icon icon="$warn" color="warning" size="42" />
            <div class="text-center">{{ restartMsg }}</div>
          </template>
        </v-card-text>
      </v-card>

      <!-- 底部操作 -->
      <div v-if="step < 4 && !loading" class="d-flex align-center ga-2 mt-5">
        <v-btn v-if="step > 0" variant="text" @click="back">上一步</v-btn>
        <v-spacer />
        <v-btn v-if="step === 1 && !ncmLoggedIn" variant="text" @click="step = 2">跳过登录</v-btn>
        <v-btn v-if="step < 3" color="primary" variant="flat" @click="next">下一步</v-btn>
        <v-btn v-else color="primary" variant="flat" :loading="finishing" @click="finish">开始使用</v-btn>
      </div>
    </div>

    <!-- 小米授权（服务端后台长轮询，这里只展示） -->
    <v-dialog v-model="miDialog" max-width="420">
      <v-card>
        <v-card-title class="text-body-large">小米账号授权</v-card-title>
        <v-card-text class="d-flex flex-column align-center ga-3">
          <div v-if="miSession?.qr" class="bg-white pa-2 rounded-lg">
            <img :src="miSession.qr" width="220" height="220" alt="小米授权二维码" style="display: block" />
          </div>
          <v-progress-circular v-else indeterminate color="primary" size="40" />
          <div class="text-caption text-center">{{ miStatus }}</div>
          <a
            v-if="miSession?.login_url"
            :href="miSession.login_url"
            target="_blank"
            rel="noopener"
            class="text-caption"
          >
            在手机浏览器打开授权链接
          </a>
        </v-card-text>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="miDialog = false">关闭</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>

    <!-- SSH 凭据（向导与设置页共用同一个组件） -->
    <SshCredentialDialog
      v-model="sshDialog"
      :speaker-id="sshTarget?.id || ''"
      :host="sshTarget?.ssh_host || ''"
      :username="sshTarget?.ssh_user || 'root'"
      @saved="loadCreds()"
    />
  </div>
</template>

<style scoped>
.mb-setup-page {
  min-height: 100vh;
  display: flex;
  justify-content: center;
  padding: 32px 16px 64px;
}
.setup-shell {
  width: 100%;
  max-width: 880px;
}

.setup-steps {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
.setup-step {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 12px;
  border-radius: 999px;
  font-size: 13px;
  background: rgba(var(--v-theme-on-surface), 0.06);
  color: rgba(var(--v-theme-on-surface), 0.7);
}
.setup-step.active {
  background: rgba(var(--v-theme-primary), 0.16);
  color: rgb(var(--v-theme-primary));
  font-weight: 600;
}
.setup-step.done {
  color: rgb(var(--v-theme-accent));
}
.setup-step-num {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  font-size: 11px;
  background: rgba(var(--v-theme-on-surface), 0.12);
}

.setup-speaker {
  border: 1px solid rgba(var(--v-theme-on-surface), 0.1);
  border-radius: 10px;
  padding: 12px;
}

.setup-summary {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.setup-summary > div {
  display: flex;
  gap: 12px;
  align-items: baseline;
}
.setup-summary > div > span {
  min-width: 72px;
  font-size: 13px;
}
.setup-summary code {
  font-family: var(--mb-font-mono, monospace);
  font-size: 13px;
  word-break: break-all;
}
</style>
