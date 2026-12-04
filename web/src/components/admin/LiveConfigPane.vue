<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { adminPutConfig } from '../../api/client'
import type { AdminConfigReply, AdminPutReply } from '../../api/client'
import type { AppConfig } from '../../api/types'
import { player } from '../../stores/player'

type LiveSubscription = NonNullable<NonNullable<AppConfig['live']>['subscriptions']>[number]
type LiveCfg = NonNullable<AppConfig['live']>

const props = defineProps<{ cfg: AdminConfigReply | null; loading: boolean }>()
const emit = defineEmits<{ saved: [reply: AdminPutReply] }>()

const form = ref<LiveCfg>({ subscriptions: [], refresh_minutes: 360, auto_line_switch: true, probe_seconds: 20, display: 'channel' })
const liveSubs = computed<LiveSubscription[]>(() => form.value.subscriptions || [])
const saving = ref(false)
const savedNote = ref('')
// 注意：不要把这个 URL 写成模板里的静态属性值（如 placeholder="https://…"）。
// vue-tsc 解析含「://」的静态属性值时会丢掉 v-for 作用域，从而报一堆假错误。
const m3uHint = 'https://example.com/xxx/interface.m3u'

watch(
  () => props.cfg,
  (c) => {
    const live = (c?.config.live || {}) as LiveCfg
    form.value = {
      subscriptions: (live.subscriptions || []).map((x) => ({ ...x })),
      refresh_minutes: live.refresh_minutes ?? 360,
      // 老配置没这两个键：与服务端 Normalize 的语义对齐（缺省 = 开 / 20 秒）
      auto_line_switch: live.auto_line_switch ?? true,
      probe_seconds: live.probe_seconds && live.probe_seconds > 0 ? live.probe_seconds : 20,
      // 缺省 = 频道优先；这个值现在存在服务端，WebUI 与 HA 共用
      display: live.display === 'program' ? 'program' : 'channel',
    }
  },
  { immediate: true },
)

function addSub() {
  if (!form.value.subscriptions) form.value.subscriptions = []
  form.value.subscriptions.push({ name: '', url: '' })
}
function removeSub(idx: number) {
  form.value.subscriptions?.splice(idx, 1)
}
function setName(idx: number, v: string) {
  const it = liveSubs.value[idx]
  if (it) it.name = v
}
function setUrl(idx: number, v: string) {
  const it = liveSubs.value[idx]
  if (it) it.url = v
}
function onDisplay(v: unknown) {
  if (v === 'channel' || v === 'program') form.value.display = v
}
async function refreshNow() {
  await player.actions.refreshLive()
}
async function save() {
  saving.value = true
  savedNote.value = ''
  try {
    const list = (form.value.subscriptions || []).filter((x) => x.url.trim())
    const res = await adminPutConfig({
      live: {
        subscriptions: list.map((x) => ({ name: x.name.trim() || '订阅', url: x.url.trim() })),
        refresh_minutes: form.value.refresh_minutes,
        auto_line_switch: form.value.auto_line_switch ?? true,
        probe_seconds: form.value.probe_seconds ?? 20,
        display: form.value.display === 'program' ? 'program' : 'channel',
      },
    })
    emit('saved', res)
    savedNote.value = res.unchanged
      ? '订阅没有改动。'
      : res.live_reloaded
        ? '已保存并热生效（电视直播不需要重启）。'
        : res.requires_restart
          ? '已保存，需要重启后生效。'
          : '已保存。'
    if (res.live_reloaded) void player.actions.loadLive()
  } catch (e) {
    player.error = (e as Error).message
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  if (!player.liveGroups.length && !player.liveLoading) void player.actions.loadLive()
})
</script>

