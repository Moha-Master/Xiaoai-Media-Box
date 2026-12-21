<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import LiveChannelPane from './LiveChannelPane.vue'
import QueuePane from './QueuePane.vue'
import { useHashRoute } from '../composables/useHashRoute'
import { setBarHeight } from '../composables/useBarHeight'
import { player } from '../stores/player'
import { fmtMs } from '../utils/format'

const { go } = useHashRoute()
const showQueue = ref(false)

// 实测自身高度，布局预留（wrap 的 padding-bottom）跟着走
const barRoot = ref<HTMLElement | null>(null)
let ro: ResizeObserver | undefined
onMounted(() => {
  if (barRoot.value) setBarHeight(barRoot.value.offsetHeight)
  ro = new ResizeObserver((entries) => {
    const h = entries[0]?.borderBoxSize?.[0]?.blockSize || barRoot.value?.offsetHeight || 0
    if (h) setBarHeight(h)
  })
  if (barRoot.value) ro.observe(barRoot.value)
})
onUnmounted(() => ro?.disconnect())

const cur = computed(() => player.current)
const dur = computed(() => player.durationMs || cur.value?.duration_ms || 0)
const pos = computed(() => Math.min(player.positionMs, dur.value || player.positionMs))

// ---- 电视直播形态 ----
// current 已在 store 里合成成 Track（标题/艺人/专辑/台标），这里只管形态：
// 进度条不可拖动，改成「当前节目进度」展示；除音量与全屏入口外的按钮一律隐藏。
// 没有节目单（liveProgram=null）时整条进度行隐藏——不拿 0/0 硬画一条空槽。
const live = computed(() => player.live)
const isLive = computed(() => player.isLive)
const isDlna = computed(() => player.isDlna)
const isExternal = computed(() => player.isExternal)
const liveProgram = computed(() => player.liveProgram)
const livePct = computed(() => {
  const p = liveProgram.value
  return p && p.dur > 0 ? Math.min(100, (p.pos / p.dur) * 100) : 0
})
const liveEndClock = computed(() => {
  const p = liveProgram.value
  if (!p) return ''
  const d = new Date(p.endMs)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
})
// 直播故障红标：fault=true 时显示（换线过 / 全部失败 / 已暂停 / 用户已停止）。
// 文案按 fault_reason 区分；tooltip 给出原因、换线次数与上次换线时间。
const liveFault = computed(() => !!live.value?.fault)
// halted 是「我们自己停的」（用户暂停 / 页面外按键停播），不是错误：
// 用中性 chip，别在每次暂停时亮一个红色故障标。
const liveFaultInfo = computed(() => live.value?.fault_reason === 'halted')
const liveFaultLabel = computed(() => {
  const reason = live.value?.fault_reason
  if (reason === 'halted') return '直播已停止'
  if (reason === 'all_lines_failed') return '线路全部不可用'
  return (live.value?.line_switches ?? 0) > 0 ? '线路故障，已切换' : '线路故障'
})
const liveFaultTitle = computed(() => {
  const lv = live.value
  if (!lv) return undefined
  const parts = [`原因：${lv.fault_reason || '未知'}`]
  if (lv.line_switches > 0) {
    parts.push(`已自动换线 ${lv.line_switches} 次`)
    if (lv.last_switch_at > 0) parts.push(`上次切换 ${new Date(lv.last_switch_at * 1000).toLocaleTimeString()}`)
  }
  if (lv.lines_tried?.length) parts.push(`已试过线路：${lv.lines_tried.map((n) => n + 1).join('、')}`)
  return parts.join('；')
})
// 进度条左端只留四个字，避免长节目名把进度条挤扁；完整标题放在 title 里。
const liveProgShort = computed(() => {
  const t = liveProgram.value?.title || ''
  return t.length > 4 ? `${t.slice(0, 4)}…` : t
})

// 跨内容统一的中心控制：prev/next 只在「存在下一个目标」时可用。
// 直播态下 prev/next 是**分组内换台**（服务端 LiveStep，环形），组内只有
// 一个频道时置灰（服务端也会把它当空操作）。
const canSkip = computed(() =>
  isExternal.value || isDlna.value
    ? false
    : isLive.value
      ? (player.live?.group_total ?? 0) > 1
      : !!cur.value && player.queueTotal > 1,
)
const prevTitle = computed(() => (isLive.value ? '上一频道' : '上一首'))
const nextTitle = computed(() => (isLive.value ? '下一频道' : '下一首'))

