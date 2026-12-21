<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useTheme } from 'vuetify'
import { getPalette, liveEpg } from '../api/client'
import type { LiveProgram } from '../api/types'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'
import { fmtMs } from '../utils/format'

const { go } = useHashRoute()
const theme = useTheme()

// 全屏播放页是跨内容复用的公共控件：
//   左＝媒体图（音乐唱片 / 直播台标 / 空闲占位）+ 信息概览 + 内容专属按钮；
//   右＝可滚动的自定义列表（音乐歌词 / 直播节目单），共享「跟随 / 浏览」双模式。
// 内容差异只通过这里的条件分支体现，骨架与交互保持一致。
const isLive = computed(() => player.isLive)
const isDlna = computed(() => player.isDlna)
const cur = computed(() => player.current)
const live = computed(() => player.live)

// ---- 取色背景 ----
// 与后端 defaultPalette（internal/app/recommend.go）保持一致的蓝灰系兜底。
const FALLBACK = { vibrant: '#4ea1ff', dark: '#1a2433', muted: '#2a3542' }
const vibrant = ref(FALLBACK.vibrant)
const palDark = ref(FALLBACK.dark)

/** 渐变收尾色 = 播放器栏 surface，跟随亮暗主题（衔接处无色带） */
const surfaceColor = computed(() => theme.global.current.value.colors.surface || '#171c23')

const isDark = computed(() => theme.global.current.value.dark)

/** 列表区实际落在的背景色：深色上是 palette.dark；浅色上把同一颜色提亮到近白。
 *  当前行颜色要跟它算 WCAG 对比度，不能拿深色版的 palDark 当参照。 */
const lyricBg = computed(() =>
  isDark.value ? palDark.value : mixColor(palDark.value, '#ffffff', 0.9),
)

/** hex → rgb，解析失败返回 null */
function hexRgb(hex: string): [number, number, number] | null {
  const m = /^#?([0-9a-f]{6})$/i.exec((hex || '').trim())
  if (!m) return null
  const n = parseInt(m[1], 16)
  return [(n >> 16) & 255, (n >> 8) & 255, n & 255]
}

/** 调暗 factor（0.7 = 暗 30%） */
function darken(hex: string, factor: number): string {
  const c = hexRgb(hex)
  if (!c) return hex
  return `rgb(${c.map((v) => Math.round(v * factor)).join(',')})`
}

// 渐变不能靠 transition: background 平滑过渡（多数浏览器不插值 gradient），
// 用两层同尺寸背景交叉淡入：新渐变画到隐藏层 → 翻转 opacity，0.8s 交叉过渡。
const bgA = ref('')
const bgB = ref('')
const flip = ref(false)

function gradientOf(v: string, d: string): string {
  if (isDark.value) {
    return `linear-gradient(180deg, ${darken(v, 0.7)} 0%, ${d} 55%, ${surfaceColor.value} 100%)`
  }
  // 浅色主题：同一套封面取色往白里提——保住"这张专辑是什么颜色"，
  // 但不再把整页压暗（否则白底 + 白字，歌词直接看不见）。
  return `linear-gradient(180deg, ${mixColor(v, '#ffffff', 0.78)} 0%, ${mixColor(d, '#ffffff', 0.9)} 55%, ${surfaceColor.value} 100%)`
}

function applyGradient(next: string) {
  if (!bgA.value && !bgB.value) {
    bgA.value = next // 首次直接铺底，不做交叉
    flip.value = true
  } else if (flip.value) {
    bgB.value = next
    flip.value = false
  } else {
    bgA.value = next
    flip.value = true
  }
}

let palSeq = 0
watch(
  // 直播的合成曲目 id 是 0：不请求调色板，直接用蓝灰兜底。
  () => (isLive.value || isDlna.value ? 0 : cur.value?.id || 0),
  async (id) => {
    if (!id) return
    const seq = ++palSeq
    try {
      const p = await getPalette(id)
      if (seq !== palSeq) return // 换曲竞态：只认最后一单
      vibrant.value = p.vibrant || FALLBACK.vibrant
      palDark.value = p.dark || FALLBACK.dark
      applyGradient(gradientOf(vibrant.value, palDark.value))
    } catch {
      /* 静默：保留当前颜色（后端失败也会给 fallback 调色板） */
    }
  },
  { immediate: true },
)

