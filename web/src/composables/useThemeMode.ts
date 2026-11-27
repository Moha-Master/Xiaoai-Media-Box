/**
 * 亮/暗主题偏好：auto（跟随系统）/ light / dark。
 *
 * 存 localStorage：它只影响这台设备的显示，跟账号、跟音箱都无关，
 * 也不该同步给别的设备（手机和桌面各用各的更合理）。
 *
 * auto 不需要自己写 matchMedia：Vuetify 4 内置了一个叫 'system' 的主题名，
 * 它监听 prefers-color-scheme，系统切到夜间模式时会实时跟着变。
 */
import { computed, readonly, ref } from 'vue'
import { useTheme } from 'vuetify'

export type ThemeMode = 'auto' | 'light' | 'dark'

const KEY = 'xmb-theme'

/** 读持久化偏好。纯函数、不依赖 Vue 上下文——plugins/vuetify.ts 建主题时也要用。 */
export function readThemeMode(): ThemeMode {
  try {
    const v = localStorage.getItem(KEY)
    if (v === 'auto' || v === 'light' || v === 'dark') return v
  } catch {
    /* 隐私模式 / 禁用了存储：用默认值，不影响使用 */
  }
  return 'auto'
}

/** 偏好名 → Vuetify 主题名（auto 对应它内置的 'system'）。 */
export function vuetifyThemeName(m: ThemeMode): 'system' | 'light' | 'dark' {
  return m === 'auto' ? 'system' : m
}

// 模块级单例：App.vue 是唯一改动它的地方，不需要 store 那一套
const mode = ref<ThemeMode>(readThemeMode())

export function useThemeMode() {
  const theme = useTheme()

  function apply(m: ThemeMode) {
    mode.value = m
    try {
      localStorage.setItem(KEY, m)
    } catch {
      /* 存不下就只在本次会话里生效 */
    }
    void theme.change(vuetifyThemeName(m))
  }

  /** 点一下会切到哪：auto 时切到「当前显示的反面」，保证每次点击都真的变色；
   *  之后在 light / dark 之间轮换，最后回到 auto。 */
  const next = computed<ThemeMode>(() => {
    if (mode.value === 'auto') return theme.global.current.value.dark ? 'light' : 'dark'
    return mode.value === 'light' ? 'dark' : 'auto'
  })

  function cycle() {
    apply(next.value)
  }

  return {
    mode: readonly(mode),
    next,
    isAuto: computed(() => mode.value === 'auto'),
    apply,
    cycle,
  }
}
