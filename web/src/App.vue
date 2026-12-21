<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import type { Component } from 'vue'
import { useDisplay, useTheme } from 'vuetify'
import AuthGate from './components/AuthGate.vue'
import PlayerBar from './components/PlayerBar.vue'
import AdminView from './views/AdminView.vue'
import CollectionView from './views/CollectionView.vue'
import DeviceView from './views/DeviceView.vue'
import MusicView from './views/MusicView.vue'
import NowView from './views/NowView.vue'
import LiveView from './views/LiveView.vue'
import SearchView from './views/SearchView.vue'
import SetupView from './views/SetupView.vue'
import { useHashRoute, type RouteName } from './composables/useHashRoute'
import { useThemeMode } from './composables/useThemeMode'
import { barHeight } from './composables/useBarHeight'
import { auth } from './stores/auth'
import { player } from './stores/player'
import * as api from './api/client'
import type { Speaker } from './api/types'

const { route, go, routeQuery } = useHashRoute()
const display = useDisplay()
const theme = useTheme()
const { mode: themeMode, next: themeNext, cycle: cycleTheme } = useThemeMode()

// 主题按钮：图标直接反映「偏好」而不是「当前色」——自动模式用半黑半白的圆，
// 才不会和"当前正好是浅色"混为一谈。提示文字顺带告诉用户点一下会切到哪。
const themeIcon = computed(() =>
  themeMode.value === 'auto' ? '$themeAuto' : themeMode.value === 'light' ? '$sun' : '$moon',
)
const themeTip = computed(() => {
  const label = { auto: '跟随系统', light: '浅色', dark: '深色' } as const
  const now =
    themeMode.value === 'auto'
      ? `跟随系统（当前${theme.global.current.value.dark ? '深色' : '浅色'}）`
      : label[themeMode.value]
  return `当前主题：${now}，点击切换到${label[themeNext.value]}。`
})

const drawer = ref(display.mdAndUp.value)

const VIEWS: Record<RouteName, Component> = {
  music: MusicView,
  search: SearchView,
  collection: CollectionView,
  now: NowView,
  live: LiveView,
  settings: AdminView,
  device: DeviceView,
  setup: SetupView,
}
const TITLES: Record<RouteName, string> = {
  music: '网易云音乐',
  search: '搜索',
  collection: '曲目列表',
  now: '正在播放',
  live: '电视直播',
  settings: '设置',
  device: '音箱调试',
  setup: '首次配置',
}
// 沉浸播放页（now）是跨内容复用的公共控件：音乐/直播/空闲都由 NowView 分支渲染。
const view = computed(() => VIEWS[route.value])
// 浏览页的标题用实际歌单/专辑名（入口已经带在 query 里），其它页面用固定标题
const title = computed(() => {
  if (route.value === 'now') return player.isLive ? '电视直播' : player.isDlna ? 'DLNA 投屏' : TITLES.now
  return route.value === 'collection' ? routeQuery.value.get('title') || TITLES[route.value] : TITLES[route.value]
})

// 在「配置好了没」返回之前不渲染具体页面：否则未初始化时首帧会挂载
// MusicView，白白打一批 /api/user/playlists 的 401。
const booted = ref(false)

/** 侧栏音箱条目的状态文本：直播 > 曲名 > 未知 > 空闲 */
function speakerStatus(sp: Speaker): string {
  // 设备不可达优先于一切：这时 sp.current 是"最后已知"，不能当成现状报出去
  if (sp.unreachable) return '音箱离线 · 状态未知'
  // 直播态队列是空的（current 恒空），不特殊处理就会显示"绿色圆点 + 空闲"
  if (sp.live) {
    const prog = sp.live.program?.now?.title
    return prog ? `直播 · ${sp.live.name} · ${prog}` : `直播 · ${sp.live.name}`
  }
  // 投屏态队列是空的；侧栏显示投屏标题而不是"空闲"
  if (sp.dlna?.active) return `投屏 · ${sp.dlna.title || 'DLNA'}`
  // 外部内容：显示精确来源或未知内容
  if (sp.external?.active) {
    return `外部 · ${sp.external.label || '外部内容'}`
  }
  if (sp.current) return sp.current
  if (sp.playing === undefined) return '状态未知'
  return '空闲'
}