// 进入直播：切回蓝灰兜底渐变（同时保证 accent 对比度用同一套色）
watch([isLive, isDlna], ([lv, dv]) => {
  if (!lv && !dv) return
  vibrant.value = FALLBACK.vibrant
  palDark.value = FALLBACK.dark
  applyGradient(gradientOf(FALLBACK.vibrant, FALLBACK.dark))
})

// 切亮暗主题时，用当前色 + 新 surface 重画正在显示的那层渐变
watch(
  () => theme.global.name.value,
  () => applyGradient(gradientOf(vibrant.value, palDark.value)),
)

// ---- 左侧：信息与按钮 ----
const hotBusy = computed(() => player.busy === '心动模式' || player.busy === '退出心动模式')
const hotOn = computed(() => !!player.hotmode?.on)

// ---- 可读的列表高亮色 ----
// 直接用取色主色做当前行颜色，在深色渐变上经常和背景糊成一片。
// 以列表区背景（palDark）为参照算 WCAG 对比度，不足 4.5:1 就沿白/黑方向
// 逐步混合，直到可读为止；色调仍然来自封面。
function srgbChannel(v: number): number {
  const c = v / 255
  return c <= 0.03928 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4)
}
function luminance(hex: string): number {
  const c = hexRgb(hex)
  if (!c) return 0
  return 0.2126 * srgbChannel(c[0]) + 0.7152 * srgbChannel(c[1]) + 0.0722 * srgbChannel(c[2])
}
function contrastRatio(a: string, b: string): number {
  const la = luminance(a)
  const lb = luminance(b)
  const [hi, lo] = la > lb ? [la, lb] : [lb, la]
  return (hi + 0.05) / (lo + 0.05)
}
function mixColor(a: string, b: string, t: number): string {
  const ca = hexRgb(a)
  const cb = hexRgb(b)
  if (!ca || !cb) return a
  const m = ca.map((v, i) => Math.round(v + (cb[i] - v) * t))
  return `#${m.map((v) => v.toString(16).padStart(2, '0')).join('')}`
}
const lyricAccent = computed(() => {
  const bg = lyricBg.value
  const fg = vibrant.value
  if (contrastRatio(fg, bg) >= 4.5) return fg
  // 深色背景就朝白提亮、浅色背景朝黑压暗，取更容易达标的方向
  const target =
    contrastRatio('#ffffff', bg) >= contrastRatio('#000000', bg) ? '#ffffff' : '#000000'
  for (let t = 0.1; t <= 1.0001; t += 0.1) {
    const c = mixColor(fg, target, t)
    if (contrastRatio(c, bg) >= 4.5) return c
  }
  return target
})

// ---- 通用状态 ----
const offline = computed(() => player.unreachable)
const isTrial = computed(() => !isLive.value && player.isTrial)
const trialTitle = computed(() =>
  isTrial.value
    ? `VIP 曲目：可播 ${fmtMs(player.trialStartMs)}–${fmtMs(player.playableEndMs)}（原曲 ${fmtMs(player.durationMs)}）`
    : undefined,
)

function toggleHotmode() {
  if (hotOn.value) player.actions.stopHotmode()
  else player.actions.startHotmode('current')
}

// ---- 音乐歌词 ----
// 双语歌词在服务端拼成「原文 / 翻译」（internal/netease/netease.go 的 Lyric），
// 这里拆成两行显示；翻译里如果还有 " / " 就并回第二行，不丢内容。
const lines = computed(() =>
  isLive.value
    ? []
    : (player.lyric?.lines || []).map((l) => {
        const text = l.text || ''
        const i = text.indexOf(' / ')
        return i > 0
          ? { t_ms: l.t_ms, main: text.slice(0, i), trans: text.slice(i + 3) }
          : { t_ms: l.t_ms, main: text, trans: '' }
      }),
)
const activeLyric = computed(() => {
  const pos = player.positionMs
  let i = -1
  for (let k = 0; k < lines.value.length; k++) {
    if (lines.value[k].t_ms <= pos + 300) i = k
    else break
  }
  return i
})

