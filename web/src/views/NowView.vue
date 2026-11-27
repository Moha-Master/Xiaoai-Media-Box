<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useTheme } from 'vuetify'
import { getPalette } from '../api/client'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'
import { fmtMs } from '../utils/format'

const { go } = useHashRoute()
const theme = useTheme()

// ---- 取色背景 ----
// 与后端 defaultPalette（internal/app/recommend.go）保持一致的蓝灰系兜底。
const FALLBACK = { vibrant: '#4ea1ff', dark: '#1a2433', muted: '#2a3542' }
const vibrant = ref(FALLBACK.vibrant)
const palDark = ref(FALLBACK.dark)

/** 渐变收尾色 = 播放器栏 surface，跟随亮暗主题（衔接处无色带） */
const surfaceColor = computed(() => theme.global.current.value.colors.surface || '#171c23')

const isDark = computed(() => theme.global.current.value.dark)

/** 歌词区实际落在的背景色：深色上是 palette.dark；浅色上把同一颜色提亮到近白。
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

let palSeq = 0
watch(
  () => player.current?.id,
  async (id) => {
    if (!id) return
    const seq = ++palSeq
    try {
      const p = await getPalette(id)
      if (seq !== palSeq) return // 换曲竞态：只认最后一单
      const next = gradientOf(p.vibrant || FALLBACK.vibrant, p.dark || FALLBACK.dark)
      vibrant.value = p.vibrant || FALLBACK.vibrant
      palDark.value = p.dark || FALLBACK.dark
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
    } catch {
      /* 静默：保留当前颜色（后端失败也会给 fallback 调色板） */
    }
  },
  { immediate: true },
)

// 切亮暗主题时，用当前色 + 新 surface 重画正在显示的那层渐变
watch(
  () => theme.global.name.value,
  () => {
    const next = gradientOf(vibrant.value, palDark.value)
    if (flip.value) bgA.value = next
    else bgB.value = next
  },
)

// ---- 唱片 ----
const cur = computed(() => player.current)
const hotBusy = computed(() => player.busy === '心动模式' || player.busy === '心动停止')
const hotOn = computed(() => !!player.hotmode?.on)

// ---- 可读的歌词高亮色 ----
// 直接用取色主色做当前行颜色，在深色渐变上经常和背景糊成一片。
// 以歌词区背景（palDark）为参照算 WCAG 对比度，不足 4.5:1 就沿白/黑方向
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

// ---- 试听标记（进度条已移除，只留可读的区间提示）----
const isTrial = computed(() => player.isTrial)
const offline = computed(() => player.unreachable)
const trialTitle = computed(() =>
  isTrial.value
    ? `VIP 试听片段：${fmtMs(player.trialStartMs)}–${fmtMs(player.playableEndMs)}（原曲 ${fmtMs(player.durationMs)}）`
    : undefined,
)

function toggleHotmode() {
  if (hotOn.value) player.actions.stopHotmode()
  else player.actions.startHotmode('current')
}