// 设备不可达：整个播放器显示「未知」——时间用 --:--、进度条禁用并抹掉填充，
// 而不是把冻结的旧值当成真值继续画（那会让人以为"还在播到 3:12"）。
const offline = computed(() => player.unreachable)
// 起播失败：下发后设备始终没认领这首歌。必须显式说出来，否则界面只剩
// 「歌名在走、音箱没声」这种最难查的假象。
const startFailed = computed(() => !!player.playError)
const startFailedTitle = computed(() =>
  player.playError ? `${player.playError.reason}（${player.playError.label}）` : undefined,
)

// ---- 可播片段进度条（原曲时间轴；VIP 曲目没有畅听权益时只有片段）----
// 底槽代表原曲总长；可播区间用 accent 色带高亮、区间外压暗。
// v-slider 的轨道两端各让出半个 thumb（thumb-size=11 → 5.5px），overlay 用同样的
// calc 几何对齐：left = 5.5px + (100% - 11px) * pct。
const isTrial = computed(() => player.isTrial)
const bandStyle = computed(() => {
  if (!dur.value || !isTrial.value) return { display: 'none' }
  const d = dur.value
  return {
    left: `calc(5.5px + (100% - 11px) * ${(player.trialStartMs / d).toFixed(4)})`,
    width: `calc((100% - 11px) * ${((player.playableEndMs - player.trialStartMs) / d).toFixed(4)})`,
  }
})
const dimLeftStyle = computed(() => {
  if (!dur.value || !isTrial.value) return { display: 'none' }
  return { left: '5.5px', width: `calc((100% - 11px) * ${(player.trialStartMs / dur.value).toFixed(4)})` }
})
const dimRightStyle = computed(() => {
  if (!dur.value || !isTrial.value) return { display: 'none' }
  const e = player.playableEndMs / dur.value
  return {
    left: `calc(5.5px + (100% - 11px) * ${e.toFixed(4)})`,
    width: `calc((100% - 11px) * ${(1 - e).toFixed(4)})`,
  }
})
const trialTitle = computed(() =>
  isTrial.value
    ? `VIP 曲目：可播 ${fmtMs(player.trialStartMs)}–${fmtMs(player.playableEndMs)}（原曲 ${fmtMs(dur.value)}）`
    : undefined,
)

// ---- 播放模式：心动模式也在这一枚图标上（官方客户端也是这样）----
// 心动是「特殊的列表播放模式」：开着时图标变心率、点它即退出心动回到列表循环。
const hotOn = computed(() => !!player.hotmode?.on)
const modeIcon = computed(() => {
  if (hotOn.value) return '$heartPulse'
  if (player.repeat === 'none') return '$repeatOff'
  if (player.repeat === 'single') return '$repeatOne'
  return player.shuffle ? '$shuffle' : '$repeat'
})
const modeOn = computed(() => hotOn.value || player.repeat !== 'list' || player.shuffle)
const modeTitle = computed(() => {
  if (hotOn.value) return '心动模式（点击切换到列表循环）'
  if (player.repeat === 'none') return '不循环（点击切换）'
  if (player.repeat === 'single') return '单曲循环（点击切换）'
  return player.shuffle ? '随机播放（点击切换）' : '列表循环（点击切换）'
})
const volIcon = computed(() => (player.muted || player.volume === 0 ? '$volMute' : player.volume < 40 ? '$volLow' : '$volHigh'))

// ---- 音量滑块 ----
// 拖动过程中只改本地草稿，**松手（@end）才落一次 POST**；键盘方向键用 keyup 兜底。
// 直接绑 player.volume 会在每个 mousemove 上发一次请求；ssh 播放器每次操作
// 新建一条连接，并发握手会被设备 sshd 直接 reset（实测 12 并发挂 7 个）。
const volDraft = ref(player.muted ? 0 : player.volume)
let volDragging = false
watch(
  () => [player.volume, player.muted] as const,
  ([v, m]) => {
    if (!volDragging) volDraft.value = m ? 0 : v
  },
)
function flushVolume() {
  volDragging = false
  const v = volDraft.value
  if (player.muted || v !== player.volume) void player.actions.setVolume(v)
}
function onVolumeInput(v: number) {
  volDraft.value = Math.round(v)
  volDragging = true
}
function onVolumeEnd(v: number) {
  volDraft.value = Math.round(v)
  flushVolume()
}