/** 按离当前行的距离衰减透明度 */
function lineOpacity(i: number): number {
  const d = Math.abs(i - activeLyric.value)
  if (d === 0) return 1
  return Math.max(0.18, 0.55 - 0.12 * (d - 1))
}

// ---- 直播节目单 ----
const programs = ref<LiveProgram[]>([])
const epgLoading = ref(false)
const epgErr = ref('')

async function loadEpg() {
  const key = player.live?.key
  if (!isLive.value || !key) return
  epgLoading.value = true
  epgErr.value = ''
  try {
    const r = await liveEpg(key)
    programs.value = r.programs || []
  } catch (e) {
    epgErr.value = (e as Error).message
    programs.value = []
  } finally {
    epgLoading.value = false
  }
}

watch(() => player.live?.key, () => void loadEpg(), { immediate: true })
watch(() => player.liveMeta?.at, () => void loadEpg()) // 订阅刷新后节目单可能变了

// 节目高亮与「已播」样式需要墙上时间；只在直播态跑 1s 时钟。
const nowMs = ref(Date.now())
let ticker: number | undefined
function syncTicker() {
  if (isLive.value) {
    if (ticker === undefined) ticker = window.setInterval(() => (nowMs.value = Date.now()), 1000)
  } else if (ticker !== undefined) {
    clearInterval(ticker)
    ticker = undefined
  }
}
watch(isLive, syncTicker, { immediate: true })
onUnmounted(() => ticker !== undefined && clearInterval(ticker))

