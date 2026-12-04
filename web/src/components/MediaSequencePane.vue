<script setup lang="ts">
import { nextTick, ref, watch } from 'vue'

/**
 * 媒体序列（播放列表 / 频道列表）的公共外壳。
 *
 * 只固定结构与交互，不规定“标题是什么”：
 *   标题栏：左侧内容由模块通过 `#head` 插槽决定（图标 / 标题 / 计数 / 徽标），
 *          右侧是模块的功能按钮（`#actions`）与可选的关闭键（`closable`）；
 *   内容区：可选的分组 tab（`groups`）+ 可滚动列表，列表内容由模块通过默认插槽提供；
 *   底部区：可选（`#footer` 插槽）。
 *
 * 分组是内容区的全局能力：传 `groups` 就显示 tab，用 `v-model:group` 控制；
 * 网易云模式不传即不显示。内容项只要标 `data-current="1"`，本组件会在
 * 打开 / 切 tab 时自动把它滚进视野（内容异步到达时由内容自己再补一次）。
 */
interface MediaGroup {
  key: string
  label: string
}

const props = withDefaults(
  defineProps<{
    groups?: MediaGroup[]
    group?: string
    open?: boolean
    /** 是否在标题栏右侧显示关闭键（抽屉场景由模块打开） */
    closable?: boolean
  }>(),
  { groups: () => [], group: '', open: false, closable: false },
)

const emit = defineEmits<{
  'update:group': [key: string]
  close: []
}>()

const bodyEl = ref<HTMLElement | null>(null)

/** 把当前行滚进视野；滚动容器就是本组件的内容区。
 *  找不到当前项（比如切到没有在播频道的分类）时回到列表顶部。 */
async function scrollToCurrent(block: ScrollLogicalPosition = 'center'): Promise<boolean> {
  await nextTick()
  const el = bodyEl.value?.querySelector('[data-current="1"]') as HTMLElement | null
  if (!el) {
    if (bodyEl.value) bodyEl.value.scrollTop = 0
    return false
  }
  el.scrollIntoView({ block, behavior: 'auto' })
  return true
}

watch(
  () => props.open,
  (open) => {
    if (open) void scrollToCurrent()
  },
)

// 切分组等于换了一份列表，当前项也要重新定位。
watch(
  () => props.group,
  () => {
    if (props.open) void scrollToCurrent()
  },
)

defineExpose({ scrollToCurrent })
</script>

<template>
  <div class="mb-seq">
    <div class="mb-seq-head" :class="{ 'mb-seq-head--bordered': !groups || !groups.length }">
      <slot name="head" />
      <div v-if="$slots.actions || closable" class="mb-seq-actions">
        <slot name="actions" />
        <v-btn v-if="closable" icon="$close" size="small" variant="text" title="关闭" @click="emit('close')" />
      </div>
    </div>

    <div v-if="groups && groups.length" class="mb-seq-tabs">
      <v-tabs
        :model-value="group"
        density="compact"
        color="primary"
        show-arrows
        height="38"
        @update:model-value="(v) => emit('update:group', String(v))"
      >
        <v-tab v-for="g in groups" :key="g.key" :value="g.key" class="text-none">
          {{ g.label }}
        </v-tab>
      </v-tabs>
    </div>

    <div ref="bodyEl" class="mb-scroll mb-seq-body">
      <slot :group="group" />
    </div>

    <div v-if="$slots.footer" class="mb-seq-foot">
      <slot name="footer" />
    </div>
  </div>
</template>

<style scoped>
.mb-seq {
  height: 100%;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.mb-seq-head {
  flex: none;
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  padding: 12px 14px;
}
/* 没有分组 tab 时标题栏自己收尾；有 tab 时由 tab 底边收尾，避免双线 */
.mb-seq-head--bordered {
  border-bottom: 1px solid var(--mb-line-weak);
}
/* 操作按钮成组，窄屏整体换行而不是把关闭键单独甩到下一行 */
.mb-seq-actions {
  display: flex;
  align-items: center;
  gap: 4px;
  flex: none;
  margin-left: auto;
}
.mb-seq-tabs {
  flex: none;
  border-bottom: 1px solid var(--mb-line-weak);
}
.mb-seq-body {
  flex: 1 1 auto;
  min-height: 0;
}
.mb-seq-foot {
  flex: none;
  padding: 10px 14px calc(10px + env(safe-area-inset-bottom));
  border-top: 1px solid var(--mb-line-weak);
}
</style>