// ---- 进度条滑块 ----
// 和音量同一套：拖动只改草稿，松手才发一次 /api/seek。
// 每次 seek 不是一次 SSH 就完事：player_set_positon 后还要回读确认（最多两轮），
// 按 mousemove 发会成倍放大设备操作。
const seekDraft = ref(0)
let seekDragging = false
watch(
  () => [pos.value, dur.value] as const,
  ([p, d]) => {
    if (!seekDragging) seekDraft.value = d > 0 ? (p / d) * 100 : 0
  },
  { immediate: true },
)
function flushSeek() {
  seekDragging = false
  if (!dur.value) return
  const target = Math.round((seekDraft.value / 100) * dur.value)
  // 松手位置和当前进度差不到 0.5 秒就不用下发
  if (Math.abs(target - player.positionMs) < 500) return
  void player.actions.seekTo(target)
}
function onSeekInput(v: number) {
  seekDraft.value = v
  seekDragging = true
}
function onSeekEnd(v: number) {
  seekDraft.value = v
  flushSeek()
}
const busyPlay = computed(() => player.busy === '继续' || player.busy === '暂停')
</script>

<template>
  <div ref="barRoot" class="mb-bar">
    <div class="mb-bar-inner">
      <!-- 左：曲目信息（音乐=圆形仿唱片旋转；直播=方形台标不转） -->
      <div class="mb-bar-col mb-bar-info">
        <div
          v-if="cur && isLive"
          class="bar-tile"
          title="查看直播全屏"
          @click="go('now')"
        >
          <v-img v-if="cur.cover" :src="cur.cover" cover class="bar-tile-img" />
          <v-icon v-else icon="$tv" size="22" class="mb-dim" />
        </div>
        <!-- 投屏：方形图标（不是唱片），点击进全屏页 -->
        <div
          v-else-if="cur && isDlna"
          class="bar-tile"
          title="查看投屏"
          @click="go('now')"
        >
          <v-icon icon="$live" size="22" class="mb-dim" />
        </div>
        <div
          v-else-if="cur && isExternal"
          class="bar-tile"
          title="外部播放"
        >
          <v-icon icon="$broadcast" size="22" class="mb-dim" />
        </div>
        <div
          v-else-if="cur"
          class="bar-disc"
          :class="{ 'bar-disc--paused': !player.playing }"
          title="查看正在播放"
          @click="go('now')"
        >
          <v-img :src="cur.cover" cover class="bar-disc-img" />
          <div class="bar-disc-label"><div class="bar-disc-hole" /></div>
        </div>
        <div v-else class="mb-bar-placeholder">
          <v-icon icon="$musicNote" size="24" class="mb-dim" />
        </div>
        <div class="mb-bar-text">
          <div
            class="text-body-medium text-truncate"
            :class="{ 'mb-track-link': cur && !isExternal }"
            :title="cur ? `${cur.name} · ${isExternal ? '外部播放' : isDlna ? '查看投屏' : isLive ? '查看直播' : '查看正在播放'}` : undefined"
            @click="cur && !isExternal && go('now')"
          >
            {{ cur ? cur.name : '没有播放中的内容' }}
            <v-chip
              v-if="player.pendingNavLabel"
              size="x-small"
              variant="tonal"
              color="primary"
              class="ml-1"
              title="操作正在合并，先显示目标曲目，确认后自动同步"
            >
              {{ player.pendingNavLabel }}
            </v-chip>
            <v-chip
              v-if="isTrial"
              size="x-small"
              variant="tonal"
              color="warning"
              class="ml-1"
              :title="trialTitle"
            >
              VIP
            </v-chip>
            <v-chip
              v-if="offline"
              size="x-small"
              variant="flat"
              color="error"
              class="ml-1"
              title="音箱上报中断，状态暂时未知"
            >
              音箱离线
            </v-chip>
            <v-chip
              v-if="!isLive && startFailed"
              size="x-small"
              variant="flat"
              color="error"
              class="ml-1"
              :title="startFailedTitle"
            >
              起播失败
            </v-chip>
          </div>
          <div class="text-caption mb-dim text-truncate">
            <template v-if="cur">{{ cur.artists }}<span v-if="cur.album"> · {{ cur.album }}</span></template>
            <template v-else>去「网易云音乐」挑一首，或使用搜索</template>
          </div>
        </div>
      </div>

      <!-- 中：上=统一传输控制（左/右为内容专属操作，可为空），下=进度（可拖/不可拖/无） -->
      <div class="mb-bar-col mb-bar-center">
        <div class="mb-transport">
          <!-- 左：内容专属操作（空闲态没有可操作对象，整块留空） -->
          <div class="mb-transport-side mb-transport-side--left">
            <v-btn
              v-if="!isLive && !isDlna && !isExternal && cur"
              :icon="player.liked ? '$heart' : '$heartOutline'"
              size="small"
              variant="text"
              :color="player.liked ? 'error' : 'secondary'"
              :title="player.liked ? '取消红心' : '红心收藏'"
              @click="player.actions.toggleLike()"
            />
          </div>

          <!-- 中：所有内容共用的 prev / play-pause / next -->
          <div class="mb-transport-main">
            <v-btn
              icon="$prev"
              variant="text"
              size="small"
              :title="prevTitle"
              :disabled="!canSkip || !!player.busy"
              @click="player.actions.prev()"
            />
            <v-btn
              :icon="player.playing ? '$pause' : '$play'"
              variant="flat"
              rounded="circle"
              size="large"
              color="primary"
              :loading="busyPlay"
              :disabled="!cur"
              :title="player.playing ? '暂停' : isLive ? '从最新内容恢复直播' : isDlna ? '继续投屏' : isExternal ? '恢复外部播放' : '播放'"
              @click="player.actions.toggle()"
            />
            <v-btn
              icon="$next"
              variant="text"
              size="small"
              :title="nextTitle"
              :disabled="!canSkip || !!player.busy"
              @click="player.actions.next()"
            />
          </div>

          <!-- 右：内容专属操作。停止键固定紧跟 next 之后（直播没有模式键，就在最前）。
               空闲态（没有当前内容）连停止 / 模式 / 清单入口一起收掉。 -->
          <div class="mb-transport-side mb-transport-side--right">
            <template v-if="isLive">
              <v-btn icon="$stop" variant="text" size="small" title="停止直播" @click="player.actions.stopLive()" />
              <!-- 故障红标：紧跟停止键（信息列放不下长文案，操作区的 title 承载细节） -->
              <v-chip
                v-if="liveFault"
                size="x-small"
                :variant="liveFaultInfo ? 'tonal' : 'flat'"
                :color="liveFaultInfo ? undefined : 'error'"
                class="ml-1"
                :title="liveFaultTitle"
              >
                {{ liveFaultLabel }}
              </v-chip>
              <!-- 移动端右侧功能列是隐藏的，频道列表入口放在控制排里 -->
              <v-btn
                icon="$queue"
                variant="text"
                size="small"
                title="频道列表"
                class="d-md-none"
                @click="showQueue = !showQueue"
              />
            </template>
            <template v-else-if="isDlna">
              <v-btn icon="$stop" variant="text" size="small" title="停止投屏" @click="player.actions.stop()" />
            </template>
            <template v-else-if="isExternal">
              <v-btn icon="$stop" variant="text" size="small" title="停止外部播放" @click="player.actions.stop()" />
            </template>
            <template v-else-if="cur">
              <v-btn icon="$stop" variant="text" size="small" title="停止并清空队列" @click="player.actions.stop()" />
              <v-btn
                :icon="modeIcon"
                variant="text"
                size="small"
                :color="hotOn ? 'error' : modeOn ? 'primary' : 'secondary'"
                :title="modeTitle"
                :loading="player.busy === '播放模式'"
                @click="player.actions.cycleMode()"
              />
              <!-- 移动端右侧功能列是隐藏的，队列入口放在控制排里 -->
              <v-btn icon="$queue" variant="text" size="small" title="播放队列" class="d-md-none" @click="showQueue = !showQueue" />
            </template>
          </div>
        </div>

        <!-- 进度三态：音乐=可拖动；直播=当前节目进度（不可拖）；没有当前内容 / 直播无节目单=整行隐藏 -->
        <div v-if="isLive ? !!liveProgram : (!isExternal && !!cur)" class="mb-bar-progress">
          <template v-if="isLive">
            <span class="text-caption mb-dim live-prog-title" :title="liveProgram?.title">{{ liveProgShort }}</span>
            <div class="live-seek-wrap">
              <div class="live-seek-track" />
              <div class="live-seek-fill" :style="{ width: livePct + '%' }" />
            </div>
            <span class="text-caption mb-dim mb-mono mb-progress-time mb-progress-time--right">{{ liveEndClock }} 结束</span>
          </template>
          <template v-else>
            <span class="text-caption mb-dim mb-mono mb-progress-time">{{ offline ? '--:--' : fmtMs(pos) }}</span>
            <div class="mb-seek-wrap">
              <v-slider
                :model-value="seekDraft"
                :max="100"
                :step="0.1"
                color="primary"
                density="compact"
                hide-details
                thumb-size="11"
                :disabled="offline || !cur || !dur || !!player.optimistic"
                class="mb-seek"
                @update:model-value="(v: number) => onSeekInput(v)"
                @end="(v: number) => onSeekEnd(v)"
                @keyup="flushSeek"
              />
              <!-- 可播区段 overlay：落在区间外压暗，区间内 accent 色带高亮 -->
              <div class="mb-seek-dim" :style="dimLeftStyle" />
              <div class="mb-seek-dim" :style="dimRightStyle" />
              <div class="mb-seek-band" :style="bandStyle" />
            </div>
            <span class="text-caption mb-dim mb-mono mb-progress-time mb-progress-time--right">{{ offline ? '--:--' : fmtMs(dur) }}</span>
          </template>
        </div>
      </div>

      <!-- 右：通用功能（音量 + 媒体序列入口） -->
      <div class="mb-bar-col mb-bar-right">
        <div class="mb-vol-wrap">
          <v-btn
            :icon="volIcon"
            size="small"
            variant="text"
            :title="player.muted ? '取消静音' : '静音'"
            @click="player.actions.toggleMute()"
          />
          <span v-if="!player.online" class="mb-offline-dot" title="连接中断，正在重新连接" />
        </div>
        <v-slider
          :model-value="volDraft"
          :max="100"
          :step="1"
          color="primary"
          density="compact"
          hide-details
          thumb-size="11"
          style="width: 110px; flex: none"
          @update:model-value="(v: number) => onVolumeInput(v)"
          @end="(v: number) => onVolumeEnd(v)"
          @keyup="flushVolume"
        />
        <v-btn
          v-if="(isLive || player.hasQueue) && !isExternal && !isDlna"
          icon="$queue"
          size="small"
          variant="text"
          :title="isLive ? '频道列表' : '播放队列'"
          @click="showQueue = !showQueue"
        />
      </div>
    </div>
  </div>

  <!-- 媒体序列抽屉：标题栏/分组/内容/底部都由对应模块自己决定，抽屉只负责开合 -->
  <v-navigation-drawer
    v-model="showQueue"
    location="right"
    temporary
    :width="505"
    style="max-width: 100vw"
    color="surface"
  >
    <QueuePane
      v-if="!isLive"
      class="mb-drawer-seq"
      :open="showQueue"
      @close="showQueue = false"
    />
    <LiveChannelPane
      v-else
      class="mb-drawer-seq"
      :open="showQueue"
      @close="showQueue = false"
    />
  </v-navigation-drawer>
