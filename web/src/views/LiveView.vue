<script setup lang="ts">
import { computed, onMounted, watch } from 'vue'
import type { LiveChannel, LiveGroup } from '../api/types'
import { useHashRoute, routeQuery } from '../composables/useHashRoute'
import { player } from '../stores/player'

const { go } = useHashRoute()

// 两级：无 group 参数 = 分组卡片首页；有 group = 该分组频道列表（和网易云
// 「歌单卡片 → 曲目列表」完全同构，交互习惯平移过来即可）。
const activeGroup = computed(() => routeQuery.value.get('group') || '')
const group = computed<LiveGroup | null>(
  () => player.liveGroups.find((g) => g.name === activeGroup.value) || null,
)

const playingKey = computed(() => player.live?.key || '')

function openGroup(name: string) {
  go('live', { group: name })
}
function back() {
  go('live')
}

async function play(ch: LiveChannel) {
  const r = await player.actions.playLive(ch.key)
  if (r) go('now') // 起播成功直接进全屏直播页
}

// 卡片预览：取该组前 4 个频道的台标拼一格
function previewLogos(g: LiveGroup): string[] {
  return g.channels.map((c) => c.logo).filter(Boolean).slice(0, 4)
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

const loading = computed(() => player.liveLoading)

onMounted(() => {
  if (!player.liveGroups.length && !player.liveLoading) void player.actions.loadLive()
})
watch(
  () => player.speakerId,
  () => void player.actions.loadLive(),
)
</script>

<template>
  <div class="mb-live">
    <v-progress-linear v-if="loading" indeterminate height="2" color="primary" />

    <!-- 顶部工具条：来源状态 + 刷新 -->
    <div class="live-bar">
      <div class="text-caption mb-dim live-bar-meta">
        <template v-if="player.liveMeta?.channels">
          {{ player.liveMeta.groups }} 个分组 · {{ player.liveMeta.channels }} 个频道 · 节目单{{ player.liveMeta.epg_ok ? '正常' : '缺失' }}
        </template>
        <template v-else>还没有频道数据</template>
      </div>
      <v-spacer />
      <v-btn size="small" variant="text" prepend-icon="$refresh" :loading="loading" @click="player.actions.refreshLive()">
        刷新订阅
      </v-btn>
    </div>

    <div v-if="player.liveError" class="pa-3">
      <v-alert type="warning" variant="tonal" density="compact">{{ player.liveError }}</v-alert>
    </div>

    <!-- 第一级：分组卡片 -->
    <template v-if="!activeGroup">
      <div v-if="!player.liveGroups.length && !loading" class="live-empty">
        <v-icon icon="$tv" size="42" class="mb-dim" />
        <div class="mt-2">还没有可用的电视直播订阅</div>
        <div class="text-caption mb-dim mt-1">到「设置 → 电视直播」添加 m3u 订阅地址</div>
        <v-btn class="mt-4" variant="tonal" color="primary" prepend-icon="$settings" @click="go('settings', { tab: 'live' })">
          去添加订阅
        </v-btn>
      </div>
      <div v-else class="grp-grid">
        <div v-for="g in player.liveGroups" :key="g.name" class="grp-card" @click="openGroup(g.name)">
          <div class="grp-cover">
            <template v-if="previewLogos(g).length">
              <img v-for="(l, i) in previewLogos(g)" :key="i" :src="l" class="grp-logo" loading="lazy" />
            </template>
            <v-icon v-else icon="$tv" size="40" class="mb-dim" />
          </div>
          <div class="grp-name">{{ g.name }}</div>
          <div class="grp-meta mb-dim">{{ g.channels.length }} 个频道</div>
        </div>
      </div>
    </template>

    <!-- 第二级：频道列表 -->
    <template v-else>
      <div class="live-detail-head">
        <v-btn icon="$back" variant="text" title="返回分组" @click="back" />
        <div class="min-width-0">
          <div class="text-h6 text-truncate">{{ activeGroup }}</div>
          <div class="text-caption mb-dim">{{ group?.channels.length || 0 }} 个频道</div>
        </div>
      </div>
      <div v-if="!group" class="live-empty">
        <div>这个分组不存在（订阅可能刚刷新过）</div>
        <v-btn class="mt-3" variant="text" prepend-icon="$back" @click="back">返回分组</v-btn>
      </div>
      <div v-else class="ch-list">
        <div
          v-for="ch in group.channels"
          :key="ch.key"
          class="ch-row"
          :class="{ 'ch-row--on': ch.key === playingKey }"
          @click="play(ch)"
        >
          <div class="ch-logo">
            <v-img v-if="ch.logo" :src="ch.logo" cover class="ch-logo-img" />
            <v-icon v-else icon="$tv" size="22" class="mb-dim" />
          </div>
          <div class="ch-info">
            <div class="ch-name">
              <span class="text-truncate">{{ ch.name }}</span>
              <span v-if="ch.key === playingKey" class="ch-live-dot" title="正在播放" />
            </div>
            <div class="ch-now mb-dim text-truncate">
              <template v-if="nowTitle(ch)">
                <span class="ch-now-tag">正在播出</span>{{ nowTitle(ch) }}
              </template>
              <template v-else>{{ ch.sub }}</template>
            </div>
            <div v-if="nextLabel(ch)" class="ch-next mb-dim text-truncate">下条 · {{ nextLabel(ch) }}</div>
          </div>
          <div class="ch-actions">
            <v-chip v-if="ch.lines > 1" size="x-small" variant="tonal" class="mr-1" :title="`共 ${ch.lines} 条线路，默认第 1 条`">
              {{ ch.lines }}线
            </v-chip>
            <v-btn icon="$play" size="small" variant="text" color="primary" title="播放该频道" @click.stop="play(ch)" />
          </div>
        </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.mb-live {
  padding: 14px 16px 32px;
  max-width: 1500px;
  margin: 0 auto;
}
.live-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 2px 2px 12px;
}
.live-bar-meta {
  padding-top: 4px;
}
.live-empty {
  text-align: center;
  padding: 48px 16px;
  color: inherit;
}

