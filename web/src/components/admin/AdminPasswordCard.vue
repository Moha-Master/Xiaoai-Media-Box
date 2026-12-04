<script setup lang="ts">
import { ref } from 'vue'
import { MinPasswordLen } from '../../api/authRules'
import { auth } from '../../stores/auth'
import { player } from '../../stores/player'

// 访问密码卡片：存储独立于 config.json（auth.json），所以它不属于任何一次
// 「保存配置」动作——改密码立即生效，与「基本」栏其它需要重启的字段不同。

const note = ref('')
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
  try {
    await auth.logout()
  } catch (e) {
    player.error = (e as Error).message
  }
}
</script>

<template>
  <v-card variant="flat" color="surface" rounded="lg">
    <v-card-title class="d-flex align-center ga-2 text-body-large">
      <v-icon icon="$shield" size="20" color="primary" />
      访问密码
      <v-chip size="small" variant="tonal" :color="auth.noPassword ? 'warning' : 'accent'" class="ml-1">
        {{ auth.noPassword ? '-no-password' : '已启用' }}
      </v-chip>
    </v-card-title>
    <v-card-text class="d-flex flex-column ga-3">
      <div v-if="note" class="text-caption px-1" style="color: rgb(var(--v-theme-accent))">
        {{ note }}
      </div>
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
</template>