</template>

<style scoped>
.mb-bar {
  /* 独立于 Vuetify layout 系统：钉死在视口底部、横跨全宽（含侧栏区域） */
  position: fixed;
  left: 0;
  right: 0;
  bottom: 0;
  z-index: 500;
  display: block;
  background: rgb(var(--v-theme-surface));
  border-top: 1px solid var(--mb-line-weak);
  padding: 0 0 env(safe-area-inset-bottom);
}
.mb-bar-inner {
  max-width: 1500px;
  margin: 0 auto;
  padding: 8px 16px;
  display: grid;
  grid-template-columns: minmax(220px, 1.1fr) minmax(320px, 2fr) minmax(230px, 1fr);
  align-items: center;
  gap: 16px;
}
.mb-bar-info {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.mb-bar-text {
  min-width: 0;
  flex: 1;
}
.mb-track-link {
  cursor: pointer;
  transition: color 0.15s;
}
.mb-track-link:hover {
  color: rgb(var(--v-theme-primary));
}
.mb-bar-placeholder {
  width: 48px;
  height: 48px;
  border-radius: 10px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgb(var(--v-theme-surface-variant));
}

/* ---- 直播态：方形台标（不旋转）+ 节目进度条（不可拖） ---- */
.bar-tile {
  position: relative;
  flex: none;
  width: 48px;
  height: 48px;
  border-radius: 10px;
  overflow: hidden;
  cursor: pointer;
  background: rgb(var(--v-theme-surface-variant));
  display: flex;
  align-items: center;
  justify-content: center;
  box-shadow: 0 0 0 1px var(--mb-line);
}
.bar-tile-img {
  position: absolute;
  inset: 0;
}
.live-prog-title {
  flex: none;
}
.live-seek-wrap {
  position: relative;
  flex: 1;
  height: 6px;
  display: flex;
  align-items: center;
}
.live-seek-track {
  position: absolute;
  inset: 0;
  border-radius: 3px;
  background: var(--mb-line);
}
.live-seek-fill {
  position: absolute;
  left: 0;
  top: 0;
  bottom: 0;
  border-radius: 3px;
  background: rgb(var(--v-theme-error));
  transition: width 0.5s linear;
}

/* ---- 圆形仿唱片封面：与沉浸页 disc 同思路（旋转 + 中心浅色标签 + 中孔），48px 简化版 ---- */
.bar-disc {
  position: relative;
  flex: none;
  width: 48px;
  height: 48px;
  border-radius: 50%;
  overflow: hidden;
  cursor: pointer;
  box-shadow:
    0 4px 14px rgba(0, 0, 0, 0.4),
    0 0 0 1px var(--mb-line);
  animation: bar-disc-spin 18s linear infinite;
  animation-play-state: running;
  will-change: transform;
}
.bar-disc--paused {
  animation-play-state: paused;
}
@keyframes bar-disc-spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}
.bar-disc-img {
  position: absolute;
  inset: 0;
  border-radius: 50%;
}
.bar-disc-label {
  position: absolute;
  left: 50%;
  top: 50%;
  width: 20%;
  height: 20%;
  transform: translate(-50%, -50%);
  border-radius: 50%;
  background: rgba(238, 240, 244, 0.88);
  display: flex;
  align-items: center;
  justify-content: center;
}
.bar-disc-hole {
  width: 26%;
  height: 26%;
  border-radius: 50%;
  background: rgb(var(--v-theme-surface));
}