/* ---- 分组卡片 ---- */
.grp-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
  gap: 16px 14px;
}
.grp-card {
  cursor: pointer;
  border-radius: 12px;
  transition: transform 0.12s ease;
}
.grp-card:hover {
  transform: translateY(-2px);
}
.grp-cover {
  aspect-ratio: 1.4;
  border-radius: 12px;
  background: var(--mb-tint);
  border: 1px solid var(--mb-line-weak);
  display: grid;
  grid-template-columns: 1fr 1fr;
  grid-auto-rows: 1fr;
  gap: 6px;
  padding: 12px;
  place-items: center;
  overflow: hidden;
}
.grp-logo {
  width: 78%;
  height: 78%;
  object-fit: contain;
  filter: drop-shadow(0 1px 2px rgba(0, 0, 0, 0.3));
}
.grp-name {
  margin-top: 8px;
  font-weight: 600;
  font-size: 15px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.grp-meta {
  font-size: 12px;
}

/* ---- 频道列表 ---- */
.live-detail-head {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-bottom: 8px;
}
.min-width-0 {
  min-width: 0;
}
.ch-list {
  display: flex;
  flex-direction: column;
}
.ch-row {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 10px;
  border-radius: 12px;
  cursor: pointer;
  transition: background-color 0.12s ease;
}
.ch-row:hover {
  background: var(--mb-hover);
}
.ch-row--on {
  background: var(--mb-tint);
}
.ch-logo {
  width: 52px;
  height: 40px;
  flex: none;
  border-radius: 8px;
  background: var(--mb-tint);
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}
.ch-logo-img {
  width: 100%;
  height: 100%;
}
.ch-info {
  flex: 1;
  min-width: 0;
}
.ch-name {
  display: flex;
  align-items: center;
  gap: 6px;
  font-weight: 600;
  font-size: 15px;
}
.ch-live-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: rgb(var(--v-theme-error));
  flex: none;
  box-shadow: 0 0 6px rgb(var(--v-theme-error));
}
.ch-now {
  font-size: 13px;
  margin-top: 2px;
}
.ch-now-tag {
  color: rgb(var(--v-theme-primary));
  margin-right: 6px;
  font-size: 11px;
}
.ch-next {
  font-size: 12px;
  margin-top: 1px;
}
.ch-actions {
  display: flex;
  align-items: center;
  flex: none;
}
@media (max-width: 640px) {
  .mb-live {
    padding: 10px 10px 24px;
  }
  .grp-grid {
    gap: 12px 10px;
  }
}
</style>
