<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import MediaSequencePane from './MediaSequencePane.vue'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'
import { fmtMs } from '../utils/format'
import type { Track } from '../api/types'

// 音乐模块自己决定媒体序列的标题栏内容（标题 / 计数 / 徽标 / 功能按钮），
// 外壳只提供布局与滚动定位。
const props = defineProps<{ open?: boolean }>()
const emit = defineEmits<{ close: [] }>()

const { go } = useHashRoute()

function openNow() {
  emit('close')
  go('now')
}

const tracks = computed<Track[]>(() => player.queue?.tracks || [])
// 下标必须优先用 SSE 状态帧里的真值：/api/queue 是「按需拉的快照」，
// 只在队列形状（total）变化时才补拉，换曲不会刷新它——拿快照的 index 当
// 当前行会把高亮钉在上一首（最常见的场景：当前曲播完自动接下一首）。
const index = computed(() => player.state?.queue.index ?? player.queue?.index ?? 0)
const total = computed(() => player.queueTotal || tracks.value.length)

const dragFrom = ref(-1)
const dragOver = ref(-1)
const listEl = ref<HTMLElement | null>(null)

/** 把当前播放行滚进视野；列表还没数据时返回 false。 */
async function scrollToCurrent(
  block: ScrollLogicalPosition = 'center',
  behavior: ScrollBehavior = 'auto',
): Promise<boolean> {
  await nextTick()
  const el = listEl.value?.querySelector('[data-current="1"]') as HTMLElement | null
  if (!el) return false
  el.scrollIntoView({ block, behavior })
  return true
}

// 换曲后把当前行滚进视野（列表可能上千首，不然完全看不到在哪）
watch(
  () => index.value,
  () => {
    void scrollToCurrent('nearest')
  },
)

// 打开抽屉本身不会触发 index 变化，必须单独定位一次；
// 如果打开时曲目还在拉取，等列表到达后再补一次（每次打开只补一次）。
let centeredForOpen = false
watch(
  () => props.open,
  async (open) => {
    centeredForOpen = false
    if (open) centeredForOpen = await scrollToCurrent()
  },
)
// 抽屉开着时从直播切回音乐，组件是“带着 open=true 挂载”的，不会触发上面的 watch
onMounted(() => {
  if (props.open) void scrollToCurrent('nearest')
})
watch(
  () => tracks.value.length,
  async (n) => {
    if (props.open && !centeredForOpen && n) centeredForOpen = await scrollToCurrent()
  },
)

function onDrop(to: number) {
  if (dragFrom.value >= 0 && dragFrom.value !== to) player.actions.moveTo(dragFrom.value, to)
  resetDrag()
}

function resetDrag() {
  dragFrom.value = -1
  dragOver.value = -1
}

function nudge(i: number, delta: number) {
  const to = i + delta
  if (to < 0 || to >= total.value) return
  player.actions.moveTo(i, to)
}
</script>