/* ---- 音量按钮上的离线小红点 ---- */
.mb-vol-wrap {
  position: relative;
  display: inline-flex;
}
.mb-offline-dot {
  position: absolute;
  top: 4px;
  right: 2px;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: rgb(var(--v-theme-warning));
  pointer-events: none;
}
.mb-bar-center {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
/* 上：左（内容专属） | 中（统一 prev/play/next） | 右（内容专属）
   三列网格保证播放键永远真正居中，不随两侧按钮数量漂移。 */
.mb-transport {
  display: grid;
  grid-template-columns: 1fr auto 1fr;
  align-items: center;
  gap: 8px;
  min-height: 40px;
}
.mb-transport-side {
  display: flex;
  align-items: center;
  gap: 2px;
  min-width: 0;
}
.mb-transport-side--left {
  justify-content: flex-end;
}
.mb-transport-side--right {
  justify-content: flex-start;
}
.mb-transport-main {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 2px;
}
.mb-bar-progress {
  display: flex;
  align-items: center;
  gap: 8px;
}
.mb-progress-time {
  flex: none;
  min-width: 3.2em;
  text-align: right;
}
.mb-progress-time--right {
  text-align: left;
}
/* 可播区段 overlay：与 v-slider 轨道几何对齐（轨道两端各让出半个 11px thumb） */
.mb-seek-wrap {
  position: relative;
  flex: 1;
  display: flex;
  min-width: 0;
}
.mb-seek {
  flex: 1;
  margin-top: 0;
}
.mb-seek-band,
.mb-seek-dim {
  position: absolute;
  top: 50%;
  transform: translateY(-50%);
  pointer-events: none;
}
.mb-seek-band {
  height: 7px;
  border-radius: 4px;
  background: rgb(var(--v-theme-accent));
  opacity: 0.55;
}
.mb-seek-dim {
  height: 3px;
  border-radius: 2px;
  background: rgba(0, 0, 0, 0.4);
}
.mb-bar-right {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  flex-wrap: nowrap;
}
@media (max-width: 960px) {
  .mb-bar-inner {
    grid-template-columns: 1fr;
    gap: 6px;
    padding: 8px 12px;
  }
  .mb-bar-right {
    display: none;
  }
}

/* ---- 媒体序列抽屉：外壳自己撑满，内部内容区滚动 ---- */
.mb-drawer-seq {
  height: 100%;
}
</style>
