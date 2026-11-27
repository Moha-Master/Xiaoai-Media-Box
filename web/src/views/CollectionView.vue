<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import * as api from '../api/client'
import type { Track } from '../api/types'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'
import { fmtMs } from '../utils/format'

/**
 * 歌单 / 专辑 / 榜单的完整浏览页。
 *
 * 入口只带少量展示信息（kind/id/title/cover/sub/from/q），曲目由后端现拉：
 * - playlist / toplist → GET /api/playlist/{id}
 * - album             → GET /api/album/{id}
 * 播放仍然只传 playlist_id / album_id 给 /api/play，不在前端拼曲目。
 */
const { routeQuery, go } = useHashRoute()

const kind = computed<'playlist' | 'album' | 'toplist'>(() => {
  const k = routeQuery.value.get('kind') || 'playlist'
  return k === 'album' || k === 'toplist' ? k : 'playlist'
})
const id = computed(() => routeQuery.value.get('id') || '')
const title = computed(() => routeQuery.value.get('title') || '曲目列表')
const cover = computed(() => routeQuery.value.get('cover') || '')
const sub = computed(() => routeQuery.value.get('sub') || '')
const from = computed(() => routeQuery.value.get('from') || 'music')
const fromQ = computed(() => routeQuery.value.get('q') || '')

const kindLabel = computed(() => (kind.value === 'album' ? '专辑' : kind.value === 'toplist' ? '榜单' : '歌单'))

const loading = ref(false)
const err = ref('')
const tracks = ref<Track[]>([])

