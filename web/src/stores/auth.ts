import { reactive } from 'vue'
import * as api from '../api/client'
import type { AuthStatus } from '../api/types'

export type AuthMode = 'none' | 'login' | 'password'

/**
 * 访问密码的全局状态。
 *
 * 单例 + reactive：client.ts 的 401/403 回调直接改它，App.vue 据此切换整套布局。
 * 服务端是唯一权威——这里只缓存 `/api/auth/status` 的回答，不做任何本地推测。
 */
export const auth = reactive({
  /** 是否已经问过服务端（首帧先显示进度条，避免闪一下登录页） */
  checked: false,
  passwordSet: false,
  authenticated: false,
  noPassword: false,
  /** none = 正常界面；login/password = 挡在网关前 */
  mode: 'none' as AuthMode,
  busy: false,
  error: '',

  apply(st: AuthStatus) {
    this.checked = true
    this.passwordSet = st.password_set
    this.authenticated = st.authenticated
    this.noPassword = st.no_password
    this.mode = !st.authenticated ? (st.password_set ? 'login' : 'password') : 'none'
  },

  async refresh() {
    try {
      this.apply(await api.authStatus())
    } catch (e) {
      // 后端不可达：不把用户骗到登录页，交给现有错误提示
      this.checked = true
      this.error = (e as Error).message
    }
  },

  async login(password: string) {
    this.busy = true
    this.error = ''
    try {
      await api.authLogin(password)
      this.passwordSet = true
      this.authenticated = true
      this.mode = 'none'
    } catch (e) {
      this.error = (e as Error).message
      throw e
    } finally {
      this.busy = false
    }
  },

  async setPassword(password: string, current = '') {
    this.busy = true
    this.error = ''
    try {
      await api.authSetPassword(password, current)
      this.passwordSet = true
      this.authenticated = true
      this.mode = 'none'
    } catch (e) {
      this.error = (e as Error).message
      throw e
    } finally {
      this.busy = false
    }
  },

  async logout() {
    try {
      await api.authLogout()
    } finally {
      this.authenticated = false
      this.passwordSet = true
      this.mode = 'login'
    }
  },

  /** 网关拒绝时由 client.ts 调用 */
  require(kind: 'login' | 'password') {
    this.checked = true
    this.authenticated = false
    if (kind === 'password') this.passwordSet = false
    this.mode = kind
  },
})

// 任何接口被网关拒绝（会话过期 / 服务端还没设密码）都立即回到门禁页
api.setAuthRequiredHandler((kind) => auth.require(kind))
