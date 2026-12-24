import { computed, reactive, ref, shallowRef, watch } from 'vue'
import * as api from '../api/client'
import type {
  Account,
  DLNAState,
  LiveGroup,
  LiveMeta,
  LiveState,
  LyricPayload,
  PredictedTarget,
  QueueFull,
  Speaker,
  StatePayload,
  Track,
} from '../api/types'

const SPEAKER_KEY = 'xiaoai_mb_speaker'

/** 服务端 Intent Queue 的乐观显示状态：点击后先按预测换 UI，SSE 到达后吸附。 */
type OptimisticIntent = {
  kind: 'nav' | 'live' | 'play'
  seq: number
  delta: number
  jump?: number
  track: Track | null
  live: { key: string; name: string; group: string; logo: string } | null
  at: number
}

/**
 * 播放器全局状态。
 *
 * 状态权威在服务端（设备不会主动上报），所以这里的实时性完全靠 `/api/events`（SSE）：
 * 服务端每次状态变化推一帧完整快照，我们只负责落地 + 本地插值进度。
 * SSE 断了就退回 5s 轮询，EventSource 自己也会重连。
 */
function createPlayerStore() {
  const speakers = ref<Speaker[]>([])
  const speakerId = ref<string>(localStorage.getItem(SPEAKER_KEY) || '')
  // 队列可能上千首，用 shallowRef：只换引用、不做深度代理
  const state = shallowRef<StatePayload | null>(null)
  const queue = shallowRef<QueueFull | null>(null)
  const lyric = shallowRef<LyricPayload | null>(null)
  const account = ref<Account | null>(null)
  const online = ref<boolean>(false)
  const busy = ref<string>('')
  const error = ref<string>('')

  /** 每台音箱最近一帧状态，给侧栏列表用（SSE 推的是 all，不过滤） */
  const perSpeaker = reactive<Record<string, StatePayload>>({})

  // ---- 电视直播（第二内容源）----
  // 服务端在 state 帧里带 mode='live' + live 块；这里把它派生成一个「合成 Track」，
  // 让 PlayerBar / NowView 现有的渲染（标题 / 艺人 / 专辑 / 封面）直接复用，
  // 只是根据直播态禁用进度条拖动与播放类按钮。
  const liveGroups = ref<LiveGroup[]>([])
  const liveMeta = ref<LiveMeta | null>(null)
  const liveLoading = ref(false)
  const liveError = ref('')
  const optimistic = ref<OptimisticIntent | null>(null)
  const mode = computed(() => {
    if (state.value?.mode === 'live') return 'live'
    if (state.value?.mode === 'dlna') return 'dlna'
    if (state.value?.mode === 'external') return 'external'
    return 'music'
  })
  const isLive = computed(() => mode.value === 'live')
  const isDlna = computed(() => mode.value === 'dlna')
  const isExternal = computed(() => mode.value === 'external')
  // 投屏也是一台音箱当前唯一的来源：服务端在 dlna 块里给标题/时长/位置，
 // 合成一个 Track 让 PlayerBar / NowView 复用现有的展示骨架。
  const dlna = computed<DLNAState | null>(() => (isDlna.value ? state.value?.dlna || null : null))
  const dlnaTrack = computed<Track | null>(() => {
    const d = dlna.value
    if (!d) return null
    return {
      id: 0, // 不是网易云歌曲，别去请求调色板/歌词
      name: d.title || 'DLNA 投屏',
      artists: 'DLNA 投屏',
      album: d.mode === 'unbounded' ? '直播流' : d.mode ? d.uri_host : `${d.uri_host}（直连）`,
      cover: '',
      duration_ms: d.duration_ms || 0,
    }
  })
  const external = computed(() => (isExternal.value ? state.value?.external || null : null))
  const externalPlaying = computed(() => !!external.value?.playing && !unreachable.value)
  const externalTrack = computed<Track | null>(() => {
    const ext = external.value
    if (!ext) return null
    return {
      id: 0,
      name: ext.label || '外部内容',
      artists: ext.source && ext.source !== 'unknown' ? `音箱外部播放（${ext.source}）` : '音箱外部播放',
      album: ext.audio_id ? `ID: ${ext.audio_id}` : '',
      cover: '',
      duration_ms: 0,
    }
  })
  const live = computed<LiveState | null>(() => (isLive.value ? state.value?.live || null : null))
  const livePlaying = computed(() => !!live.value?.playing && !unreachable.value)
  // 媒体信息映射由服务端派生（live.media）：WebUI 与 HA 共用同一份口径，
  // 展示设置（频道优先/节目优先）存在服务端配置里，不再是浏览器本地偏好。
  const liveTrack = computed<Track | null>(() => {
    const l = live.value
    if (!l) return null
    const m = l.media
    if (m?.title) {
      return { id: 0, name: m.title, artists: m.artist, album: m.album, cover: l.logo, duration_ms: 0 }
    }
    // 旧服务端（还没有 live.media）兼容：按频道口径显示
    return { id: 0, name: l.name, artists: l.group, album: l.sub, cover: l.logo, duration_ms: 0 }
  })
  const optimisticLiveTrack = computed<Track | null>(() => {
    const l = optimistic.value?.live
    if (!l) return null
    return { id: 0, name: l.name, artists: l.group, album: '', cover: l.logo, duration_ms: 0 }
  })
  const current = computed<Track | null>(() => {
    if (live.value) return optimisticLiveTrack.value ?? liveTrack.value
    if (dlna.value) return dlnaTrack.value
    if (external.value) return externalTrack.value
    return optimistic.value?.track ?? state.value?.queue.current ?? queue.value?.current ?? null
  })

  // 节目进度（不可拖动，只作倒计时视觉反馈）。没有节目单时返回 null → 播放器隐藏进度行。
  const liveProgram = computed(() => {
    const p = live.value?.program?.now
    if (!p || !p.stop_ms || p.stop_ms <= p.start_ms) return null
    const pos = Math.min(Math.max(now.value - p.start_ms, 0), p.stop_ms - p.start_ms)
    return { pos, dur: p.stop_ms - p.start_ms, title: p.title, endMs: p.stop_ms }
  })

  // ---- 进度本地插值 ----
  // 服务端只给「快照位置 + 是否播放」，进度条要每秒动，所以在本地记一个基准点：
  // position_ms 是采样时刻的值，posAt 是采样的墙上时间，二者相加得到当前位置。
  let posBase = 0
  let posAt = 0
  const now = ref(Date.now())
  // 会话过期时 stop() 会停掉时钟；重新登录后 start() 要能把它再拉起来，
  // 否则进度条会停在最后一个 tick（这个时钟只是本地插值，没有网络开销）。
  let clock: number | null = null
  function ensureClock() {
    if (clock === null) clock = window.setInterval(() => (now.value = Date.now()), 500)
  }
  ensureClock()

  const playing = computed(() => {
    if (isLive.value) return livePlaying.value
    if (isDlna.value) return !!dlna.value?.playing && !dlna.value.paused && !unreachable.value
    if (isExternal.value) return externalPlaying.value
    return !!state.value?.queue.playing
  })
  // 设备不可达时**不再插值**：服务端的 position_ms 已经是冻结值，
  // 本地继续按墙上时间加就会看到进度条涨过曲尾（4:27 显示到 7:12）。
  const unreachable = computed(() => !!state.value?.unreachable)
  const positionMs = computed(() => {
    if (isLive.value) return liveProgram.value?.pos || 0
    if (isExternal.value) return 0
    if (unreachable.value) return posBase
    if (!playing.value) return posBase
    return posBase + Math.max(0, now.value - posAt)
  })
  const durationMs = computed(() => {
    if (isLive.value) return liveProgram.value?.dur || 0
    if (isDlna.value) return dlna.value?.duration_ms || state.value?.device?.duration_ms || 0
    if (isExternal.value) return 0
    if (optimistic.value?.track) return optimistic.value.track.duration_ms || 0
    return state.value?.queue.duration_ms || queue.value?.current?.duration_ms || 0
  })
  // 队列长度优先取 SSE 帧里的真值：/api/queue 那份是按需拉的快照，
  // 拿它当计数会在续杯/清空后显示陈旧数字。
  const queueTotal = computed(() => state.value?.queue.total ?? queue.value?.total ?? 0)
  // ---- 试听片段（原曲时间轴）----
  // 进度条底槽代表原曲总长，可播区间 [trialStartMs, playableEndMs] 用色带高亮；
  // 时间轴统一是原曲轴（服务端已换算），只有设备边界做偏移。
  const trialStartMs = computed(() => current.value?.trial_start_ms || 0)
  const playableEndMs = computed(() => {
    const c = current.value
    if (!c) return 0
    const end = c.trial_end_ms || 0
    return end > 0 && end < c.duration_ms ? end : c.duration_ms || 0
  })
  const isTrial = computed(() => !!current.value && (current.value.trial_end_ms || 0) > 0 && (current.value.trial_end_ms || 0) < (current.value.duration_ms || 0))
  const volume = computed(() => state.value?.volume ?? 0)
  const muted = computed(() => !!state.value?.muted)
  const repeat = computed(() => state.value?.queue.repeat || 'list')
  const shuffle = computed(() => !!state.value?.queue.shuffle)
  const liked = computed(() => !!state.value?.queue.liked)
  const hotmode = computed(() => state.value?.hotmode || null)
  const device = computed(() => state.value?.device || null)
  // 起播失败：服务端下发后设备一直没认领这首歌（详见服务端 startack.go）。
  // 这是一条必须让用户看见的结论——没有它，界面就只剩"一直显示在播"的假象。
  const playError = computed(() => state.value?.play_error || null)
  const hasQueue = computed(() => (state.value?.queue.total || 0) > 0)

  function rememberPosition(q: StatePayload['queue']) {
    posBase = q.position_ms || 0
    posAt = Date.now()
    // 单曲循环等设备侧会自己绕回，服务端位置可能突然掉回 0，这里跟着重置基准
    if (q.current && posBase > q.duration_ms && q.duration_ms > 0) {
      posBase = 0
    }
  }

  function rememberDlnaPosition(frame: StatePayload) {
    posBase = frame.dlna?.position_ms || frame.device?.position_ms || 0
    posAt = Date.now()
  }

  function applyState(frame: StatePayload) {
    perSpeaker[frame.speaker] = frame
    if (frame.speaker !== speakerId.value) return
    const sameSong = state.value?.queue.current?.id === frame.queue.current?.id
    state.value = frame
    if (frame.mode === 'dlna') rememberDlnaPosition(frame)
    if (sameSong || !frame.queue.playing) {
      rememberPosition(frame.queue)
    } else {
      // 换曲：设备已经在新歌上了，位置由服务端给
      rememberPosition(frame.queue)
    }
    // 队列**形状**变了要补拉一次完整列表：SSE 帧只带计数和当前曲，抽屉里的
    // 那份 tracks 是 /api/queue 单独拉的快照。不补的话，被动变化（无限心动
    // 续杯 +上百首、别的客户端清空、设备侧自己接歌）在抽屉里永远看不见，
    // 只有刷新页面才更新——这不是缓存策略，是陈旧 bug。
    // 只比 total：换曲不改列表内容，别为此把几百首重拉一遍。
    // 直播态下队列被清空、抽屉禁用，不补拉（否则每帧都误判形状变化狂发 /api/queue）。
    if (!booting && queue.value && frame.mode !== 'live' && frame.mode !== 'dlna') {
      if (queue.value.total !== frame.queue.total) {
        scheduleQueueReload()
      } else if (frame.queue.current) {
        // 同长度但顺序变了（别的客户端重排、服务端裁切历史后又续上）：
        // 快照里「当前下标」指向的歌和真实当前曲对不上，就叫一次重拉。
        // 换曲本身不会命中（服务端 index 与 tracks 数组始终对应）。
        const at = queue.value.tracks?.[frame.queue.index]
        if (at && at.id !== frame.queue.current.id) scheduleQueueReload()
      }
    }
  }

  let queueReloadTimer: number | null = null

  // 合并短时间内的多次形状变化（续杯会连着推好几批），1.5s 内只拉一次。
  function scheduleQueueReload() {
    if (queueReloadTimer !== null) clearTimeout(queueReloadTimer)
    queueReloadTimer = window.setTimeout(() => {
      queueReloadTimer = null
      void loadQueue()
    }, 1500)
  }

  // ---- 加载 ----

  async function loadSpeakers() {
    try {
      const r = await api.getSpeakers()
      speakers.value = r.speakers
      if (!speakerId.value || !r.speakers.some((s) => s.id === speakerId.value)) {
        speakerId.value = r.speakers[0]?.id || ''
      }
    } catch (e) {
      error.value = (e as Error).message
    }
  }

  async function loadState() {
    try {
      const s = await api.getState(speakerId.value)
      state.value = s
      if (s.mode === 'dlna') rememberDlnaPosition(s)
      else rememberPosition(s.queue)
      error.value = ''
      online.value = true
    } catch (e) {
      online.value = false
      error.value = (e as Error).message
    }
  }

  async function loadQueue() {
    try {
      queue.value = (await api.getQueue(speakerId.value)).queue
    } catch (e) {
      error.value = (e as Error).message
    }
  }

  async function loadLyric(full = false) {
    try {
      lyric.value = await api.getLyric(speakerId.value, full)
    } catch {
      lyric.value = null // 没歌词是常态，不算错误
    }
  }

  async function loadAccount() {
    try {
      account.value = await api.getAccount()
    } catch {
      account.value = null
    }
  }

  async function refreshAll() {
    // 先拿音箱列表：多台音箱时 /api/state 不带 speaker 是 400，顺序错了会白报一次错
    await loadSpeakers()
    await Promise.all([loadState(), loadQueue(), loadLyric(true), loadAccount()])
  }

  // ---- 动作 ----
  //
  // 每个动作都：置 busy → 调接口 → 立刻拉一次状态（服务端也会推 SSE 帧，
  // 但 HTTP 响应先回来，点完不该等下一帧）。

  async function act<T>(label: string, fn: () => Promise<T>, opts: { resync?: boolean } = {}): Promise<T | null> {
    busy.value = label
    try {
      const out = await fn()
      const resync = opts.resync ?? true
      if (resync) await Promise.all([loadState(), loadQueue()])
      return out
    } catch (e) {
      error.value = (e as Error).message
      return null
    } finally {
      busy.value = ''
    }
  }

  // 拉频道列表 + meta（不触发 state 重取，供 actions 内部复用）
  async function loadLiveChannels() {
    liveLoading.value = true
    liveError.value = ''
    try {
      const r = await api.liveChannels(speakerId.value)
      liveGroups.value = r.groups || []
      liveMeta.value = r.meta
    } catch (e) {
      liveError.value = (e as Error).message
    } finally {
      liveLoading.value = false
    }
  }

  // 传输类动作在忙时直接忽略：连点上一首/下一首/切频道会并发下发设备命令，
  // 既可能把队列移动交错，也会叠出多条 SSH 连接。
  function whenIdle<T>(fn: () => Promise<T | null>): Promise<T | null> | null {
    return busy.value ? null : fn()
  }

  // ---- Intent Queue 的乐观显示 ----
  //
  // 服务端会在 60ms 窗口内把一阵连点合并成一次「净位移」，但 UI 不能等它执行完
  // 才动：点击时先按本地队列快照换标题/封面/进度，响应里的 predicted 再校正；
  // 等 SSE 的 intent_seq 覆盖自己最后一条意图后，清除乐观状态、以服务端为准。

  function predictNavLocal(delta: number, jump?: number): Track | null {
    if (shuffle.value) return null // 随机落点无法预测，只显示「切换中 · +N」
    const tracks = queue.value?.tracks || []
    if (!tracks.length) return null
    const base = state.value?.queue.index ?? queue.value?.index ?? 0
    let idx = jump != null ? jump : base + delta
    if (jump == null && repeat.value === 'none' && (idx < 0 || idx >= tracks.length)) {
      return null // 会停到队尾
    }
    idx = ((idx % tracks.length) + tracks.length) % tracks.length
    return tracks[idx] || null
  }

  function bumpNav(delta: number, jump?: number) {
    const o: OptimisticIntent = optimistic.value ?? {
      kind: 'nav', seq: 0, delta: 0, track: null, live: null, at: Date.now(),
    }
    if (jump != null) {
      o.jump = jump
      o.delta = 0
    } else if (o.jump != null) {
      o.jump += delta
    } else {
      o.delta += delta
    }
    o.kind = 'nav'
    o.track = predictNavLocal(o.delta, o.jump)
    o.at = Date.now()
    optimistic.value = o
    posBase = 0
    posAt = Date.now()
    armOptimisticTimeout()
  }

  function bumpLive(delta: number, key?: string) {
    const l = live.value
    let target: OptimisticIntent['live'] = null
    if (key) {
      const c = liveGroups.value.flatMap((g) => g.channels).find((x) => x.key === key)
      if (c) target = { key: c.key, name: c.name, group: c.group, logo: c.logo }
    } else if (l) {
      const g = liveGroups.value.find((x) => x.name === l.group)
      const i = g?.channels.findIndex((c) => c.key === l.key) ?? -1
      if (g && i >= 0) {
        const n = g.channels.length
        const c = g.channels[((i + delta) % n + n) % n]
        if (c) target = { key: c.key, name: c.name, group: c.group, logo: c.logo }
      }
    }
    optimistic.value = {
      kind: 'live',
      seq: optimistic.value?.seq ?? 0,
      delta: 0,
      track: null,
      live: target,
      at: Date.now(),
    }
    armOptimisticTimeout()
  }

  function applyPredicted(p?: PredictedTarget) {
    const o = optimistic.value
    if (!p || !o) return
    if (p.kind === 'nav' && p.index != null && p.name) {
      o.track = {
        id: p.song_id || 0,
        name: p.name,
        artists: p.artists || '',
        album: p.album || '',
        cover: p.cover || '',
        duration_ms: p.duration_ms || 0,
        trial_start_ms: p.trial_start_ms || undefined,
        trial_end_ms: p.trial_end_ms || undefined,
      }
    }
    if (p.kind === 'live' && p.key) {
      o.live = { key: p.key, name: p.name || '', group: p.group || '', logo: p.logo || '' }
    }
  }

  let optimisticTimer: number | null = null
  function clearOptimistic() {
    optimistic.value = null
    if (optimisticTimer !== null) {
      clearTimeout(optimisticTimer)
      optimisticTimer = null
    }
  }
  function armOptimisticTimeout() {
    if (optimisticTimer !== null) clearTimeout(optimisticTimer)
    optimisticTimer = window.setTimeout(() => {
      optimisticTimer = null
      if (!optimistic.value) return
      // SSE 丢帧/断流兜底：拉一次真值并放弃乐观显示。
      clearOptimistic()
      void loadState()
      void loadQueue()
    }, 6000)
  }
  function noteIntentReply(r: api.QueueActionReply | null) {
    if (!r) {
      clearOptimistic()
      return
    }
    if (r.seq && optimistic.value) {
      optimistic.value.seq = Math.max(optimistic.value.seq, r.seq)
    }
    applyPredicted(r.predicted)
    // SSE 可能比 HTTP 响应先到：响应回来时如果服务端已经执行到这一批，直接收尾。
    const applied = state.value?.intent_seq ?? 0
    if (optimistic.value && optimistic.value.seq > 0 && applied >= optimistic.value.seq) {
      clearOptimistic()
      return
    }
    armOptimisticTimeout()
  }
  async function sendIntent(fn: () => Promise<api.QueueActionReply>): Promise<api.QueueActionReply | null> {
    try {
      const r = await fn()
      noteIntentReply(r)
      return r
    } catch (e) {
      error.value = (e as Error).message
      clearOptimistic()
      return null
    }
  }

  watch(
    () => state.value?.intent_seq,
    (seq) => {
      if (seq == null) return
      const o = optimistic.value
      if (o && o.seq > 0 && seq >= o.seq) clearOptimistic()
    },
  )

  const pendingNavLabel = computed(() => {
    const o = optimistic.value
    if (!o) return ''
    if (o.kind === 'play') return '正在播放…'
    if (o.kind === 'live') return '换台中…'
    if (o.jump != null) return `切换中 · 第 ${o.jump + 1} 首`
    if (o.delta > 0) return `切换中 · +${o.delta}`
    if (o.delta < 0) return `切换中 · ${o.delta}`
    return '切换中…'
  })

  const actions = {
    toggle: () => whenIdle(() => (playing.value ? act('暂停', () => api.pause(speakerId.value)) : act('继续', () => api.resume(speakerId.value)))),
    play: () => whenIdle(() => act('继续', () => api.resume(speakerId.value))),
    pause: () => whenIdle(() => act('暂停', () => api.pause(speakerId.value))),
    stop: () => whenIdle(() => act('停止', () => api.stop(speakerId.value))),
    next: () => {
      if (isLive.value) bumpLive(1)
      else bumpNav(1)
      return sendIntent(() => api.next(speakerId.value))
    },
    prev: () => {
      if (isLive.value) bumpLive(-1)
      else bumpNav(-1)
      return sendIntent(() => api.prev(speakerId.value))
    },
    jump: (i: number) => {
      bumpNav(0, i)
      return sendIntent(() => api.jump(i, speakerId.value))
    },
    seekTo: (ms: number) => {
      if (busy.value || optimistic.value) return null
      // 先钳进可播区间（试听曲拖到片段外只会白等），再本地跳——服务端也会钳一次
      const start = trialStartMs.value
      const end = playableEndMs.value
      let target = Math.max(0, ms)
      if (end > 0) {
        if (target < start) target = start
        if (end > 1000 && target > end - 1000) target = end - 1000
      }
      posBase = target
      posAt = Date.now()
      return act('跳转', () => api.seek(target, speakerId.value))
    },
    setVolume: (v: number) => {
      return act('', () => api.setVolume(v, speakerId.value), { resync: false })
    },
    toggleMute: () => act('静音', () => api.setMute(!muted.value, speakerId.value), { resync: false }),
    setRepeat: (r: 'none' | 'list' | 'single') => act('循环模式', () => api.setMode({ repeat: r }, speakerId.value)),
    toggleShuffle: () => act('随机', () => api.setMode({ shuffle: !shuffle.value }, speakerId.value)),
    /**
     * 循环模式四态循环，和旧版按钮一致：
     * 列表循环 → 单曲循环 → 随机（列表+随机） → 不循环 → 列表循环
     */
    cycleMode: () => {
      // 心动模式在 UI 上是「播放模式」的一种：点模式图标就是退出心动，
      // 并回到列表循环（和官方客户端一致）。不进循环列表——进入心动仍然
      // 走首页的「心动模式」入口或播放页的专用按钮。
      if (hotmode.value?.on) {
        return act('播放模式', async () => {
          await api.hotmodeStop(speakerId.value)
          return api.setMode({ repeat: 'list', shuffle: false }, speakerId.value)
        })
      }
      const next =
        shuffle.value && repeat.value === 'list'
          ? { repeat: 'none' as const, shuffle: false }
          : repeat.value === 'none'
            ? { repeat: 'list' as const, shuffle: false }
            : repeat.value === 'single'
              ? { repeat: 'list' as const, shuffle: true }
              : { repeat: 'single' as const, shuffle: false }
      return act('播放模式', () => api.setMode(next, speakerId.value))
    },
    toggleLike: () => {
      const t = current.value
      if (!t) return Promise.resolve(null)
      return act('红心', () => api.setLike(t.id, !liked.value, speakerId.value), { resync: false })
    },
    playSource: (src: api.PlaySource) => {
      optimistic.value = {
        kind: 'play', seq: optimistic.value?.seq ?? 0, delta: 0,
        track: null, live: null, at: Date.now(),
      }
      armOptimisticTimeout()
      return sendIntent(() => api.play(src, speakerId.value))
    },
    enqueueSource: (src: api.PlaySource, nextNow = false) => act('加入播放队列', () => api.enqueue(src, nextNow, speakerId.value)),
    startHotmode: (seed: 'current' | 'liked' | string) => act('心动模式', () => api.hotmode(seed, speakerId.value)),
    stopHotmode: () => act('退出心动模式', () => api.hotmodeStop(speakerId.value)),
    removeAt: (i: number) => act('删除', () => api.removeTrack(i, speakerId.value)),
    clear: () => act('清空播放队列', () => api.clearQueue(speakerId.value)),
    moveTo: (from: number, to: number) => act('排序', () => api.moveTrack(from, to, speakerId.value)),
    setAlarmVolume: (v: number) => act('闹钟音量', () => api.setAlarmVolume(v, speakerId.value), { resync: false }),

    // ---- 电视直播 ----
    // 直播动作完成后不 resync 音乐队列（服务端已把队列清空），只拉一次 state 让
    // mode/live 立刻回来；loadLive 会顺带把 state 也刷新。
    loadLive: async () => {
      await loadLiveChannels()
      await loadState()
    },
    playLive: async (key: string, line?: number) => {
      liveError.value = ''
      bumpLive(0, key)
      const r = await sendIntent(() => api.livePlay(key, line, speakerId.value))
      await loadState()
      return r
    },
    stopLive: async () => {
      if (busy.value) return null
      await act('停止直播', () => api.liveStop(speakerId.value), { resync: false })
      await loadState()
    },
    switchLiveLine: async (line: number) => {
      if (busy.value) return null
      const r = await act('换线', () => api.liveLine(line, live.value?.key, speakerId.value), { resync: false })
      await loadState()
      return r
    },
    refreshLive: async () => {
      liveError.value = ''
      try {
        const r = await api.liveRefresh()
        if (r.warning) liveError.value = r.warning
      } catch (e) {
        liveError.value = (e as Error).message
      }
      await loadLiveChannels()
      await loadState()
    },
  }

  // ---- SSE ----

  let es: EventSource | null = null
  let pollTimer: number | null = null

  function start() {
    ensureClock()
    // 首次加载期间 speakerId 会被填上，别让下面那个 watch 再刷一遍
    booting = true
    refreshAll().finally(() => {
      booting = false
    })
    connect()
  }

  function connect() {
    if (es) es.close()
    es = new EventSource('/api/events')
    es.onopen = () => {
      online.value = true
      if (pollTimer !== null) {
        clearInterval(pollTimer)
        pollTimer = null
      }
    }
    es.onerror = () => {
      online.value = false
      // EventSource 会自动重连；这里只补一个低频轮询兜底，避免长时间黑在这
      if (pollTimer === null) {
        pollTimer = window.setInterval(() => loadState(), 5000)
      }
    }
    es.addEventListener('state', (ev: MessageEvent) => {
      try {
        applyState(JSON.parse(ev.data) as StatePayload)
      } catch {
        /* 帧坏了就等下一帧 */
      }
    })
    es.addEventListener('lyric', (ev: MessageEvent) => {
      try {
        const p = JSON.parse(ev.data) as LyricPayload & { speaker?: string }
        if (!p.speaker || p.speaker === speakerId.value) {
          // 只换当前行，整首 lines 由 loadLyric(full) 提供
          lyric.value = { ...lyric.value, ...p, lines: lyric.value?.lines } as LyricPayload
        }
      } catch {
        /* ignore */
      }
    })
  }

  function stop() {
    if (es) es.close()
    es = null
    if (pollTimer !== null) clearInterval(pollTimer)
    if (clock !== null) clearInterval(clock)
    clock = null
  }

  let booting = false
  watch(speakerId, (id) => {
    localStorage.setItem(SPEAKER_KEY, id)
    if (booting) return
    state.value = perSpeaker[id] || null
    if (state.value) rememberPosition(state.value.queue)
    queue.value = null
    lyric.value = null
    refreshAll()
  })

  // 换曲时重新拉整首歌词（SSE 的 lyric 帧只带当前行，lines 必须走 /api/lyric?full=1）。
  // booting 期间 refreshAll 自己会拉一次，跳过避免重复请求。
  watch(
    () => state.value?.queue.current?.id,
    (id, old) => {
      if (!id || id === old || booting) return
      loadLyric(true)
    },
  )

  return {
    // 状态
    speakers,
    speakerId,
    state,
    queue,
    lyric,
    account,
    online,
    busy,
    error,
    perSpeaker,
    // 派生
    playing,
    positionMs,
    durationMs,
    unreachable,
    queueTotal,
    current,
    trialStartMs,
    playableEndMs,
    isTrial,
    volume,
    muted,
    repeat,
    shuffle,
    liked,
    hotmode,
    device,
    playError,
    hasQueue,
    // 电视直播
    mode,
    isLive,
    isDlna,
    dlna,
    live,
    livePlaying,
    liveTrack,
    liveProgram,
    liveGroups,
    liveMeta,
    liveLoading,
    liveError,
    // 外部内容
    isExternal,
    external,
    optimistic,
    pendingNavLabel,
    // 方法
    start,
    stop,
    refreshAll,
    loadSpeakers,
    loadQueue,
    loadLyric,
    loadState,
    loadAccount,
    actions,
  }
}

// reactive() 让模板里直接写 player.error 而不是 player.error.value；
// 里面的 ref 会被自动解包，赋值也直接落到 .value 上。
export const player = reactive(createPlayerStore())
export type PlayerStore = typeof player