let loadSeq = 0
async function load() {
  if (!id.value) {
    err.value = '缺少歌单/专辑 id'
    tracks.value = []
    return
  }
  const seq = ++loadSeq
  loading.value = true
  err.value = ''
  tracks.value = []
  try {
    const r =
      kind.value === 'album' ? await api.getAlbum(id.value) : await api.getPlaylist(id.value)
    if (seq !== loadSeq) return
    tracks.value = (r.tracks || []).filter((t) => !!t?.id)
  } catch (e) {
    if (seq === loadSeq) err.value = (e as Error).message
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

watch([id, kind], () => void load(), { immediate: true })

function back() {
  // 回到来时的页面：搜索页要连同搜索词一起还原
  if (from.value === 'search' && fromQ.value) go('search', { q: fromQ.value })
  else go('music')
}

const source = computed(() => (kind.value === 'album' ? { album_id: id.value } : { playlist_id: id.value }))

function playAll() {
  if (tracks.value.length) player.actions.playSource(source.value)
}
function enqueueAll() {
  if (tracks.value.length) player.actions.enqueueSource(source.value)
}

const isCurrent = (t: Track) => player.current?.id === t.id

function playTrack(t: Track) {
  player.actions.playSource({ song_ids: [t.id] })
}
function enqueueTrack(t: Track) {
  player.actions.enqueueSource({ song_ids: [t.id] })
}
function playNext(t: Track) {
  player.actions.enqueueSource({ song_ids: [t.id] }, true)
}

/** 榜单卡片的播放量在入口里只带了一个数，拿来当副标题（没有就留空） */
const subText = computed(() => {
  if (sub.value) return sub.value
  return ''
})
</script>

<template>
  <div class="col-page">
    <div class="col-top">
      <v-btn icon="$back" variant="text" size="small" title="返回" @click="back" />
      <span class="text-caption mb-dim">返回</span>
    </div>

    <header class="col-hero">
      <div class="col-cover-wrap">
        <v-img v-if="cover" :src="cover" cover class="col-cover" />
        <div v-else class="col-cover col-cover--empty">
          <v-icon :icon="kind === 'album' ? '$album' : '$playlist'" size="42" class="mb-dim" />
        </div>
      </div>

      <div class="col-info">
        <div class="col-kind">{{ kindLabel }}</div>
        <h1 class="col-title">{{ title }}</h1>
        <div v-if="subText" class="col-sub">{{ subText }}</div>
        <div class="col-meta">
          <span v-if="loading">加载曲目…</span>
          <span v-else>{{ tracks.length }} 首</span>
        </div>
        <div class="col-actions">
          <v-btn
            color="primary"
            variant="flat"
            rounded="pill"
            prepend-icon="$play"
            :disabled="!tracks.length"
            @click="playAll"
          >
            播放全部
          </v-btn>
          <v-btn
            variant="tonal"
            rounded="pill"
            prepend-icon="$plus"
            :disabled="!tracks.length"
            title="整单加到队尾"
            @click="enqueueAll"
          >
            入队
          </v-btn>
        </div>
      </div>
    </header>

    <v-progress-linear v-if="loading" indeterminate height="2" color="primary" class="mb-2" />
    <v-alert v-if="err" type="error" variant="tonal" density="compact" class="mb-2">{{ err }}</v-alert>

    <div v-if="tracks.length" class="col-list">
      <div class="col-row col-row--head" :class="{ 'col-row--album': kind === 'album' }">
        <span class="col-idx">#</span>
        <span>歌曲</span>
        <span v-if="kind !== 'album'" class="col-album">专辑</span>
        <span class="col-dur">时长</span>
        <span class="col-act"></span>
      </div>

      <div
        v-for="(t, i) in tracks"
        :key="`${t.id}-${i}`"
        class="col-row"
        :class="{ 'col-row--on': isCurrent(t), 'col-row--album': kind === 'album' }"
        @click="playTrack(t)"
      >
        <span class="col-idx mb-mono">
          <v-icon v-if="isCurrent(t) && player.playing" icon="$pause" size="15" color="accent" />
          <v-icon v-else-if="isCurrent(t)" icon="$play" size="15" color="accent" />
          <span v-else class="col-num">{{ i + 1 }}</span>
          <v-icon class="col-idx-play" icon="$play" size="15" color="primary" />
        </span>

        <div class="col-song">
          <div class="col-name">
            <span class="text-truncate">{{ t.name }}</span>
            <v-chip
              v-if="(t.trial_end_ms || 0) > 0 && (t.trial_end_ms || 0) < t.duration_ms"
              size="x-small"
              variant="tonal"
              color="warning"
              class="ml-1 mb-trial-chip"
              :title="`VIP 试听片段：${fmtMs(t.trial_start_ms || 0)}–${fmtMs(t.trial_end_ms || 0)}（原曲 ${fmtMs(t.duration_ms)}）`"
            >
              试听
            </v-chip>
          </div>
          <div class="col-artists text-truncate">{{ t.artists || '未知歌手' }}</div>
        </div>

        <span v-if="kind !== 'album'" class="col-album text-truncate">{{ t.album || '—' }}</span>
        <span class="col-dur mb-mono">{{ fmtMs(t.duration_ms) }}</span>

        <div class="col-act">
          <v-btn icon="$play" size="x-small" variant="text" title="立即播放" @click.stop="playTrack(t)" />
          <v-btn icon="$plus" size="x-small" variant="text" title="加到队尾" @click.stop="enqueueTrack(t)" />
          <v-btn icon="$playlist" size="x-small" variant="text" title="下一首播放" @click.stop="playNext(t)" />
        </div>
      </div>
    </div>

    <div v-else-if="!loading && !err" class="col-empty">
      <v-icon icon="$musicNote" size="40" class="mb-dim" />
      <div class="mt-3">{{ kind === 'album' ? '这张专辑没有可播放的曲目' : '这个歌单没有可播放的曲目' }}</div>
    </div>
  </div>
</template>

<style scoped>
.col-page {
  padding: 8px 16px 32px;
  max-width: 1200px;
  margin: 0 auto;
}

.col-top {
  display: flex;
  align-items: center;
  gap: 4px;
  margin-bottom: 2px;
}

/* ---- 头部：封面 + 信息 + 操作 ---- */
.col-hero {
  display: flex;
  gap: 22px;
  align-items: flex-end;
  padding: 18px 20px;
  border-radius: 18px;
  background:
    radial-gradient(120% 160% at 0% 0%, rgba(78, 161, 255, 0.22) 0%, rgba(78, 161, 255, 0) 60%),
    rgb(var(--v-theme-surface));
  margin-bottom: 18px;
}
.col-cover-wrap {
  flex: none;
  width: 176px;
  height: 176px;
}
.col-cover {
  width: 176px;
  height: 176px;
  border-radius: 14px;
  background: rgb(var(--v-theme-surface-variant));
  box-shadow: 0 12px 32px rgba(0, 0, 0, 0.38);
}
.col-cover--empty {
  display: flex;
  align-items: center;
  justify-content: center;
}
.col-info {
  min-width: 0;
  flex: 1;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.col-kind {
  font-size: 11px;
  letter-spacing: 0.14em;
  opacity: 0.6;
}
.col-title {
  margin: 0;
  font-size: 28px;
  line-height: 1.25;
  font-weight: 700;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.col-sub {
  font-size: 13px;
  opacity: 0.72;
}
.col-meta {
  font-size: 12px;
  opacity: 0.55;
}
.col-actions {
  display: flex;
  gap: 10px;
  margin-top: 10px;
  flex-wrap: wrap;
}

/* ---- 曲目列表 ---- */
.col-list {
  background: rgb(var(--v-theme-surface));
  border-radius: 14px;
  /* 用 clip 而不是 hidden：hidden 会让这层变成滚动容器，粘性表头就失效了 */
  overflow: clip;
}
.col-row {
  display: grid;
  grid-template-columns: 40px minmax(0, 2.4fr) minmax(0, 1.4fr) 64px 104px;
  align-items: center;
  gap: 12px;
  padding: 8px 14px;
  border-bottom: 1px solid var(--mb-line-weak);
  cursor: pointer;
  transition: background-color 0.12s ease;
}
.col-row:last-child {
  border-bottom: 0;
}
/* 专辑页不显示「专辑」列（每首都是这张），把宽度让给歌曲/时长 */
.col-row--album {
  grid-template-columns: 40px minmax(0, 2.4fr) 64px 104px;
}
.col-row:not(.col-row--head):hover {
  background: var(--mb-hover);
}
.col-row--head {
  position: sticky;
  top: 0;
  z-index: 1;
  font-size: 12px;
  opacity: 0.55;
  cursor: default;
  background: rgb(var(--v-theme-surface));
  border-bottom-color: var(--mb-line-weak);
}
.col-row--on {
  background: rgba(78, 161, 255, 0.1);
  box-shadow: inset 3px 0 0 rgb(var(--v-theme-accent));
}
.col-idx {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: flex-end;
  font-size: 12px;
  opacity: 0.7;
}
/* 悬停时把序号换成播放图标（主流音乐 App 的做法） */
.col-idx-play {
  display: none;
  position: absolute;
  right: 0;
}
.col-row:not(.col-row--head):hover .col-num {
  visibility: hidden;
}
.col-row:not(.col-row--head):hover .col-idx-play {
  display: inline-flex;
}
/* 当前行本身已经显示播放/暂停图标，别再叠一个 */
.col-row--on .col-idx-play {
  display: none !important;
}
.col-song {
  min-width: 0;
}
.col-name {
  display: flex;
  align-items: center;
  min-width: 0;
  font-size: 14px;
  font-weight: 500;
}
.col-artists {
  font-size: 12px;
  opacity: 0.6;
  margin-top: 1px;
}
.col-album {
  font-size: 12px;
  opacity: 0.6;
}
.col-dur {
  font-size: 12px;
  opacity: 0.6;
  text-align: right;
}
.col-act {
  display: flex;
  justify-content: flex-end;
  gap: 2px;
  opacity: 0;
  transition: opacity 0.12s ease;
}
.col-row:hover .col-act,
.col-row--on .col-act,
.col-row:focus-within .col-act {
  opacity: 1;
}
.mb-trial-chip {
  --v-chip-height: 16px;
  font-size: 10px;
  flex: none;
}
.col-row--on .col-name {
  color: rgb(var(--v-theme-accent));
}
.col-empty {
  padding: 64px 0 48px;
  text-align: center;
  opacity: 0.8;
}

/* ---- 窄屏：隐藏专辑列，按钮常驻 ---- */
@media (max-width: 860px) {
  .col-row {
    grid-template-columns: 32px minmax(0, 1fr) 56px 92px;
    gap: 10px;
    padding: 8px 10px;
  }
  .col-album {
    display: none;
  }
}
@media (hover: none) {
  .col-act {
    opacity: 1;
  }
}
@media (max-width: 640px) {
  .col-page {
    padding: 6px 10px 28px;
  }
  .col-hero {
    gap: 14px;
    padding: 14px;
    align-items: center;
  }
  .col-cover-wrap,
  .col-cover {
    width: 104px;
    height: 104px;
  }
  .col-title {
    font-size: 20px;
    -webkit-line-clamp: 2;
  }
  .col-actions {
    margin-top: 8px;
  }
  .col-row {
    grid-template-columns: 26px minmax(0, 1fr) 48px 88px;
    gap: 8px;
    padding: 8px;
  }
  .col-dur {
    font-size: 11px;
  }
}
</style>