const activeProgram = computed(() =>
  programs.value.findIndex((p) => nowMs.value >= p.start_ms && nowMs.value < p.stop_ms),
)
function isPast(p: LiveProgram): boolean {
  return p.stop_ms <= nowMs.value
}
function fmtClock(ms: number): string {
  const d = new Date(ms)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

// ---- 通用列表：跟随 / 浏览双模式 ----
// 音乐歌词与直播节目单共用同一套滚动跟随逻辑：
// 手动滚动后进入「浏览模式」（停止自动跟随、字号回到正常），
// 最后一次滚动后 10 秒自动回到跟随，点「回到当前…」可立即恢复。
const hasList = computed(() => (isLive.value ? programs.value.length > 0 : lines.value.length > 0))

/** 「回到当前节目/歌词」的目标行。直播遇到节目单空档（activeProgram=-1）时
 *  退化为下一场、再没有就最后一场——否则按钮点了不动，看着像坏了。 */
const focusIndex = computed(() => {
  if (!isLive.value) return activeLyric.value
  if (!programs.value.length) return -1
  if (activeProgram.value >= 0) return activeProgram.value
  const next = programs.value.findIndex((p) => p.start_ms > nowMs.value)
  return next >= 0 ? next : programs.value.length - 1
})

const listEl = ref<HTMLElement | null>(null)
const userHold = ref(false)
let holdTimer: number | undefined

function clearHoldTimer() {
  if (holdTimer !== undefined) {
    clearTimeout(holdTimer)
    holdTimer = undefined
  }
}

function onUserScroll(e?: Event) {
  if (!hasList.value) return
  // 点在歌词行上是 seek，不是滚动；拖动滚动条/空白处才算。
  // 节目单行不可点，pointerdown 也算开始浏览。
  if (e && e.type === 'pointerdown' && !isLive.value) {
    const t = e.target as HTMLElement
    if (t?.closest?.('.now-list-line')) return
  }
  userHold.value = true
  clearHoldTimer()
  holdTimer = window.setTimeout(() => {
    holdTimer = undefined
    userHold.value = false
    void scrollToActive(true) // 与手动「回到当前…」同一条路径（要等布局切换完再量）
  }, 10000)
}

async function scrollToActive(settle = false) {
  const el = listEl.value
  if (!el) return
  await nextTick()
  const idx = focusIndex.value
  if (idx < 0 || idx >= el.children.length) return
  const row = el.children[idx] as HTMLElement
  // 不能用 scrollIntoView：
  //  ① 它会连同外层滚动容器一起滚，页面可能被整体顶走；
  //  ② 浏览模式的字号/间距比跟随模式小，切回跟随时行高要 250ms 过渡完才稳定，
  //     scrollIntoView 在过渡中途就算好目标位置，最后能偏出整整一屏。
  // 所以「松手回正」时先临时关掉行过渡把最终布局定下来，再按容器本地坐标算居中。
  if (settle) el.classList.add('now-list--instant')
  const r = row.getBoundingClientRect()
  const c = el.getBoundingClientRect()
  if (settle) el.classList.remove('now-list--instant')
  const top = el.scrollTop + (r.top - c.top) - (c.height - r.height) / 2
  el.scrollTo({ top: Math.max(0, top), behavior: 'smooth' })
}

function resumeFollow() {
  clearHoldTimer()
  userHold.value = false
  void scrollToActive(true)
}

// 高亮行变化、列表内容到达（节目单异步加载）都补一次定位；浏览模式下不打扰用户。
watch([focusIndex, () => programs.value.length], () => {
  if (!userHold.value && focusIndex.value >= 0) void scrollToActive()
})

// 换歌 / 换频道：重置浏览模式并回正
watch(
  () => (isLive.value ? player.live?.key : player.current?.id),
  () => {
    clearHoldTimer()
    userHold.value = false
    void scrollToActive(true)
  },
)
onMounted(scrollToActive)
onUnmounted(clearHoldTimer)

const backLabel = computed(() => (isLive.value ? '回到当前节目' : '回到当前歌词'))
const backTitle = computed(() => (isLive.value ? '返回电视直播' : '返回网易云音乐'))

// ---- 线路切换 ----
const lineMenu = ref(false)
async function pickLine(line: number) {
  lineMenu.value = false
  await player.actions.switchLiveLine(line)
}
</script>

<template>
  <div class="now-root" :class="{ 'now-root--light': !isDark }">
    <!-- 取色背景：两层交叉淡入，内容层浮在上面 -->
    <div class="now-bg" aria-hidden="true">
      <div class="now-bg-layer" :class="{ 'now-bg-layer--on': flip }" :style="{ background: bgA }" />
      <div class="now-bg-layer" :class="{ 'now-bg-layer--on': !flip }" :style="{ background: bgB }" />
    </div>

    <div class="now-grid">
      <!-- 返回：内容区右上角悬浮 -->
      <v-btn class="now-back" icon="$down" variant="text" size="large" :title="backTitle" @click="go(isLive ? 'live' : 'music')" />

      <!-- 左：媒体图 + 信息概览 + 内容专属按钮 -->
      <div class="now-left mb-scroll">
        <!-- 空闲：方形占位，不用唱片样式 -->
        <div v-if="!cur" class="now-tile now-tile--empty">
          <v-icon icon="$musicNote" size="48" class="mb-dim" />
        </div>
        <!-- 直播：方形台标 -->
        <div v-else-if="isLive" class="now-tile">
          <v-img v-if="cur.cover" :src="cur.cover" cover class="now-tile-img" />
          <v-icon v-else icon="$tv" size="56" class="mb-dim" />
        </div>
        <!-- 投屏：方形台标，不旋转唱片 -->
        <div v-else-if="isDlna" class="now-tile">
          <v-icon icon="$live" size="56" class="mb-dim" />
        </div>
        <!-- 音乐：旋转唱片 -->
        <button
          v-else
          class="disc-btn"
          :title="player.playing ? '点击暂停' : '点击播放'"
          @click="player.actions.toggle()"
        >
          <div class="disc" :class="{ 'disc--paused': !player.playing }">
            <v-img v-if="cur?.cover" :src="cur.cover" cover class="disc-img" />
            <div v-else class="disc-img disc-img--empty d-flex align-center justify-center">
              <v-icon icon="$disc" size="46" class="mb-dim" />
            </div>
            <div class="disc-label"><div class="disc-hole" /></div>
          </div>
          <div class="disc-hover">
            <v-icon :icon="player.playing ? '$pause' : '$play'" size="34" />
            <span>{{ player.playing ? '点击暂停' : '点击播放' }}</span>
          </div>
        </button>

        <div class="now-meta">
          <div class="now-title">
            {{ cur ? cur.name : '没有播放中的内容' }}
            <template v-if="!isLive && !isDlna">
              <v-chip v-if="isTrial" size="x-small" variant="tonal" color="warning" class="ml-2" :title="trialTitle">
                VIP
              </v-chip>
              <v-chip
                v-if="offline"
                size="x-small"
                variant="flat"
                color="error"
                class="ml-2"
                title="音箱上报中断，状态暂时未知"
              >
                音箱离线 · 状态未知
              </v-chip>
            </template>
          </div>
          <div v-if="cur" class="now-sub">
            {{ cur.artists }}<span v-if="cur.album"> · {{ cur.album }}</span>
          </div>
        </div>

        <!-- 按钮只在对应内容出现：音乐=红心/心动，直播=线路切换 -->
        <div v-if="cur" class="now-actions">
          <template v-if="isDlna">
            <v-btn
              icon="$stop"
              variant="tonal"
              color="secondary"
              title="停止投屏"
              @click="player.actions.stop()"
            />
          </template>
          <template v-else-if="isLive">
            <v-btn
              icon="$tv"
              variant="tonal"
              color="secondary"
              :disabled="!live || live.lines <= 1"
              :title="live && live.lines > 1 ? `切换线路（${live.line + 1}/${live.lines}）` : '该频道只有一条线路'"
              @click="lineMenu = true"
            />
          </template>
          <template v-else>
            <v-btn
              :icon="player.liked ? '$heart' : '$heartOutline'"
              variant="tonal"
              :color="player.liked ? 'error' : 'secondary'"
              :title="player.liked ? '取消红心' : '红心收藏'"
              @click="player.actions.toggleLike()"
            />
            <v-btn
              :icon="hotOn ? '$heartPulse' : '$hotmode'"
              variant="tonal"
              :color="hotOn ? 'error' : 'secondary'"
              :title="hotOn ? '退出心动模式' : '根据当前曲开启心动模式'"
              :loading="hotBusy"
              @click="toggleHotmode"
            />
          </template>
        </div>
      </div>

      <!-- 右：可滚动的自定义列表（音乐=歌词，直播=节目单） -->
      <div class="now-right">
        <!-- 空闲 -->
        <div v-if="!cur" class="now-list-empty">
          <v-icon icon="$musicNote" size="40" class="mb-dim" />
          <div class="mt-3 text-body-large">没有播放中的内容</div>
        </div>

        <!-- 直播节目单：只有列表，没有标题栏/按钮 -->
        <template v-else-if="isLive">
          <div v-if="epgLoading && !programs.length" class="now-list-empty">
            <v-progress-circular indeterminate size="28" width="2" color="primary" />
            <div class="mt-3 text-body-large">节目单加载中…</div>
          </div>
          <div v-else-if="epgErr" class="now-list-empty">
            <v-icon icon="$time" size="40" class="mb-dim" />
            <div class="mt-3 text-body-large">{{ epgErr }}</div>
          </div>
          <div v-else-if="!programs.length" class="now-list-empty">
            <v-icon icon="$time" size="40" class="mb-dim" />
            <div class="mt-3 text-body-large">这个频道还没有节目单</div>
            <div class="text-caption mb-dim mt-1">直播仍在进行，只是没有节目单。</div>
          </div>
          <template v-else>
            <div
              ref="listEl"
              class="mb-scroll now-list now-list--epg"
              :class="{ 'now-list--browse': userHold }"
              @wheel.passive="onUserScroll($event)"
              @touchmove.passive="onUserScroll($event)"
              @pointerdown="onUserScroll($event)"
            >
              <div
                v-for="(p, i) in programs"
                :key="i"
                class="now-list-line now-list-line--static"
                :class="{ 'now-list-line--on': i === activeProgram, 'now-list-line--past': isPast(p) }"
                :data-on="i === activeProgram ? '1' : '0'"
              >
                <span class="now-list-time mb-mono">{{ fmtClock(p.start_ms) }}</span>
                <span class="now-list-body">
                  <span class="now-list-main">{{ p.title }}</span>
                </span>
              </div>
            </div>
            <v-btn
              v-if="userHold"
              class="now-list-back"
              size="small"
              variant="flat"
              color="primary"
              rounded="pill"
              prepend-icon="$next"
              @click="resumeFollow"
            >
              {{ backLabel }}
            </v-btn>
          </template>
        </template>

        <!-- 投屏：内容由控制点提供，没有歌词/节目单 -->
        <template v-else-if="isDlna">
          <div class="now-list-empty">
            <v-icon icon="$live" size="40" class="mb-dim" />
            <div class="mt-3 text-body-large">DLNA 投屏中</div>
            <div class="text-caption mb-dim mt-1">{{ player.state?.dlna?.title || '' }}</div>
          </div>
        </template>

        <!-- 音乐歌词 -->
        <template v-else>
          <div v-if="offline" class="now-list-empty">
            <v-icon icon="$musicNote" size="40" class="mb-dim" />
            <div class="mt-3 text-body-large">音箱离线，歌词未知</div>
            <div class="text-caption mb-dim mt-1">音箱恢复上报后继续显示歌词。</div>
          </div>
          <div v-else-if="!lines.length" class="now-list-empty">
            <v-icon icon="$musicNote" size="40" class="mb-dim" />
            <div class="mt-3 text-body-large">还没有歌词</div>
            <div v-if="cur.album" class="text-caption mb-dim mt-1">专辑 · {{ cur.album }}</div>
          </div>
          <template v-else>
            <div
              ref="listEl"
              class="mb-scroll now-list"
              :class="{ 'now-list--browse': userHold }"
              @wheel.passive="onUserScroll($event)"
              @touchmove.passive="onUserScroll($event)"
              @pointerdown="onUserScroll($event)"
            >
              <div
                v-for="(l, i) in lines"
                :key="i"
                class="now-list-line"
                :class="{ 'now-list-line--on': i === activeLyric }"
                :style="{ opacity: lineOpacity(i) }"
                :data-on="i === activeLyric ? '1' : '0'"
                role="button"
                tabindex="0"
                @click="player.actions.seekTo(l.t_ms)"
                @keyup.enter="player.actions.seekTo(l.t_ms)"
              >
                <span class="now-list-time mb-mono">{{ fmtMs(l.t_ms) }}</span>
                <span class="now-list-body">
                  <span class="now-list-main">{{ l.main }}</span>
                  <span v-if="l.trans" class="now-list-trans">{{ l.trans }}</span>
                </span>
              </div>
            </div>
            <v-btn
              v-if="userHold"
              class="now-list-back"
              size="small"
              variant="flat"
              color="primary"
              rounded="pill"
              prepend-icon="$next"
              @click="resumeFollow"
            >
              {{ backLabel }}
            </v-btn>
          </template>
        </template>
      </div>
    </div>

    <!-- 线路选择：居中对话框（v-menu 没有 activator 时会贴在页面左上角） -->
    <v-dialog v-model="lineMenu" max-width="360">
      <v-card title="选择线路" variant="flat" color="surface" rounded="lg">
        <v-list density="compact" nav>
          <v-list-item
            v-for="i in live?.lines || 1"
            :key="i"
            :prepend-icon="i - 1 === (live?.line || 0) ? '$ok' : undefined"
            :title="`线路 ${i}`"
            :active="i - 1 === (live?.line || 0)"
            @click="pickLine(i - 1)"
          />
        </v-list>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="lineMenu = false">取消</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>
  </div>
</template>

<style scoped>
.now-root {
  position: relative;
  height: 100%;
  overflow: hidden;
  /* 兜底底色（没有在播内容、渐变层还没铺上时可见）：100% 处与播放器栏同色 */
  background: linear-gradient(180deg, #17202c 0%, #1a2433 55%, #171c23 100%);
  color: #fff;
}
/* 浅色主题：整页跟着亮起来，文字换成 on-surface（深色），否则就是白底白字 */
.now-root--light {
  background: linear-gradient(180deg, #eef2f8 0%, #f7f9fc 55%, #ffffff 100%);
  color: rgb(var(--v-theme-on-surface));
}
.now-bg {
  position: absolute;
  inset: 0;
}
.now-bg-layer {
  position: absolute;
  inset: 0;
  opacity: 0;
  transition: opacity 0.8s ease;
}
.now-bg-layer--on {
  opacity: 1;
}
.now-grid {
  position: relative;
  z-index: 1;
  height: 100%;
  display: grid;
  grid-template-columns: 2fr 3fr; /* 左 40% / 右 60% */
  gap: 8px;
  padding: 20px 24px 20px;
}

/* ---- 返回按钮 ---- */
.now-back {
  position: absolute;
  top: 10px;
  right: 18px;
  z-index: 2;
}

/* ---- 左栏 ---- */
.now-left {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 14px;
  min-height: 0;
  padding: 8px;
}

.disc-btn {
  position: relative;
  width: min(340px, 80%, 42vh);
  aspect-ratio: 1;
  padding: 0;
  border: 0;
  background: none;
  border-radius: 50%;
  cursor: pointer;
  flex: none;
}
.disc {
  position: absolute;
  inset: 0;
  border-radius: 50%;
  overflow: hidden;
  /* 细微高光环 + 投影 */
  box-shadow:
    0 16px 48px rgba(0, 0, 0, 0.55),
    0 0 0 1px var(--mb-line),
    0 0 30px var(--mb-tint);
  animation: disc-spin 18s linear infinite;
  animation-play-state: running;
  will-change: transform;
}
.disc--paused {
  animation-play-state: paused;
}
@keyframes disc-spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}
.disc-img {
  position: absolute;
  inset: 0;
  border-radius: 50%;
}
.disc-img--empty {
  background: var(--mb-tint);
}
/* 仿唱片标签：浅色圆心 + 中孔 */
.disc-label {
  position: absolute;
  left: 50%;
  top: 50%;
  width: 18%;
  height: 18%;
  transform: translate(-50%, -50%);
  border-radius: 50%;
  background: rgba(238, 240, 244, 0.88);
  display: flex;
  align-items: center;
  justify-content: center;
  box-shadow: 0 0 10px rgba(0, 0, 0, 0.4);
}
.disc-hole {
  width: 26%;
  height: 26%;
  border-radius: 50%;
  background: #10131a;
}
.disc-hover {
  position: absolute;
  inset: 0;
  border-radius: 50%;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 6px;
  font-size: 13px;
  color: #fff;
  background: rgba(0, 0, 0, 0.45);
  opacity: 0;
  transition: opacity 0.18s ease;
}
.disc-btn:hover .disc-hover {
  opacity: 1;
}

/* 直播台标 / 空闲占位：方形卡片（空闲态明确不用唱片样式） */
.now-tile {
  flex: none;
  width: min(280px, 72%, 40vh);
  aspect-ratio: 1;
  border-radius: 20px;
  background: var(--mb-tint);
  box-shadow:
    0 16px 48px rgba(0, 0, 0, 0.45),
    0 0 0 1px var(--mb-line);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}
.now-tile--empty {
  background: var(--mb-hover);
  box-shadow: 0 0 0 1px var(--mb-line);
}
.now-tile-img {
  width: 82%;
  height: 82%;
}

.now-meta {
  text-align: center;
  max-width: 100%;
  min-width: 0;
}
.now-title {
  font-size: 22px;
  font-weight: 700;
  line-height: 1.3;
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
}
.now-sub {
  margin-top: 4px;
  font-size: 14px;
  opacity: 0.72;
}
.now-actions {
  display: flex;
  gap: 12px;
}

/* ---- 右栏：通用可滚动列表（歌词 / 节目单共用双模式） ---- */
.now-right {
  position: relative;
  min-width: 0;
  min-height: 0;
  display: flex;
}
.now-list {
  /* 跟随模式：字号大、段间距大；双行内部的行距由 .now-list-trans 固定 */
  --list-size: 18px;
  --list-size-on: 24px;
  --list-gap: 14px;
  --list-time-w: 0px;
  --list-time-op: 0;
  --list-time-gap: 0px;
  flex: 1;
  min-height: 0;
  padding: 24px 12px 45vh;
  /* 上下渐隐遮罩 */
  mask-image: linear-gradient(180deg, transparent 0, #000 9%, #000 91%, transparent 100%);
  -webkit-mask-image: linear-gradient(180deg, transparent 0, #000 9%, #000 91%, transparent 100%);
}
/* 浏览模式（手动滚动之后、暂停跟随）：显示行时间；字号沿用原来的正常模式 */
.now-list--browse {
  --list-size: 16px;
  --list-size-on: 20px;
  --list-gap: 8px;
  --list-time-w: 44px;
  --list-time-op: 0.5;
  --list-time-gap: 12px;
}
/* 节目单：时间本身就是内容（靠它区分场次），两种模式都保留 */
.now-list--epg {
  --list-time-w: 52px;
  --list-time-op: 0.85;
  --list-time-gap: 12px;
}
/* 定位测量那一帧临时关掉行过渡：浏览/跟随两种模式行高不同，过渡期间量出来的
   位置会继续漂移（这就是以前「回到当前节目」停在错误位置的原因）。 */
.now-list--instant .now-list-line,
.now-list--instant .now-list-time {
  transition: none !important;
}
.now-list-line {
  display: flex;
  gap: 0;
  padding: var(--list-gap) 12px;
  border-radius: 10px;
  cursor: pointer;
  line-height: 1.45;
  font-size: var(--list-size);
  transition:
    opacity 0.25s ease,
    font-size 0.25s ease,
    padding 0.25s ease,
    color 0.25s ease,
    background-color 0.15s ease;
}
.now-list-line:hover {
  background: var(--mb-hover);
}
.now-list-line--static {
  cursor: default;
}
.now-list-line--static:hover {
  background: transparent;
}
.now-list-line--past {
  opacity: 0.5;
}
.now-list-time {
  flex: none;
  width: var(--list-time-w);
  margin-right: var(--list-time-gap);
  padding-top: 3px;
  font-size: 12px;
  opacity: var(--list-time-op);
  overflow: hidden;
  white-space: nowrap;
  transition:
    width 0.25s ease,
    margin-right 0.25s ease,
    opacity 0.25s ease;
}
.now-list--epg .now-list-time {
  padding-top: 0;
}
.now-list-body {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.now-list-trans {
  font-size: 0.82em;
  font-weight: 400;
  opacity: 0.72;
  /* 双行歌词之间的行距固定，不随模式字号变化（只放大段与段之间的间距） */
  line-height: 20px;
  margin-top: 1px;
}
.now-list-line--on {
  font-size: var(--list-size-on);
  font-weight: 700;
  color: v-bind('lyricAccent');
}
.now-list-line--on .now-list-time {
  opacity: 0.8;
}
.now-list-empty {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  text-align: center;
  opacity: 0.75;
}
.now-list-back {
  position: absolute;
  left: 50%;
  bottom: 18px;
  transform: translateX(-50%);
  box-shadow: 0 8px 20px rgba(0, 0, 0, 0.4);
}

/* ---- 窄屏：上下堆叠 ---- */
@media (max-width: 959px) {
  .now-grid {
    grid-template-columns: 1fr;
    grid-template-rows: auto 1fr;
    padding: 14px 12px 12px;
    gap: 6px;
  }
  .now-left {
    justify-content: flex-start;
    gap: 10px;
    padding: 4px;
    overflow: visible;
  }
  .disc-btn {
    width: min(180px, 44vw);
  }
  .now-tile {
    width: min(150px, 40vw);
    border-radius: 16px;
  }
  .now-title {
    font-size: 17px;
    -webkit-line-clamp: 1;
  }
  .now-sub {
    font-size: 12px;
  }
  .now-list {
    padding: 8px 8px 30vh;
    --list-size: 16px;
    --list-size-on: 20px;
    --list-gap: 10px;
  }
  .now-list--browse {
    --list-size: 15px;
    --list-size-on: 18px;
    --list-gap: 6px;
  }
  .now-list--epg {
    --list-time-w: 46px;
    --list-time-gap: 10px;
  }
}
</style>
