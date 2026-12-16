import { onUnmounted, ref } from 'vue'
import * as api from '../api/client'
import type { XiaomiQRStart } from '../api/types'

// 两套扫码登录的公共实现。设置页与首次配置向导共用，避免各写一份定时器
// （曾经的坑：弹窗直接关掉时定时器还在跑，一直打 check 接口）。
//
// 轮询节奏沿用原来的实测值：网易云 2s、小米 2.5s。

/** 网易云扫码：申请二维码 → 轮询 → code=803 视为成功 */
export function useNcmQrLogin(onSuccess?: () => void | Promise<void>) {
  const dialog = ref(false)
  const image = ref('')
  const status = ref('')
  let timer: number | undefined

  function stop() {
    if (timer) {
      clearInterval(timer)
      timer = undefined
    }
  }

  function releaseImage() {
    if (image.value) {
      URL.revokeObjectURL(image.value)
      image.value = ''
    }
  }

  async function open() {
    dialog.value = true
    status.value = '正在申请二维码…'
    releaseImage()
    stop()
    try {
      const { blob, key } = await api.loginQR()
      image.value = URL.createObjectURL(blob)
      status.value = '请使用网易云音乐 App 扫码登录'
      timer = window.setInterval(async () => {
        try {
          const res = await api.checkLoginQR(key)
          if (res.code === 800) {
            status.value = '二维码已过期，请刷新重试'
            stop()
          } else if (res.code === 802) {
            status.value = `已扫码${res.nickname ? `（${res.nickname}）` : ''}，请在手机上确认`
          } else if (res.code === 803) {
            status.value = '登录成功'
            stop()
            await onSuccess?.()
            window.setTimeout(() => {
              dialog.value = false
            }, 1200)
          }
        } catch {
          /* 网络抖动：继续轮询，下一拍再说 */
        }
      }, 2000)
    } catch (e) {
      status.value = (e as Error).message
    }
  }

  onUnmounted(() => {
    stop()
    releaseImage()
  })

  return { dialog, image, status, open, stop }
}

/** 小米扫码 / 链接授权：服务端已在后台长轮询，前端只管查会话状态 */
export function useXiaomiQrLogin(onSuccess?: () => void | Promise<void>) {
  const dialog = ref(false)
  const session = ref<XiaomiQRStart | null>(null)
  const status = ref('')
  let timer: number | undefined

  function stop() {
    if (timer) {
      clearInterval(timer)
      timer = undefined
    }
  }

  async function open() {
    dialog.value = true
    status.value = '正在申请授权二维码…'
    session.value = null
    stop()
    try {
      const res = await api.startXiaomiQR()
      session.value = res
      status.value = '请在手机浏览器打开链接授权，或用小米手机相机扫码'
      timer = window.setInterval(async () => {
        try {
          const check = await api.checkXiaomiQR(res.session_id)
          if (check.status === 'authorized') {
            status.value = `授权成功。用户 ID：${check.user_id || ''}`
            stop()
            await onSuccess?.()
            window.setTimeout(() => {
              dialog.value = false
            }, 1200)
          } else if (check.status === 'expired') {
            status.value = '二维码已过期，请关闭后重试'
            stop()
          } else if (check.status === 'failed') {
            status.value = check.error || '授权失败'
            stop()
          }
        } catch {
          /* 继续轮询 */
        }
      }, 2500)
    } catch (e) {
      status.value = (e as Error).message
    }
  }

  onUnmounted(stop)

  return { dialog, session, status, open, stop }
}