<template>
  <div class="live-pane">
    <v-alert type="info" variant="tonal" density="compact" class="mb-4">
      电视直播用 m3u 订阅接入。设备直连订阅里的播放地址（需音箱可达该来源）；台标与节目单（EPG）由服务端拉取。同一频道的多条线路会自动合并。
    </v-alert>

    <div v-if="player.liveMeta" class="mb-4">
      <div class="text-subtitle-2 mb-1">当前订阅状态</div>
      <div class="live-stat">
        <span>{{ player.liveMeta.groups }} 个分组</span>
        <span>{{ player.liveMeta.channels }} 个频道</span>
        <span :class="player.liveMeta.epg_ok ? 'text-success' : 'text-warning'">
          节目单 {{ player.liveMeta.epg_ok ? '正常' : '缺失' }}
        </span>
        <span v-if="player.liveMeta.at" class="mb-dim">上次刷新 {{ new Date(player.liveMeta.at * 1000).toLocaleString() }}</span>
      </div>
      <div v-if="player.liveMeta.err" class="text-caption text-warning mt-1">{{ player.liveMeta.err }}</div>
    </div>

    <div class="d-flex align-center mb-2">
      <div class="text-subtitle-2">订阅列表</div>
      <v-spacer />
      <v-btn size="small" variant="text" prepend-icon="$plus" @click="addSub">添加订阅</v-btn>
    </div>
    <div v-if="!liveSubs.length" class="text-caption mb-dim mb-3">还没有订阅，点「添加订阅」填入 m3u 地址。</div>
    <div v-for="(row, idx) in liveSubs" :key="idx" class="sub-row">
      <v-text-field
        :model-value="row.name"
        label="来源名称"
        density="compact"
        variant="outlined"
        hide-details
        style="max-width: 200px"
        @update:model-value="(v: string) => setName(idx, v)"
      />
      <v-text-field
        :model-value="row.url"
        label="m3u 订阅地址（http/https）"
        density="compact"
        variant="outlined"
        hide-details
        class="flex-grow-1"
        :placeholder="m3uHint"
        @update:model-value="(v: string) => setUrl(idx, v)"
      />
      <v-btn icon="$remove" size="small" variant="text" color="error" title="删除此订阅" @click="removeSub(idx)" />
    </div>

    <v-text-field
      v-model.number="form.refresh_minutes"
      type="number"
      label="自动刷新间隔（分钟，-1 = 只手动刷新）"
      density="compact"
      variant="outlined"
      hide-details
      style="max-width: 360px"
      class="mt-4"
    />

    <div class="mt-5">
      <div class="text-subtitle-2 mb-1">线路故障自动换线</div>
      <div class="d-flex align-center ga-6 flex-wrap">
        <v-switch
          v-model="form.auto_line_switch"
          color="primary"
          density="compact"
          hide-details
          :label="form.auto_line_switch ? '探测到线路故障时自动切换（连续两次判坏才切）' : '只探测与记录故障，不自动换线'"
        />
        <v-text-field
          v-model.number="form.probe_seconds"
          type="number"
          label="源探测间隔（秒，默认 20，上限 600）"
          density="compact"
          variant="outlined"
          hide-details
          style="max-width: 280px"
        />
      </div>
      <div class="text-caption mb-dim mt-1">
        服务端每间隔对当前线路源站做一次健康探测；换线只由探测结果驱动（设备状态既慢又不可信）。
        全部线路都失败时按 30s → 1min → 2min → 5min 退避，避免与上游限流互相加码。热生效，不需要重启。
      </div>
    </div>

    <div class="mt-5">
      <div class="text-subtitle-2 mb-1">播放器里频道信息怎么显示</div>
      <v-btn-toggle :model-value="form.display" mandatory density="comfortable" color="primary" divided @update:model-value="onDisplay">
        <v-btn value="channel" size="small">频道优先</v-btn>
        <v-btn value="program" size="small">节目优先</v-btn>
      </v-btn-toggle>
      <div class="text-caption mb-dim mt-2">
        服务端持久设置（随下方「保存订阅」写入，立即生效）；WebUI 与 Home Assistant 共用同一口径。
        <template v-if="form.display !== 'program'">当前：频道优先 —— 标题显示频道名，副标题显示分组。</template>
        <template v-else>当前：节目优先 —— 标题显示正在播出的节目，副标题显示频道名；没有节目单时自动回退到频道口径。</template>
      </div>
    </div>

    <div class="d-flex align-center ga-3 mt-5">
      <v-btn color="primary" variant="flat" prepend-icon="$save" :loading="saving" @click="save">保存订阅</v-btn>
      <v-btn variant="tonal" prepend-icon="$refresh" :loading="player.liveLoading" @click="refreshNow">立即拉取</v-btn>
      <span v-if="savedNote" class="text-caption text-success">{{ savedNote }}</span>
    </div>
  </div>
</template>

<style scoped>
.live-pane {
  max-width: 900px;
}
.live-stat {
  display: flex;
  gap: 16px;
  flex-wrap: wrap;
  font-size: 13px;
}
.sub-row {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 10px;
}
.text-success {
  color: rgb(var(--v-theme-success));
}
.text-warning {
  color: rgb(var(--v-theme-warning));
}
</style>
