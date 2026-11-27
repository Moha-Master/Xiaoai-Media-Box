<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import * as api from '../../api/client'
import type { SSHCredentialPublic } from '../../api/types'

// 设置一台音箱的 SSH 凭据（私钥 / 密码）。
//
// 保存前会先真连一次：凭据存进加密容器后播放器只在启动时读取，
// 存一个连不上的只会让人在重启后才发现「音箱没反应」。
const props = defineProps<{
  modelValue: boolean
  speakerId: string
  host: string
  username: string
}>()
const emit = defineEmits<{
  'update:modelValue': [v: boolean]
  saved: []
}>()

const mode = ref<'key' | 'password'>('key')
const keyText = ref('')
const passphrase = ref('')
const password = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const testing = ref(false)
const saving = ref(false)
const removing = ref(false)
const err = ref('')
const msg = ref('')
const existing = ref<SSHCredentialPublic | null>(null)

const canSave = computed(
  () => !!props.speakerId && (mode.value === 'key' ? keyText.value.trim() !== '' : password.value !== ''),
)

function reset() {
  keyText.value = ''
  passphrase.value = ''
  password.value = ''
  err.value = ''
  msg.value = ''
}

async function loadExisting() {
  if (!props.speakerId) return
  try {
    const r = await api.getSSHCredentials()
    existing.value = r.credentials[props.speakerId] || null
  } catch {
    existing.value = null
  }
}

watch(
  () => props.modelValue,
  (open) => {
    if (open) {
      reset()
      loadExisting()
    }
  },
)

function entry(): Record<string, unknown> {
  if (mode.value === 'key') {
    return {
      type: 'key',
      username: props.username || 'root',
      private_key: keyText.value.trim(),
      passphrase: passphrase.value,
    }
  }
  return { type: 'password', username: props.username || 'root', password: password.value }
}

async function onFile(e: Event) {
  const f = (e.target as HTMLInputElement).files?.[0]
  if (!f) return
  keyText.value = await f.text()
  msg.value = `已读取 ${f.name}（${keyText.value.length} 字节）`
}

async function test() {
  testing.value = true
  err.value = ''
  msg.value = ''
  try {
    const r = await api.testSSH({ speaker: props.speakerId, host: props.host, ...entry() })
    msg.value = r.message || '连接成功'
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    testing.value = false
  }
}

async function save() {
  if (!props.host.trim()) {
    err.value = '先填音箱的地址（ssh_host）'
    return
  }
  if (!canSave.value) {
    err.value = mode.value === 'key' ? '请选择或粘贴私钥' : '请填密码'
    return
  }
  saving.value = true
  err.value = ''
  msg.value = ''
  try {
    // 先测后存：连不上就不留一个"看起来配好了"的凭据
    await api.testSSH({ speaker: props.speakerId, host: props.host, ...entry() })
    await api.putSSHCredential(props.speakerId, entry())
    emit('saved')
    emit('update:modelValue', false)
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    saving.value = false
  }
}

async function remove() {
  if (!props.speakerId) return
  removing.value = true
  err.value = ''
  try {
    await api.deleteSSHCredential(props.speakerId)
    existing.value = null
    emit('saved')
    emit('update:modelValue', false)
  } catch (e) {
    err.value = (e as Error).message
  } finally {
    removing.value = false
  }
}

function statusText(): string {
  if (!props.speakerId) return '先保存音箱（拿到内部 id）后再设置凭据'
  if (!existing.value) return '尚未设置'
  const t = existing.value.type === 'password' ? '密码' : '私钥'
  return `已设置（${t}${existing.value.username ? ' · ' + existing.value.username : ''}）`
}
</script>

<template>
  <v-dialog :model-value="modelValue" max-width="560" @update:model-value="emit('update:modelValue', $event)">
    <v-card>
      <v-card-title class="text-body-large">SSH 凭据</v-card-title>
      <v-card-text class="d-flex flex-column ga-4">
        <div class="text-caption mb-dim">
          当前状态：{{ statusText() }}<br />
          私钥/密码使用 AES-256-GCM 加密保存在服务端（<code>ssh.json</code>），不会写明文副本。
        </div>

        <div class="d-flex ga-3 flex-wrap">
          <v-btn
            size="small"
            :variant="mode === 'key' ? 'flat' : 'tonal'"
            :color="mode === 'key' ? 'primary' : undefined"
            prepend-icon="$key"
            @click="mode = 'key'"
          >
            私钥
          </v-btn>
          <v-btn
            size="small"
            :variant="mode === 'password' ? 'flat' : 'tonal'"
            :color="mode === 'password' ? 'primary' : undefined"
            prepend-icon="$login"
            @click="mode = 'password'"
          >
            用户名 + 密码
          </v-btn>
        </div>

        <template v-if="mode === 'key'">
          <div class="d-flex align-center ga-2 flex-wrap">
            <v-btn size="small" variant="tonal" prepend-icon="$file" @click="fileInput?.click()">
              选择私钥文件
            </v-btn>
            <span class="text-caption mb-dim">或直接在下面粘贴</span>
            <input ref="fileInput" type="file" style="display: none" @change="onFile" />
          </div>
          <v-textarea
            v-model="keyText"
            label="私钥内容"
            rows="4"
            density="compact"
            persistent-hint
            hint="支持 OpenSSH（BEGIN OPENSSH PRIVATE KEY）与 PEM；只发给本机服务"
          />
          <v-text-field v-model="passphrase" label="私钥口令（没有就留空）" type="password" density="compact" />
        </template>

        <v-text-field v-else v-model="password" label="SSH 密码" type="password" density="compact" />

        <v-alert v-if="err" type="error" variant="tonal" density="compact">{{ err }}</v-alert>
        <v-alert v-else-if="msg" type="success" variant="tonal" density="compact">{{ msg }}</v-alert>
      </v-card-text>

      <v-card-actions class="flex-wrap gap-2">
        <v-btn v-if="existing" variant="text" color="error" :loading="removing" @click="remove">
          删除凭据
        </v-btn>
        <v-spacer />
        <v-btn variant="text" @click="emit('update:modelValue', false)">取消</v-btn>
        <v-btn variant="tonal" :loading="testing" :disabled="!canSave" @click="test">测试连接</v-btn>
        <v-btn color="primary" variant="flat" :loading="saving" :disabled="!canSave" @click="save">保存</v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>
</template>
