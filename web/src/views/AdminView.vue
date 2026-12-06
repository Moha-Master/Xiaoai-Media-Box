<script setup lang="ts">
import { ref, watch } from 'vue'
import * as api from '../api/client'
import type { AdminConfigReply, AdminPutReply } from '../api/client'
import AdminAuthPane from '../components/admin/AdminAuthPane.vue'
import AdminConfigPane from '../components/admin/AdminConfigPane.vue'
import AdminStatusPane from '../components/admin/AdminStatusPane.vue'
import LiveConfigPane from '../components/admin/LiveConfigPane.vue'
import { useHashRoute } from '../composables/useHashRoute'
import { player } from '../stores/player'

const { routeQuery } = useHashRoute()
// 设置页分栏：基本 / 音箱 / 网易云 / 电视直播 / 状态与调试。
// 兼容旧链接：config→basic、auth→netease（首页「我的歌单」未登录引导用的就是 auth）。
const TABS = ['basic', 'speakers', 'netease', 'live', 'status'] as const
type AdminTab = (typeof TABS)[number]
const activeTab = ref<AdminTab>('basic')

function normalizeTab(t: string | null): AdminTab | null {
  if (!t) return null
  if (t === 'config') return 'basic'
  if (t === 'auth') return 'netease'
  if (t === 'xiaomi') return 'speakers'
  return (TABS as readonly string[]).includes(t) ? (t as AdminTab) : null
}

watch(
  () => routeQuery.value.get('tab'),
  (t) => {
    const tab = normalizeTab(t)
    if (tab) activeTab.value = tab
  },
  { immediate: true },
)

const loading = ref(true)
const cfg = ref<AdminConfigReply | null>(null)
const confirmRestart = ref(false)
const restartSuccessNote = ref('')
// 保存配置时后端回传的「缺 SSH 凭据」音箱名：重启会直接失败，必须在对话框里提醒
const missingCreds = ref<string[]>([])

async function load() {
  loading.value = true
  try {
    cfg.value = await api.adminGetConfig()
  } catch (e) {
    player.error = (e as Error).message
  } finally {
    loading.value = false
  }
}

async function doRestart() {
  confirmRestart.value = false
  try {
    await api.adminRestart()
    restartSuccessNote.value = '已触发原地自重启（PID 保持不变），各音箱状态已先行落盘。'
    setTimeout(() => {
      load()
      restartSuccessNote.value = ''
    }, 2500)
  } catch (e) {
    player.error = (e as Error).message
  }
}

function onConfigSaved(reply: AdminPutReply) {
  load()
  missingCreds.value = reply.missing_ssh_credentials || []
  if (reply.requires_restart) {
    confirmRestart.value = true
  } else {
    restartSuccessNote.value = '配置已保存并即时热生效，服务未中断！'
    setTimeout(() => {
      restartSuccessNote.value = ''
    }, 3500)
  }
}

load()
</script>

<template>
  <div class="mb-admin-page">
    <v-progress-linear v-if="loading" indeterminate height="2" color="primary" />

    <v-alert v-if="restartSuccessNote" type="success" variant="tonal" class="mb-3">
      {{ restartSuccessNote }}
    </v-alert>

    <v-card variant="flat" color="surface" rounded="lg" class="mb-4">
      <v-tabs v-model="activeTab" density="comfortable" color="primary" slider-size="3">
        <v-tab value="basic">
          <v-icon icon="$settings" size="18" start />
          基本
          <v-badge
            v-if="cfg?.requires_restart"
            color="warning"
            dot
            inline
            class="ml-1"
          />
        </v-tab>
        <v-tab value="speakers">
          <v-icon icon="$device" size="18" start />
          音箱
        </v-tab>
        <v-tab value="netease">
          <v-icon icon="$music" size="18" start />
          网易云
        </v-tab>
        <v-tab value="live">
          <v-icon icon="$tv" size="18" start />
          电视直播
        </v-tab>
        <v-tab value="status">
          <v-icon icon="$info" size="18" start />
          状态与调试
          <v-badge
            v-if="cfg?.requires_restart"
            color="warning"
            content="待重启"
            inline
            class="ml-1"
          />
        </v-tab>
      </v-tabs>

      <v-divider />

      <div class="pa-4">
        <v-window v-model="activeTab">
          <v-window-item value="basic">
            <AdminConfigPane :cfg="cfg" :loading="loading" section="basic" @saved="onConfigSaved" />
          </v-window-item>

          <v-window-item value="speakers">
            <div class="d-flex flex-column ga-4">
              <AdminAuthPane section="xiaomi" />
              <AdminConfigPane :cfg="cfg" :loading="loading" section="speakers" @saved="onConfigSaved" />
            </div>
          </v-window-item>

          <v-window-item value="netease">
            <div class="d-flex flex-column ga-4">
              <AdminAuthPane section="netease" />
              <AdminConfigPane :cfg="cfg" :loading="loading" section="netease" @saved="onConfigSaved" />
            </div>
          </v-window-item>

          <v-window-item value="live">
            <LiveConfigPane :cfg="cfg" :loading="loading" @saved="onConfigSaved" />
          </v-window-item>

          <v-window-item value="status">
            <AdminStatusPane :cfg="cfg" :loading="loading" @reload="load" @restart="confirmRestart = true" />
          </v-window-item>
        </v-window>
      </div>
    </v-card>

    <!-- 重启确认对话框 -->
    <v-dialog v-model="confirmRestart" max-width="460">
      <v-card title="重启服务以应用配置？" variant="flat" color="surface">
        <v-card-text>
          <v-alert
            v-if="missingCreds.length"
            type="error"
            variant="tonal"
            density="compact"
            class="mb-3"
          >
            这些 SSH 音箱还没有凭据：<strong>{{ missingCreds.join('、') }}</strong>。
            现在重启会直接失败（服务不再自动降级为 noop）。请先关闭此对话框，在音箱卡片上
            「设置 SSH 凭据」后再重启。
          </v-alert>
          <p class="mb-2">
            监听地址（端口）需要在服务启动期完成 TCP 绑定，需要重启服务以监听新地址。
          </p>
          <p class="text-caption mb-dim mb-0">
            重启走 <code>syscall.Exec</code> 原地替换：PID 不变，systemd 无感，根 context 会先取消并完整刷写播放队列快照。
          </p>
        </v-card-text>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="confirmRestart = false">稍后重启</v-btn>
          <v-btn color="primary" variant="flat" prepend-icon="$refresh" @click="doRestart">立即重启</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>
  </div>
</template>

<style scoped>
.mb-admin-page {
  padding: 14px 16px 32px;
  max-width: 1500px;
  margin: 0 auto;
}
@media (max-width: 1100px) {
  .mb-admin-page {
    padding: 10px 10px 32px;
  }
}
</style>
