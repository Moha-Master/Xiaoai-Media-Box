<script setup lang="ts">
import { ref } from 'vue'
import * as api from '../../api/client'
import type { AdminBackup, AdminConfigReply } from '../../api/client'
import { MinPasswordLen } from '../../api/authRules'
import { auth } from '../../stores/auth'
import { player } from '../../stores/player'
import { fmtBytes, fmtTime, fmtUptime } from '../../utils/format'
import { useHashRoute } from '../../composables/useHashRoute'

const { go } = useHashRoute()

const props = defineProps<{
  cfg: AdminConfigReply | null
  loading: boolean
}>()

const emit = defineEmits<{
  reload: []
  restart: []
}>()

const logs = ref<string[]>([])
const logsTotal = ref(0)
const loadingLogs = ref(false)
const busy = ref('')
const note = ref('')
const showRaw = ref(false)
const confirmRestore = ref<AdminBackup | null>(null)

// 访问密码（auth.json）的修改入口
const pwdDialog = ref(false)
const pwdCurrent = ref('')
const pwdNew = ref('')
const pwdConfirm = ref('')
const pwdBusy = ref(false)
const pwdError = ref('')

function openPwdDialog() {
  pwdCurrent.value = ''
  pwdNew.value = ''
  pwdConfirm.value = ''
  pwdError.value = ''
  pwdDialog.value = true
}

async function savePassword() {
  pwdError.value = ''
  if (pwdNew.value.length < MinPasswordLen) {
    pwdError.value = `新密码至少 ${MinPasswordLen} 个字符`
    return
  }
  if (pwdNew.value !== pwdConfirm.value) {
    pwdError.value = '两次输入的新密码不一致'
    return
  }
  pwdBusy.value = true
  try {
    await auth.setPassword(pwdNew.value, pwdCurrent.value)
    pwdDialog.value = false
    note.value = '访问密码已更新；其它设备上的登录已全部失效，HA / daemon 需要同步改密码'
  } catch (e) {
    pwdError.value = (e as Error).message
  } finally {
    pwdBusy.value = false
  }
}

async function doLogout() {
  await auth.logout()
}

async function loadLogs() {
  loadingLogs.value = true
  try {
    const r = await api.adminLogs(300)
    logs.value = r.lines
    logsTotal.value = r.total
  } catch (e) {
    player.error = (e as Error).message
  } finally {
    loadingLogs.value = false
  }
}

async function doRestore(b: AdminBackup) {
  confirmRestore.value = null
  busy.value = b.name
  try {
    const r = await api.adminRestore(b.name)
    note.value = `已回滚到 ${b.name}${r.backup ? `（回滚前的版本已备份在 ${r.backup.split('/').pop()}）` : ''}，需要重启才生效`
    emit('reload')
  } catch (e) {
    player.error = (e as Error).message
  } finally {
    busy.value = ''
  }
}

loadLogs()
</script>