// ---- 歌词 ----
// 双语歌词在服务端拼成「原文 / 翻译」（internal/netease/netease.go 的 Lyric），
// 这里拆成两行显示；翻译里如果还有 " / " 就并回第二行，不丢内容。
const lines = computed(() =>
  (player.lyric?.lines || []).map((l) => {
    const text = l.text || ''
    const i = text.indexOf(' / ')
    return i > 0
      ? { t_ms: l.t_ms, main: text.slice(0, i), trans: text.slice(i + 3) }
      : { t_ms: l.t_ms, main: text, trans: '' }
  }),
)
const active = computed(() => {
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
  const d = Math.abs(i - active.value)
  if (d === 0) return 1
  return Math.max(0.18, 0.55 - 0.12 * (d - 1))
}

const lyricEl = ref<HTMLElement | null>(null)
// 手动滚动后进入「浏览模式」：停止自动跟随、显示行时间；
// 最后一次滚动后 10 秒自动回到跟随，点「回到当前歌词」可立即恢复。
const userHold = ref(false)
let holdTimer: number | undefined

function clearHoldTimer() {
  if (holdTimer !== undefined) {
    clearTimeout(holdTimer)
    holdTimer = undefined
  }
}

function onUserScroll(e?: Event) {
  if (!lines.value.length) return
  // 点在歌词行上是 seek，不是滚动；拖动滚动条/空白处才算
  if (e && e.type === 'pointerdown') {
    const t = e.target as HTMLElement
    if (t?.closest?.('.now-lyric-line')) return
  }
  userHold.value = true
  clearHoldTimer()
  holdTimer = window.setTimeout(() => {
    holdTimer = undefined
    userHold.value = false
    scrollToActive()
  }, 10000)
}

async function scrollToActive() {
  await nextTick()
  lyricEl.value?.querySelector('[data-on="1"]')?.scrollIntoView({ block: 'center', behavior: 'smooth' })
}

function resumeFollow() {
  clearHoldTimer()
  userHold.value = false
  scrollToActive()
}

// 进度驱动的行变化才滚动；换歌（lines 整体更换）也回正
watch(active, () => {
  if (!userHold.value && active.value >= 0) scrollToActive()
})
watch(
  () => player.current?.id,
  () => {
    clearHoldTimer()
    userHold.value = false
    scrollToActive()
  },
)
onMounted(scrollToActive)
onUnmounted(clearHoldTimer)
</script>

<template>
  <div class="now-root" :class="{ 'now-root--light': !isDark }">
    <!-- 取色背景：两层交叉淡入，内容层浮在上面 -->
    <div class="now-bg" aria-hidden="true">
      <div class="now-bg-layer" :class="{ 'now-bg-layer--on': flip }" :style="{ background: bgA }" />
      <div class="now-bg-layer" :class="{ 'now-bg-layer--on': !flip }" :style="{ background: bgB }" />
    </div>

    <div class="now-grid">
      <!-- 返回首页：内容区右上角悬浮 -->
      <v-btn class="now-back" icon="$down" variant="text" size="large" title="返回首页" @click="go('music')" />

      <!-- 左：唱片 + 曲目信息 + 操作 -->
      <div class="now-left mb-scroll">
        <button class="disc-btn" :title="player.playing ? '点击暂停' : '点击播放'" :disabled="!cur" @click="player.actions.toggle()">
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
            {{ cur ? cur.name : '没有播放中的歌曲' }}
            <v-chip v-if="isTrial" size="x-small" variant="tonal" color="warning" class="ml-2" :title="trialTitle">
              试听
            </v-chip>
            <v-chip
              v-if="offline"
              size="x-small"
              variant="flat"
              color="error"
              class="ml-2"
              title="设备主动上报静默超时，状态与进度冻结为未知"
            >
              设备离线 · 状态未知
            </v-chip>
          </div>
          <div class="now-sub">
            <template v-if="cur">{{ cur.artists }}<span v-if="cur.album"> · {{ cur.album }}</span></template>
            <template v-else>去「首页」或搜索挑一首</template>
          </div>
        </div>

        <div class="now-actions">
          <v-btn
            :icon="player.liked ? '$heart' : '$heartOutline'"
            variant="tonal"
            :color="player.liked ? 'error' : 'secondary'"
            :title="player.liked ? '取消红心' : '红心收藏'"
            :disabled="!cur"
            @click="player.actions.toggleLike()"
          />
          <v-btn
            :icon="hotOn ? '$heartPulse' : '$hotmode'"
            variant="tonal"
            :color="hotOn ? 'error' : 'secondary'"
            :title="hotOn ? '退出心动模式' : '以当前曲为种子无限续杯'"
            :disabled="!cur"
            :loading="hotBusy"
            @click="toggleHotmode"
          />
        </div>
      </div>

      <!-- 右：歌词流 -->
      <div class="now-right">
        <div v-if="!cur" class="now-lyric-empty">
          <v-icon icon="$disc" size="40" class="mb-dim" />
          <div class="mt-3">没有播放中的歌曲</div>
        </div>
        <div v-else-if="offline" class="now-lyric-empty">
          <v-icon icon="$musicNote" size="40" class="mb-dim" />
          <div class="mt-3 text-body-large">设备离线，歌词未知</div>
          <div class="text-caption mb-dim mt-1">音箱恢复上报后自动继续（不会拿冻结位置硬猜行号）</div>
        </div>
        <div v-else-if="!lines.length" class="now-lyric-empty">
          <v-icon icon="$musicNote" size="40" class="mb-dim" />
          <div class="mt-3 text-body-large">暂无歌词</div>
          <div v-if="cur.album" class="text-caption mb-dim mt-1">专辑 · {{ cur.album }}</div>
        </div>
        <template v-else>
          <div
            ref="lyricEl"
            class="mb-scroll now-lyric"
            :class="{ 'now-lyric--browse': userHold }"
            @wheel.passive="onUserScroll($event)"
            @touchmove.passive="onUserScroll($event)"
            @pointerdown="onUserScroll($event)"
          >
            <div
              v-for="(l, i) in lines"
              :key="i"
              class="now-lyric-line"
              :class="{ 'now-lyric-line--on': i === active }"
              :style="{ opacity: lineOpacity(i) }"
              :data-on="i === active ? '1' : '0'"
              role="button"
              tabindex="0"
              @click="player.actions.seekTo(l.t_ms)"
              @keyup.enter="player.actions.seekTo(l.t_ms)"
            >
              <span class="now-lyric-time mb-mono">{{ fmtMs(l.t_ms) }}</span>
              <span class="now-lyric-body">
                <span class="now-lyric-main">{{ l.main }}</span>
                <span v-if="l.trans" class="now-lyric-trans">{{ l.trans }}</span>
              </span>
            </div>
          </div>
          <v-btn v-if="userHold" class="now-lyric-back" size="small" variant="flat" color="primary" rounded="pill" prepend-icon="$next" @click="resumeFollow">
            回到当前歌词
          </v-btn>
        </template>
      </div>
    </div>
  </div>
</template>

<style scoped>
.now-root {
  position: relative;
  height: 100%;
  overflow: hidden;
  /* 兜底底色（没有在播歌曲、渐变层还没铺上时可见）：100% 处与播放器栏同色 */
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

/* ---- 返回首页按钮 ---- */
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
.disc-btn:disabled {
  cursor: default;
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
.disc-btn:not(:disabled):hover .disc-hover {
  opacity: 1;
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

/* ---- 右栏：歌词 ---- */
.now-right {
  position: relative;
  min-width: 0;
  min-height: 0;
  display: flex;
}
.now-lyric {
  /* 跟随模式：字号大、段间距大；双行内部的行距由 .now-lyric-trans 固定 */
  --lyric-size: 18px;
  --lyric-size-on: 24px;
  --lyric-gap: 14px;
  --lyric-time-w: 0px;
  --lyric-time-op: 0;
  --lyric-time-gap: 0px;
  flex: 1;
  min-height: 0;
  padding: 24px 12px 45vh;
  /* 上下渐隐遮罩 */
  mask-image: linear-gradient(180deg, transparent 0, #000 9%, #000 91%, transparent 100%);
  -webkit-mask-image: linear-gradient(180deg, transparent 0, #000 9%, #000 91%, transparent 100%);
}
/* 浏览模式（手动滚动之后、暂停跟随）：显示行时间；字号沿用原来的正常模式 */
.now-lyric--browse {
  --lyric-size: 16px;
  --lyric-size-on: 20px;
  --lyric-gap: 8px;
  --lyric-time-w: 44px;
  --lyric-time-op: 0.5;
  --lyric-time-gap: 12px;
}
.now-lyric-line {
  display: flex;
  gap: 0;
  padding: var(--lyric-gap) 12px;
  border-radius: 10px;
  cursor: pointer;
  line-height: 1.45;
  font-size: var(--lyric-size);
  transition:
    opacity 0.25s ease,
    font-size 0.25s ease,
    padding 0.25s ease,
    color 0.25s ease,
    background-color 0.15s ease;
}
.now-lyric-line:hover {
  background: var(--mb-hover);
}
.now-lyric-time {
  flex: none;
  width: var(--lyric-time-w);
  margin-right: var(--lyric-time-gap);
  padding-top: 3px;
  font-size: 12px;
  opacity: var(--lyric-time-op);
  overflow: hidden;
  white-space: nowrap;
  transition:
    width 0.25s ease,
    margin-right 0.25s ease,
    opacity 0.25s ease;
}
.now-lyric-body {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.now-lyric-trans {
  font-size: 0.82em;
  font-weight: 400;
  opacity: 0.72;
  /* 双行歌词之间的行距固定，不随模式字号变化（只放大段与段之间的间距） */
  line-height: 20px;
  margin-top: 1px;
}
.now-lyric-line--on {
  font-size: var(--lyric-size-on);
  font-weight: 700;
  color: v-bind('lyricAccent');
}
.now-lyric-line--on .now-lyric-time {
  opacity: 0.8;
}
.now-lyric-empty {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  text-align: center;
  opacity: 0.75;
}
.now-lyric-back {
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
  .now-title {
    font-size: 17px;
    -webkit-line-clamp: 1;
  }
  .now-sub {
    font-size: 12px;
  }
  .now-lyric {
    padding: 8px 8px 30vh;
    --lyric-size: 16px;
    --lyric-size-on: 20px;
    --lyric-gap: 10px;
  }
  .now-lyric--browse {
    --lyric-size: 15px;
    --lyric-size-on: 18px;
    --lyric-gap: 6px;
  }
}
</style>