<template>
  <MediaSequencePane closable :open="open" @close="emit('close')">
    <template #head>
      <v-icon icon="$queue" size="18" class="mb-dim" />
      <span class="text-body-large font-weight-medium">播放列表</span>
      <span class="text-caption mb-dim mb-mono">{{ total }} 首</span>
      <v-chip v-if="player.queue?.shuffle" size="x-small" variant="tonal" color="primary">随机</v-chip>
      <v-chip v-if="player.hotmode?.on" size="x-small" variant="tonal" color="error" prepend-icon="$heartPulse">
        心动模式
      </v-chip>
      <v-chip
        v-else-if="player.hotmode?.stop_reason"
        size="x-small"
        variant="tonal"
        color="secondary"
        prepend-icon="$heartPulse"
        :title="`心动已停止：${player.hotmode.stop_reason}`"
      >
        心动已停止
      </v-chip>
    </template>

    <template #actions>
      <v-btn size="small" variant="text" prepend-icon="$refresh" :loading="!player.queue" @click="player.loadQueue()">
        刷新
      </v-btn>
      <v-btn
        size="small"
        variant="text"
        color="error"
        prepend-icon="$remove"
        :disabled="!total"
        @click="player.actions.clear()"
      >
        清空
      </v-btn>
    </template>

    <div ref="listEl" class="mb-queue">
    <v-alert v-if="!total" type="info" variant="tonal" density="compact" class="ma-3">
      队列是空的。去「发现」里点歌单 / 每日推荐，或者用心动模式 ♾
    </v-alert>

    <div
      v-for="(t, i) in tracks"
      :key="`${t.id}-${i}`"
      class="mb-row"
      :class="{ 'mb-row--current': i === index, 'mb-row--over': dragOver === i, 'mb-dragging': dragFrom === i }"
      draggable="true"
      :data-current="i === index ? '1' : '0'"
      @dragstart="dragFrom = i"
      @dragover.prevent="dragOver = i"
      @dragleave="dragOver === i && (dragOver = -1)"
      @drop.prevent="onDrop(i)"
      @dragend="resetDrag"
      @dblclick="player.actions.jump(i)"
    >
      <div class="mb-row-idx mb-mono">
        <v-icon v-if="i === index && player.playing" size="16" color="accent" icon="$play" />
        <v-icon v-else-if="i === index" size="16" color="accent" icon="$pause" />
        <span v-else>{{ i + 1 }}</span>
      </div>

      <v-img :src="t.cover" cover class="mb-thumb" style="width: 34px; height: 34px" />

      <div class="mb-row-main min-w-0">
        <div class="text-body-medium text-truncate">
          {{ t.name }}
          <v-chip
            v-if="(t.trial_end_ms || 0) > 0 && (t.trial_end_ms || 0) < t.duration_ms"
            size="x-small"
            variant="tonal"
            color="warning"
            class="ml-1 mb-trial-chip"
            :title="`VIP 曲目：可播 ${fmtMs(t.trial_start_ms || 0)}–${fmtMs(t.trial_end_ms || 0)}（原曲 ${fmtMs(t.duration_ms)}）`"
          >
            VIP
          </v-chip>
        </div>
        <div class="text-caption mb-dim text-truncate">{{ t.artists }}<span v-if="t.album"> · {{ t.album }}</span></div>
      </div>

      <!-- 操作按钮浮在「信息」和「时长」之间：不占布局，信息能显示更长；
           悬停或键盘聚焦时浮现，带背景保证压在文字上也看得清 -->
      <div class="mb-row-actions">
        <v-btn icon="$play" size="x-small" variant="text" title="播放这一首" @click.stop="player.actions.jump(i)" />
        <v-btn icon="$up" size="x-small" variant="text" title="上移" :disabled="i === 0" @click.stop="nudge(i, -1)" />
        <v-btn
          icon="$down"
          size="x-small"
          variant="text"
          title="下移"
          :disabled="i >= total - 1"
          @click.stop="nudge(i, 1)"
        />
        <v-btn
          icon="$remove"
          size="x-small"
          variant="text"
          color="error"
          title="从队列删除"
          @click.stop="player.actions.removeAt(i)"
        />
      </div>

      <div class="mb-row-dur text-caption mb-dim mb-mono">{{ fmtMs(t.duration_ms) }}</div>
    </div>
    </div>

    <template #footer>
      <v-btn block variant="tonal" color="primary" prepend-icon="$disc" @click="openNow">
        打开播放页
      </v-btn>
    </template>
  </MediaSequencePane>
</template>

<style scoped>
.mb-thumb {
  flex: none;
  border-radius: 6px;
  background: rgb(var(--v-theme-surface-variant));
}

.mb-queue {
  padding-bottom: 12px;
}
.mb-row {
  position: relative;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 6px 14px;
  border-bottom: 1px solid var(--mb-line-weak);
  cursor: grab;
}
.mb-row:hover {
  background: var(--mb-hover);
}
.mb-row--current {
  background: rgba(78, 161, 255, 0.1);
  box-shadow: inset 3px 0 0 rgb(var(--v-theme-accent));
}
.mb-row--over {
  box-shadow: inset 0 2px 0 rgb(var(--v-theme-primary));
}
.mb-row-idx {
  width: 26px;
  text-align: right;
  font-size: 12px;
  opacity: 0.7;
  flex: none;
}
.mb-row-main {
  flex: 1;
  min-width: 0;
}
.mb-row-dur {
  flex: none;
  width: 48px;
  text-align: right;
}
/* VIP chip 压扁一点，别把行高撑起来 */
.mb-trial-chip {
  --v-chip-height: 16px;
  font-size: 10px;
}
.mb-row-actions {
  /* 浮层：不是 flex 子项，不挤占信息宽度；右侧对齐到时长列左缘 */
  position: absolute;
  top: 50%;
  right: calc(14px + 48px + 10px);
  transform: translateY(-50%);
  display: flex;
  gap: 2px;
  padding: 1px 3px;
  border-radius: 8px;
  /* 半透明：队列宽度有限，按钮会压住标题尾部，透出一点底色更好认位置 */
  background: rgba(var(--v-theme-surface), 0.82);
  box-shadow:
    0 2px 10px rgba(0, 0, 0, 0.35),
    0 0 0 1px var(--mb-line-weak);
  opacity: 0;
  pointer-events: none;
  transition: opacity 0.15s ease;
  z-index: 1;
}
.mb-row:hover .mb-row-actions,
.mb-row:focus-within .mb-row-actions {
  opacity: 1;
  pointer-events: auto;
}
/* 触屏没有 hover：按钮回到文档流（留在信息与时长之间），不浮在文字上 */
@media (hover: none) {
  .mb-row-actions {
    position: static;
    transform: none;
    padding: 0;
    background: transparent;
    box-shadow: none;
    opacity: 1;
    pointer-events: auto;
  }
}
@media (max-width: 720px) {
  .mb-row-dur {
    display: none;
  }
  .mb-row-actions {
    right: 10px;
  }
}
</style>
