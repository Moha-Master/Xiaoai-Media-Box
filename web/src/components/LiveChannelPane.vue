<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import type { LiveChannel } from '../api/types'
import MediaSequencePane from './MediaSequencePane.vue'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'

/**
 * 电视直播模块：自己决定媒体序列的标题栏内容（所有频道 + 数量），
 * 并把订阅分类交给外壳做 tab。每个列表项展示全局序号（跨分组连续编号）、
 * 台标、频道 / 节目信息与起播按钮；打开抽屉或切换分类时自动定位到当前频道。
 */
const props = defineProps<{ open?: boolean }>()
const emit = defineEmits<{ close: [] }>()

const { go } = useHashRoute()

function openNow() {
  emit('close')
  go('now')
}

const rootEl = ref<HTMLElement | null>(null)
const playingKey = computed(() => player.live?.key || '')
const group = ref('')
const tabs = computed(() => player.liveGroups.map((g) => ({ key: g.name, label: g.name })))

interface Row {
  ch: LiveChannel
  /** 全局序号：按订阅顺序摊平后的连续编号，切换分类不重新计数 */
  no: number
  /** 所属分类（订阅分组名） */
  group: string
}

const allRows = computed<Row[]>(() => {
  let n = 0
  return player.liveGroups.flatMap((g) =>
    g.channels.map((ch) => ({ ch, no: ++n, group: g.name })),
  )
})

const liveChannelCount = computed(() => allRows.value.length)

const rows = computed<Row[]>(() => {
  if (!group.value) return allRows.value
  const inGroup = player.liveGroups.find((g) => g.name === group.value)
  // 订阅刚刷新、原分类不存在时退回全部，避免内容区空白
  if (!inGroup) return allRows.value
  return allRows.value.filter((r) => r.group === group.value)
})

/** 当前播放频道所在分类：打开抽屉 / 频道变化时把 tab 切过去。 */
function currentGroup(): string {
  const key = playingKey.value
  if (!key) return ''
  return player.liveGroups.find((g) => g.channels.some((c) => c.key === key))?.name || ''
}

watch(
  [() => props.open, () => player.liveGroups, () => playingKey.value],
  () => {
    if (!props.open) return
    group.value = currentGroup() || tabs.value[0]?.key || ''
  },
  { immediate: true },
)

// 频道列表按需加载：没进过 LiveView 也能直接从播放条打开；切换音箱后重拉。
watch(
  () => props.open,
  (open) => {
    if (open && !player.liveGroups.length && !player.liveLoading) void player.actions.loadLive()
  },
  { immediate: true },
)
watch(
  () => player.speakerId,
  () => {
    if (props.open) void player.actions.loadLive()
  },
)

/** 列表异步到达（首次加载 / 刷新订阅）时补一次定位；tab 切换由外层负责。 */
watch(
  [() => props.open, () => rows.value.length, () => group.value],
  async () => {
    if (!props.open) return
    await nextTick()
    rootEl.value?.querySelector('[data-current="1"]')?.scrollIntoView({ block: 'center' })
  },
)

// 抽屉开着时从音乐切到直播，组件是“带着 open=true 挂载”的（不会触发 open 变化）
onMounted(async () => {
  if (!props.open) return
  await nextTick()
  rootEl.value?.querySelector('[data-current="1"]')?.scrollIntoView({ block: 'center' })
})

async function play(ch: LiveChannel) {
  await player.actions.playLive(ch.key)
}

function nowTitle(ch: LiveChannel): string {
  return ch.program?.now?.title || ''
}

function nextLabel(ch: LiveChannel): string {
  const n = ch.program?.next
  if (!n) return ''
  const d = new Date(n.start_ms)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')} ${n.title}`
}
</script>