// 换曲 / 播放态 / 可达性变化时刷新侧栏副标题：current/playing/unreachable 只在
// /api/speakers 里，SSE 帧先到，跟着补一拍列表刷新（noop 关回读时没有 playing 字段，只有曲名）
// unreachable 必须进 key：否则设备掉线后侧栏会一直挂着"正在播某首"直到下次换曲。
watch(
  () =>
    Object.entries(player.perSpeaker)
      .map(
        ([id, s]) =>
          `${id}:${s.queue.current?.id ?? ''}:${s.queue.playing ? 1 : 0}:${player.playing ? 1 : 0}:${s.unreachable ? 1 : 0}:${s.live?.key ?? ''}:${s.live?.playing ? 1 : 0}:${s.dlna?.active ? 1 : 0}:${s.dlna?.title ?? ''}:${s.external?.active ? 1 : 0}:${s.external?.source ?? ''}`,
      )
      .join('|'),
  () => player.loadSpeakers(),
)

// ---- 错误提示 ----
const showError = ref(false)
const errorText = ref('')
let errTimer: number | undefined
let offlineTimer: number | undefined

watch(
  () => player.error,
  (msg) => {
    if (!msg || msg === errorText.value) return
    errorText.value = msg
    showError.value = true
    if (errTimer) clearTimeout(errTimer)
    errTimer = window.setTimeout(() => (showError.value = false), 6500)
  },
)

let booting = false

/** 通过鉴权后的正常启动流程（可重入：会话过期后重新登录会再走一遍）。 */
async function boot() {
  if (booting || auth.mode !== 'none') return
  booting = true
  try {
    // 先问一句「配置好了没」再决定要不要连设备：
    // 未初始化时一台音箱都没有，启动 SSE / 状态轮询只会刷一屏 400 噪音。
    let initialized = true
    try {
      initialized = (await api.setupState()).initialized
    } catch {
      /* 后端不可达或旧版本没有该端点：按已初始化处理，行为与以前一致 */
      if (auth.mode !== 'none') return
    }

    if (!initialized) {
      // 首次启动（配置文件不存在）直接进向导：用户不需要知道有 config.json 这回事。
      if (route.value !== 'setup') go('setup')
      booted.value = true
      return
    }
    // 已初始化却误入 #/setup 的，拉回首页（后端 finish 也会 403）
    if (route.value === 'setup') go('music')

    booted.value = true
    player.start()
    document.addEventListener('visibilitychange', onVisible)
    // SSE 断了 EventSource 会自己重连；这里再补一层低频轮询，别让页面永远停在旧状态
    if (offlineTimer === undefined) {
      offlineTimer = window.setInterval(() => {
        if (!player.online && !document.hidden) player.loadState()
      }, 5000)
    }
  } finally {
    booting = false
  }
}

/** 会话过期 / 被登出：立刻停掉 SSE 和轮询，避免 401 刷屏。 */
function teardown() {
  player.stop()
  if (offlineTimer !== undefined) {
    clearInterval(offlineTimer)
    offlineTimer = undefined
  }
  document.removeEventListener('visibilitychange', onVisible)
  booted.value = false
}

onMounted(async () => {
  // 第一步永远是问鉴权状态（公开端点）：没设密码 → 设置密码页；没登录 → 登录页。
  await auth.refresh()
  if (auth.mode === 'none') await boot()
})

// 门禁状态变化：被拒绝就收摊，重新通过就重新启动。
watch(
  () => auth.mode,
  (m) => {
    if (m !== 'none') teardown()
  },
)
watch(
  () => auth.authenticated,
  (ok) => {
    if (ok && auth.checked) void boot()
  },
)

onUnmounted(() => {
  teardown()
  if (errTimer) clearTimeout(errTimer)
})

function onVisible() {
  if (!document.hidden) player.refreshAll()
}
</script>

