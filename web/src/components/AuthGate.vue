<script setup lang="ts">
import { computed, ref } from 'vue'
import { auth } from '../stores/auth'
import { MinPasswordLen } from '../api/authRules'

// 网关页：设置访问密码（首次/升级后）或登录。
// 它挡在所有业务页面之前，所以自带完整全屏布局，不依赖 App.vue 的侧栏/播放器。
const props = defineProps<{
  mode: 'login' | 'password'
}>()

const password = ref('')
const confirm = ref('')
const show = ref(false)
const localError = ref('')

const isSetup = computed(() => props.mode === 'password')
const title = computed(() => (isSetup.value ? '设置访问密码' : '需要登录'))
const subtitle = computed(() =>
  isSetup.value
    ? `第 1 步 · 为 WebUI 和接口设置一个访问密码（至少 ${MinPasswordLen} 个字符）`
    : '这台 xiaoai-mb 已启用访问密码',
)

const canSubmit = computed(() => {
  if (auth.busy) return false
  if (password.value.length < MinPasswordLen) return false
  if (isSetup.value && password.value !== confirm.value) return false
  return true
})

const shownError = computed(() => localError.value || auth.error)

async function submit() {
  localError.value = ''
  if (password.value.length < MinPasswordLen) {
    localError.value = `密码至少 ${MinPasswordLen} 个字符`
    return
  }
  if (isSetup.value && password.value !== confirm.value) {
    localError.value = '两次输入的密码不一致'
    return
  }
  try {
    if (isSetup.value) await auth.setPassword(password.value)
    else await auth.login(password.value)
    password.value = ''
    confirm.value = ''
  } catch {
    /* auth.error 已经存好，直接展示 */
  }
}
</script>

<template>
  <div class="mb-gate">
    <v-card class="mb-gate-card" variant="flat" color="surface" rounded="xl">
      <div class="d-flex align-center ga-3 px-6 pt-6">
        <v-icon icon="$shield" color="primary" size="30" />
        <div>
          <div class="text-h6">{{ title }}</div>
          <div class="text-caption mb-dim">{{ subtitle }}</div>
        </div>
      </div>

      <v-card-text class="d-flex flex-column ga-4 pt-5">
        <v-alert v-if="auth.noPassword" type="warning" variant="tonal" density="compact">
          当前以 <code>-no-password</code> 运行，不需要密码。若这不是你的本意，请去掉该启动参数并重启。
        </v-alert>

        <template v-if="!isSetup">
          <v-text-field
            v-model="password"
            label="访问密码"
            :type="show ? 'text' : 'password'"
            prepend-inner-icon="$key"
            autofocus
            density="comfortable"
            hide-details
            @keyup.enter="submit"
          />
        </template>

        <template v-else>
          <v-text-field
            v-model="password"
            label="新密码"
            :type="show ? 'text' : 'password'"
            prepend-inner-icon="$key"
            autofocus
            density="comfortable"
            hide-details
            :hint="`至少 ${MinPasswordLen} 个字符；请记牢，忘记后只能删掉工作目录里的 auth.json 重置`"
            persistent-hint
          />
          <v-text-field
            v-model="confirm"
            label="再输入一次"
            :type="show ? 'text' : 'password'"
            prepend-inner-icon="$key"
            density="comfortable"
            hide-details
            @keyup.enter="submit"
          />
          <v-checkbox v-model="show" label="显示密码" density="compact" hide-details />
        </template>

        <v-alert v-if="shownError" type="error" variant="tonal" density="compact">
          {{ shownError }}
        </v-alert>

        <v-btn
          color="primary"
          variant="flat"
          size="large"
          block
          :loading="auth.busy"
          :disabled="!canSubmit"
          @click="submit"
        >
          {{ isSetup ? '设置并继续' : '登录' }}
        </v-btn>

        <div class="text-caption mb-dim text-center">
          密码使用 AES-256-GCM 加密保存在本机（<code>auth.json</code>）；<br />
          登录状态默认保持 30 天，改密码会让所有设备重新登录。
        </div>
      </v-card-text>
    </v-card>

    <div class="text-caption mb-dim text-center mt-4">
      HA 集成与设备 daemon 使用 <code>Authorization: Bearer &lt;密码&gt;</code> 访问接口
    </div>
  </div>
</template>

<style scoped>
.mb-gate {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background:
    radial-gradient(1200px 600px at 50% -10%, rgba(78, 161, 255, 0.16), transparent 60%),
    rgb(var(--v-theme-background));
}
.mb-gate-card {
  width: 100%;
  max-width: 440px;
  border: 1px solid var(--mb-line-weak);
}
</style>