<template>
  <MediaSequencePane
    closable
    :open="open"
    :groups="tabs"
    v-model:group="group"
    @close="emit('close')"
  >
    <template #head>
      <v-icon icon="$tv" size="18" class="mb-dim" />
      <span class="text-body-large font-weight-medium">所有频道</span>
      <span class="text-caption mb-dim mb-mono">{{ liveChannelCount }} 个</span>
    </template>

    <div ref="rootEl" class="mb-ch-list">
    <div v-if="!player.liveGroups.length" class="mb-ch-empty">
      <template v-if="player.liveLoading">
        <v-progress-circular indeterminate size="26" width="2" color="primary" />
        <div class="mt-3 text-body-large">频道列表加载中…</div>
      </template>
      <template v-else>
        <v-icon icon="$tv" size="40" class="mb-dim" />
        <div class="mt-2">还没有可用的电视直播订阅</div>
        <div class="text-caption mb-dim mt-1">到「设置 → 电视直播」添加 m3u 订阅地址</div>
      </template>
    </div>

    <div v-else-if="!rows.length" class="mb-ch-empty">
      <v-icon icon="$tv" size="40" class="mb-dim" />
      <div class="mt-2">该分类下还没有频道</div>
    </div>

    <template v-else>
      <div
        v-for="r in rows"
        :key="r.ch.key"
        class="mb-ch"
        :class="{ 'mb-ch--current': r.ch.key === playingKey }"
        :data-current="r.ch.key === playingKey ? '1' : '0'"
        role="button"
        tabindex="0"
        @click="play(r.ch)"
        @keyup.enter="play(r.ch)"
      >
        <div class="mb-ch-no mb-mono">{{ r.no }}</div>

        <div class="mb-ch-logo">
          <v-img v-if="r.ch.logo" :src="r.ch.logo" cover class="mb-ch-logo-img" />
          <v-icon v-else icon="$tv" size="22" class="mb-dim" />
        </div>

        <div class="mb-ch-main min-w-0">
          <div class="mb-ch-name">
            <span class="text-truncate">{{ r.ch.name }}</span>
            <span v-if="r.ch.key === playingKey" class="mb-ch-dot" title="正在开播" />
            <v-chip
              v-if="r.ch.lines > 1"
              size="x-small"
              variant="tonal"
              class="ml-1"
              :title="`共 ${r.ch.lines} 条线路，默认第 1 条`"
            >
              {{ r.ch.lines }}线
            </v-chip>
          </div>
          <div class="mb-ch-sub mb-dim text-truncate">
            <template v-if="nowTitle(r.ch)">
              <span class="mb-ch-now-tag">正在播出</span>{{ nowTitle(r.ch) }}
            </template>
            <template v-else>{{ r.ch.sub }}</template>
          </div>
          <div v-if="nextLabel(r.ch)" class="mb-ch-next mb-dim text-truncate">
            下条 · {{ nextLabel(r.ch) }}
          </div>
        </div>

        <v-btn
          icon="$play"
          size="small"
          variant="text"
          :color="r.ch.key === playingKey ? 'accent' : 'primary'"
          title="开播该频道"
          @click.stop="play(r.ch)"
        />
      </div>
    </template>
    </div>

    <template #footer>
      <v-btn block variant="tonal" color="primary" prepend-icon="$disc" @click="openNow">
        打开直播页
      </v-btn>
    </template>
  </MediaSequencePane>
</template>

<style scoped>
.mb-ch-list {
  padding-bottom: 12px;
}
.mb-ch-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  text-align: center;
  opacity: 0.75;
  padding: 48px 16px;
}
.mb-ch {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 14px;
  border-bottom: 1px solid var(--mb-line-weak);
  cursor: pointer;
  transition: background-color 0.12s ease;
}
.mb-ch:hover {
  background: var(--mb-hover);
}
.mb-ch--current {
  background: rgba(78, 161, 255, 0.1);
  box-shadow: inset 3px 0 0 rgb(var(--v-theme-accent));
}
.mb-ch-no {
  flex: none;
  width: 30px;
  text-align: right;
  font-size: 12px;
  opacity: 0.62;
}
.mb-ch-logo {
  flex: none;
  width: 44px;
  height: 34px;
  border-radius: 6px;
  background: var(--mb-tint);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}
.mb-ch-logo-img {
  width: 100%;
  height: 100%;
}
.mb-ch-main {
  flex: 1;
  min-width: 0;
}
.mb-ch-name {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 14px;
  font-weight: 600;
}
.mb-ch-dot {
  flex: none;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: rgb(var(--v-theme-error));
  box-shadow: 0 0 6px rgb(var(--v-theme-error));
}
.mb-ch-sub {
  margin-top: 2px;
  font-size: 12px;
}
.mb-ch-now-tag {
  margin-right: 6px;
  font-size: 11px;
  color: rgb(var(--v-theme-primary));
}
.mb-ch-next {
  margin-top: 1px;
  font-size: 11px;
}
</style>