<template>
  <v-app>
    <!-- 首帧：还不知道要不要登录，先给一个干净的等待态 -->
    <div v-if="!auth.checked" class="mb-boot">
      <v-progress-circular indeterminate color="primary" size="36" />
    </div>

    <!-- 门禁页：未设置密码 / 未登录时挡住所有业务界面 -->
    <AuthGate v-else-if="auth.mode !== 'none'" :mode="auth.mode" />

    <template v-else>
    <v-navigation-drawer
      v-if="route !== 'setup'"
      v-model="drawer"
      :temporary="display.mdAndDown.value"
      :width="256"
      color="surface"
      class="mb-drawer-main"
    >
      <div class="d-flex flex-column" style="min-height: 100%">
        <div class="d-flex align-center ga-2 px-4 pt-4 pb-1">
          <v-icon icon="$music" color="primary" size="26" />
          <div class="text-no-wrap">
            <div class="text-body-large font-weight-medium">小爱盒子</div>
            <div class="text-caption mb-dim">xiaoai-mb</div>
          </div>
        </div>

        <v-divider class="mt-3" />

        <v-list density="compact" nav shaped>
          <v-list-item
            :active="route === 'music'"
            prepend-icon="$music"
            title="网易云音乐"
            value="music"
            @click="go('music')"
          />
          <v-list-item
            :active="route === 'live'"
            prepend-icon="$tv"
            title="电视直播"
            value="live"
            @click="go('live')"
          />
          <v-list-item
            :active="route === 'settings'"
            prepend-icon="$settings"
            title="设置"
            value="settings"
            @click="go('settings')"
          />
        </v-list>

        <v-spacer />

        <v-divider />

        <div class="text-caption mb-dim px-4 pt-3 pb-1">音箱</div>
        <v-list density="compact" nav shaped class="pb-3">
          <v-list-item
            v-for="sp in player.speakers"
            :key="sp.id"
            :value="sp.id"
            :active="sp.id === player.speakerId"
            @click="player.speakerId = sp.id"
          >
            <template #prepend>
              <v-avatar size="22" :color="sp.playing ? 'accent' : 'surface-variant'">
                <v-icon size="14" :icon="sp.runtime === 'enhanced' ? '$laptop' : sp.control === 'ssh' ? '$device' : '$musicNote'" />
              </v-avatar>
            </template>
            <v-list-item-title>{{ sp.name }}</v-list-item-title>
            <v-list-item-subtitle class="d-flex align-center text-truncate">
              <span v-if="sp.playing" class="mb-dot" />
              <span class="text-truncate">{{ speakerStatus(sp) }}</span>
            </v-list-item-subtitle>
          </v-list-item>
          <v-list-item v-if="!player.speakers.length">
            <v-list-item-subtitle>还没有音箱，去「设置」加一台</v-list-item-subtitle>
          </v-list-item>
        </v-list>
      </div>
    </v-navigation-drawer>

    <v-app-bar v-if="route !== 'setup'" density="compact" color="surface" flat>
      <v-app-bar-nav-icon @click="drawer = !drawer" />
      <v-app-bar-title class="text-body-large font-weight-medium">{{ title }}</v-app-bar-title>
      <template #append>
        <v-chip v-if="player.busy" size="small" variant="tonal" color="primary" prepend-icon="$refresh">
          {{ player.busy }}
        </v-chip>
        <v-btn
          :icon="themeIcon"
          size="small"
          variant="text"
          :title="themeTip"
          @click="cycleTheme"
        />
      </template>
    </v-app-bar>

    <v-main>
      <component :is="view" v-if="booted" />
      <v-progress-linear v-else indeterminate height="2" color="primary" />
    </v-main>

    <PlayerBar v-if="route !== 'setup'" />
    </template>

    <v-snackbar v-model="showError" color="error" location="bottom" :offset="barHeight + 12" timeout="6500">
      {{ errorText }}
      <template #actions>
        <v-btn variant="text" @click="showError = false">知道了</v-btn>
      </template>
    </v-snackbar>
  </v-app>
</template>

<style scoped>
/* 播放器钉在视口底部且横跨全宽，侧栏底边止于播放器上沿。
   Vuetify 会给 drawer 写内联 height/z-index，所以这里必须 !important 压过内联；
   但移动端 temporary 抽屉是 overlay，要保持原生层级，只改常驻那份。 */
.mb-drawer-main:not(.v-navigation-drawer--temporary) {
  height: calc(100% - var(--mb-bar-height, 84px)) !important;
  z-index: 1 !important;
}

/* 鉴权状态返回前的等待态（不渲染侧栏，避免闪一下） */
.mb-boot {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
}

/* 在播音箱的小绿点 */
.mb-dot {
  display: inline-block;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: rgb(var(--v-theme-accent));
  margin-right: 6px;
  flex: none;
}
</style>