<template>
  <div class="d-flex flex-column ga-4">
    <!-- 待重启提示 -->
    <v-alert
      v-if="cfg?.requires_restart"
      type="warning"
      variant="tonal"
      class="elevation-1"
      :title="`有 ${cfg.pending_changes.length} 项改动尚未生效：${cfg.pending_changes.join(', ')}`"
    >
      <div class="d-flex align-center justify-space-between flex-wrap ga-2 mt-1">
        <span>配置已保存到磁盘，需要重启服务使音箱与监听生效。</span>
        <v-btn color="primary" variant="flat" size="small" prepend-icon="$refresh" @click="emit('restart')">
          立即重启服务
        </v-btn>
      </div>
    </v-alert>

    <div v-if="note" class="text-caption px-1" style="color: rgb(var(--v-theme-accent))">
      {{ note }}
    </div>

    <!-- 访问密码 -->
    <v-card variant="flat" color="surface" rounded="lg">
      <v-card-title class="d-flex align-center ga-2 text-body-large">
        <v-icon icon="$shield" size="20" color="primary" />
        访问密码
        <v-chip
          size="small"
          variant="tonal"
          :color="auth.noPassword ? 'warning' : 'accent'"
          class="ml-1"
        >
          {{ auth.noPassword ? '-no-password' : '已启用' }}
        </v-chip>
      </v-card-title>
      <v-card-text class="d-flex flex-column ga-3">
        <div v-if="auth.noPassword" class="text-body-medium">
          服务以 <code>-no-password</code> 启动：WebUI 与所有接口都不需要认证。
          请确认这台机器只暴露在可信网络（或有反代认证）之后；去掉该启动参数并重启即可恢复。
        </div>
        <template v-else>
          <div class="text-body-medium">
            密码保存在 <code>auth.json</code>（AES-256-GCM，0600），登录状态保持 30 天。
          </div>
          <div class="text-caption mb-dim">
            HA 集成与设备 daemon 使用 <code>Authorization: Bearer &lt;密码&gt;</code> 访问接口；
            改密码后它们需要同步更新。
          </div>
          <div class="d-flex align-center ga-2 flex-wrap">
            <v-btn color="primary" variant="tonal" size="small" prepend-icon="$key" @click="openPwdDialog">
              修改访问密码
            </v-btn>
            <v-btn variant="text" color="error" size="small" prepend-icon="$logout" @click="doLogout">
              退出登录
            </v-btn>
          </div>
        </template>
      </v-card-text>
    </v-card>

    <div class="mb-admin-grid">
      <!-- 左栏：运行状态 + 备份 -->
      <div class="d-flex flex-column ga-4">
        <v-card variant="flat" color="surface" rounded="lg">
          <v-card-title class="d-flex align-center ga-2">
            <v-icon icon="$info" size="20" color="primary" /> 运行状态
            <v-spacer />
            <v-btn size="small" variant="text" prepend-icon="$refresh" :loading="loading" @click="emit('reload')">
              重载
            </v-btn>
          </v-card-title>
          <v-card-text v-if="cfg">
            <v-table density="compact">
              <tbody>
                <tr>
                  <td class="mb-dim">配置文件</td>
                  <td class="mb-mono">{{ cfg.path }}</td>
                </tr>
                <tr>
                  <td class="mb-dim">工作目录</td>
                  <td class="mb-mono">{{ cfg.base_dir }}</td>
                </tr>
                <tr>
                  <td class="mb-dim">版本 / API</td>
                  <td class="mb-mono">v{{ cfg.runtime.version }}（api {{ cfg.runtime.api }}）· pid {{ cfg.runtime.pid }}</td>
                </tr>
                <tr>
                  <td class="mb-dim">已运行</td>
                  <td class="mb-mono">{{ fmtUptime(cfg.runtime.uptime_sec) }}</td>
                </tr>
                <tr>
                  <td class="mb-dim">监听 / 设备直连地址</td>
                  <td class="mb-mono">{{ cfg.runtime.listen }} · {{ cfg.runtime.public_base }}</td>
                </tr>
                <tr>
                  <td class="mb-dim">运行音箱</td>
                  <td class="mb-mono">{{ cfg.runtime.speakers }} 台（配置记录 {{ cfg.config.speakers?.length || 0 }} 台）</td>
                </tr>
                <tr>
                  <td class="mb-dim">敏感凭据</td>
                  <td class="mb-mono">{{ cfg.secrets_set.length ? cfg.secrets_set.join(', ') : '无（凭据在加密文件存储）' }}</td>
                </tr>
              </tbody>
            </v-table>

            <div class="d-flex ga-2 mt-4 flex-wrap">
              <v-btn color="primary" variant="flat" prepend-icon="$refresh" @click="emit('restart')">
                重启服务
              </v-btn>
              <v-btn variant="tonal" prepend-icon="$device" @click="go('device')">
                设备调试面板
              </v-btn>
              <v-btn variant="tonal" prepend-icon="$file" @click="showRaw = !showRaw">
                {{ showRaw ? '收起原始 JSON' : '查看原始 JSON' }}
              </v-btn>
            </div>

            <pre v-if="showRaw" class="mb-json mb-scroll mt-3">{{ JSON.stringify(cfg.config, null, 2) }}</pre>
          </v-card-text>
        </v-card>

        <v-card variant="flat" color="surface" rounded="lg">
          <v-card-title class="d-flex align-center ga-2">
            <v-icon icon="$restore" size="20" color="primary" /> 配置备份
            <span class="text-caption mb-dim">自动保留最近 10 份</span>
          </v-card-title>
          <v-card-text>
            <div v-if="!cfg?.backups.length" class="mb-dim text-body-medium py-2">
              暂无历史备份（首次在网页保存或回滚后自动生成）
            </div>
            <div v-for="b in cfg?.backups || []" :key="b.name" class="mb-bak">
              <div class="min-w-0 flex-1">
                <div class="text-body-medium text-truncate mb-mono">{{ b.name }}</div>
                <div class="text-caption mb-dim">{{ fmtTime(b.modified_at) }} · {{ fmtBytes(b.size) }}</div>
              </div>
              <v-btn
                size="small"
                variant="tonal"
                prepend-icon="$restore"
                :loading="busy === b.name"
                @click="confirmRestore = b"
              >
                回滚
              </v-btn>
            </div>
          </v-card-text>
        </v-card>
      </div>

      <!-- 右栏：最近日志 -->
      <div>
        <v-card variant="flat" color="surface" rounded="lg">
          <v-card-title class="d-flex align-center ga-2">
            <v-icon icon="$logs" size="20" color="primary" /> 最近日志
            <span class="text-caption mb-dim">内存环形缓冲（最新 500 行）</span>
            <v-spacer />
            <v-btn size="small" variant="text" prepend-icon="$refresh" :loading="loadingLogs" @click="loadLogs">
              刷新
            </v-btn>
          </v-card-title>
          <v-card-text>
            <div class="text-caption mb-dim mb-2">共 {{ logsTotal }} 行，展示最近 {{ logs.length }} 行</div>
            <pre class="mb-logs mb-scroll">{{ logs.join('\n') || '（暂无日志）' }}</pre>
          </v-card-text>
        </v-card>
      </div>
    </div>

    <!-- 确认回滚对话框 -->
    <v-dialog :model-value="!!confirmRestore" max-width="440" @update:model-value="confirmRestore = null">
      <v-card title="确认回滚配置？" variant="flat" color="surface">
        <v-card-text>
          确定将配置还原至备份 <code>{{ confirmRestore?.name }}</code> 吗？当前磁盘上的配置会自动留存一份新备份，回滚后需重启生效。
        </v-card-text>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="confirmRestore = null">取消</v-btn>
          <v-btn color="primary" variant="flat" @click="confirmRestore && doRestore(confirmRestore)">
            确认回滚
          </v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>

    <!-- 修改访问密码 -->
    <v-dialog v-model="pwdDialog" max-width="460">
      <v-card>
        <v-card-title class="text-body-large">修改访问密码</v-card-title>
        <v-card-text class="d-flex flex-column ga-3">
          <v-text-field v-model="pwdCurrent" label="当前密码" type="password" density="compact" autofocus />
          <v-text-field
            v-model="pwdNew"
            :label="`新密码（至少 ${MinPasswordLen} 个字符）`"
            type="password"
            density="compact"
          />
          <v-text-field v-model="pwdConfirm" label="再输入一次新密码" type="password" density="compact" />
          <v-alert v-if="pwdError" type="error" variant="tonal" density="compact">{{ pwdError }}</v-alert>
          <div class="text-caption mb-dim">
            保存后所有已登录设备都会退出（会话密钥轮换），需要用新密码重新登录。
          </div>
        </v-card-text>
        <v-card-actions>
          <v-spacer />
          <v-btn variant="text" @click="pwdDialog = false">取消</v-btn>
          <v-btn color="primary" variant="flat" :loading="pwdBusy" @click="savePassword">保存</v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>
  </div>
</template>

<style scoped>
.mb-admin-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.15fr) minmax(0, 1fr);
  gap: 14px;
  align-items: start;
}
@media (max-width: 1100px) {
  .mb-admin-grid {
    grid-template-columns: 1fr;
  }
}
.mb-bak {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 0;
  border-bottom: 1px solid var(--mb-line-weak);
}
.mb-bak:last-child {
  border-bottom: 0;
}
.mb-logs,
.mb-json {
  margin: 0;
  padding: 10px 12px;
  border-radius: 10px;
  background: rgb(var(--v-theme-surface-variant));
  font-family: ui-monospace, 'SFMono-Regular', Menlo, Consolas, monospace;
  font-size: 12px;
  line-height: 1.55;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 60vh;
}
</style>
