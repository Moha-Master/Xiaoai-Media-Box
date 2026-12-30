// 与 Go 服务端对齐的类型。字段名以 internal/{queue,netease,app} 的 json tag 为准，
// 改服务端契约时这里要同步（HA 集成也在消费同一批字段）。

export interface Track {
  id: number
  name: string
  artists: string
  album: string
  cover: string
  /** 原曲总时长（试听曲也保持原曲长度；可播区间看 trial_* 字段） */
  duration_ms: number
  /** 试听片段起点（原曲时间轴毫秒）；缺省 0 = 从头 */
  trial_start_ms?: number
  /** 试听片段终点（原曲时间轴毫秒）；缺省/0 = 全曲可播 */
  trial_end_ms?: number
}

export type RepeatMode = 'none' | 'list' | 'single'

export interface QueueView {
  source: string
  /** 展示用标签：开着随机时报 "shuffle" */
  loop: RepeatMode | 'shuffle'
  /** 真实循环语义，与 shuffle 正交 */
  repeat: RepeatMode
  shuffle: boolean
  playing: boolean
  index: number
  total: number
  liked: boolean
  position_ms: number
  duration_ms: number
  /**
   * 设备不可达（推送静默超时）。为 true 时 playing / position_ms 都是
   * **冻结的最后真值**，界面应显示「未知」而不是「已暂停 + 某个进度」。
   */
  unreachable?: boolean
  current?: Track
  upcoming?: Track[]
}

export interface QueueFull extends QueueView {
  tracks: Track[]
}

export interface HotmodeState {
  on: boolean
  fails: number
  /** 累计续杯（重推）次数 */
  extended: number
  below: number
  /** 停止原因（手动停止 / 连续失败 / 已切换来源）；on=true 时为空 */
  stop_reason?: string
}

export interface PersistState {
  path: string
  had_queue: boolean
  saved_at?: number
}

export interface DeviceState {
  audio_id: string
  status: string
  playing: boolean
  position_ms: number
  duration_ms: number
  volume: number
  loop_type: number | string
  media_type: string
  global_id: number
  track_id: number
  last_ok: boolean
  poll_sec: number
  window_pull?: boolean
  source?: string
  audio_type?: string
  overlay?: boolean
  loadmore?: string
}

export interface ExternalState {
  active: boolean
  source: string
  label: string
  audio_id?: string
  audio_type?: string
  playing: boolean
  status: number
}

/** mode=dlna 时的投屏信息（服务端 dlna 块，绝不含带签名的完整 URL） */
export interface DLNAState {
  active: boolean
  source: 'dlna'
  title: string
  /** 只给主机名:端口，完整 URL 不下发 */
  uri_host: string
  /** 转码模式（bounded/unbounded）；服务端直连模式（dlna.relay=false）没有转码，缺省 */
  mode?: string
  started_at: number
  playing: boolean
  paused: boolean
  position_ms?: number
  duration_ms?: number
}

/** 起播失败：下发之后设备始终没报出对应的 audio_id（见服务端 startack.go） */
export interface PlayError {
  song_id: number
  label: string
  at: number
  reason: string
}

export interface PollState {
  mode?: string
  probe_sec?: number
  burst_sec?: number
  rounds?: number
  pending?: number
  reason?: string
  last_ok?: boolean
  last_error?: string
  [k: string]: unknown
}

/** /api/state 与 SSE 的 `event: state` 帧共用同一个载荷 */
export interface StatePayload {
  ok: boolean
  speaker: string
  queue: QueueView
  poll?: PollState
  hotmode?: HotmodeState
  volume: number
  muted: boolean
  persist?: PersistState
  alarm_volume?: number
  device?: DeviceState
  /** 设备不可达（推送静默超时）：整个播放器冻结，读数按「未知」显示 */
  unreachable?: boolean
  /** 起播失败：下发后设备一直没认领这首歌（不推进队列、不写播放记录） */
  play_error?: PlayError
  /** 播放来源：music（默认）、live、dlna 或 external。缺省按 music 处理（旧帧兼容） */
  mode?: 'music' | 'live' | 'dlna' | 'external'
  /** mode=live 时的在播频道信息 */
  live?: LiveState
  /** mode=dlna 时的投屏信息 */
  dlna?: DLNAState
  /** mode=external 时的外部内容信息 */
  external?: ExternalState
  /** 已执行的设备命令批次序号：前端乐观显示的对账锚点 */
  intent_seq?: number
}

/** Intent Queue 返回的「最终落点」预测（不解析媒体，只给展示用元数据） */
export interface PredictedTarget {
  kind: 'nav' | 'play' | 'live'
  index?: number
  song_id?: number
  name?: string
  artists?: string
  album?: string
  cover?: string
  duration_ms?: number
  trial_start_ms?: number
  trial_end_ms?: number
  stopped?: boolean
  shuffle?: boolean
  delta?: number
  empty?: boolean
  key?: string
  group?: string
  logo?: string
}

export interface LyricLine {
  t_ms: number
  text: string
}

/** 电视直播：单条节目（now/next 与全天列表都用它，时间取服务器本地墙钟毫秒） */
export interface LiveProgram {
  title: string
  start_ms: number
  stop_ms: number
}

export interface LiveProgramBlock {
  now?: LiveProgram
  next?: LiveProgram
}

/** /api/live/channels 里的频道项 */
export interface LiveChannel {
  key: string
  name: string
  group: string
  sub: string
  logo: string
  lines: number
  program?: LiveProgramBlock
}

export interface LiveGroup {
  name: string
  channels: LiveChannel[]
}

/** 订阅快照概览 */
export interface LiveMeta {
  channels: number
  groups: number
  epg_ok: boolean
  at: number
  err?: string
  loaded: boolean
}

/** 直播会话状态（增强壳上报；原厂壳只有 playing / stopped） */
export type LiveStreamState = 'playing' | 'switching' | 'backoff' | 'paused' | 'stopped' | ''

/** 直播故障原因（fault=true 时有意义） */
export type LiveFaultReason = 'source_failed' | 'all_lines_failed' | 'halted' | ''

/** state 帧与 /api/live/play 回执里的在播频道 */
export interface LiveState {
  key: string
  name: string
  group: string
  sub: string
  logo: string
  line: number
  lines: number
  started_at: number
  playing: boolean
  /** 线路故障标记：换线中 / 全部失败 / 已暂停 / 已停止 时为真 */
  fault: boolean
  fault_reason: LiveFaultReason
  /** 自动换线累计次数（设备侧，本次在播周期） */
  line_switches: number
  /** 最近一次自动换线的 unix 秒；0 = 从未 */
  last_switch_at: number
  /** 设备侧增强壳上报的直播状态；原厂壳为空或 playing/stopped */
  state: LiveStreamState
  /** 本轮故障里已试过且失败的线路下标 */
  lines_tried: number[]
  /** 展示口径（服务端配置）：频道优先 / 节目优先 */
  display?: 'channel' | 'program'
  /** 服务端派生的播放器元数据（三行都按 display 口径算好，WebUI/HA 共用） */
  media?: { title: string; artist: string; album: string }
  /** 当前频道在其分组里的下标与分组总频道数（换台按钮据此启停） */
  group_index?: number
  group_total?: number
  program?: LiveProgramBlock
}

export interface LiveChannelsResp {
  ok: boolean
  groups: LiveGroup[]
  meta: LiveMeta
  playing?: LiveState
}

export interface LiveEpgResp {
  ok: boolean
  key: string
  day: string
  programs: LiveProgram[]
}

export interface LyricSnapshot {
  song_id: number
  line: string
  next_line?: string
  index: number
  total: number
  position_ms: number
}

export interface LyricPayload {
  ok: boolean
  speaker?: string
  lyric: LyricSnapshot
  lines?: LyricLine[]
}

export interface Playlist {
  id: number
  name: string
  cover: string
  track_count: number
  play_count: number
}

// ---- B1 新端点（字段名以 8088 实测为准）----

export interface RecommendPlaylist {
  id: number
  name: string
  pic_url: string
  play_count: number
  track_count: number
  copywriter: string
}

export type RecommendSource = 'recommend' | 'personalized'

export interface ToplistItem {
  id: number
  name: string
  cover_url: string
  play_count: number
  type: string
}

export interface NewAlbum {
  id: number
  name: string
  pic_url: string
  artist: string
}

/**
 * 歌手详情页头信息（GET /api/artist/{id}）。
 * 字段与后端 netease.ArtistInfo 一一对应，改动要同时看那边。
 */
export interface ArtistInfo {
  id: number
  name: string
  pic_url: string
  alias?: string[]
  desc?: string
  music_size: number
  album_size: number
}

/** 歌手页响应：tracks 是热门曲目（与歌单/专辑同形，曲目表可直接复用），
 *  albums 复用 NewAlbum 形状，点击跳 kind=album */
export interface ArtistReply {
  ok: boolean
  artist: ArtistInfo
  tracks: Track[]
  albums: NewAlbum[]
}

export interface ArtistSongsReply {
  ok: boolean
  tracks: Track[]
  /** 上游还有更多（决定「加载更多」按钮是否继续出现） */
  more: boolean
  offset: number
}

export interface SearchPlaylist {
  id: number
  name: string
  cover_url: string
  play_count: number
  track_count: number
}

export interface SearchArtist {
  id: number
  name: string
  pic_url: string
  alias?: string[]
  music_size: number
  album_size: number
}

export interface SearchAlbum {
  id: number
  name: string
  artist?: string
  pic_url: string
  songs_count?: number
}

/** /api/search 带 type 时三个键恒在，非当前类型为 null */
export interface SearchAllReply {
  ok: boolean
  type: string
  tracks?: Track[]
  playlists: SearchPlaylist[] | null
  artists: SearchArtist[] | null
  albums: SearchAlbum[] | null
}

export interface Speaker {
  id: string
  name: string
  /** 设备固件：stock | enhanced（仅展示用） */
  runtime?: string
  control: string
  status_mode?: string
  /** 设备不可达（推送静默超时）：此时 playing/current 都是最后已知值 */
  unreachable?: boolean
  volume: number
  muted: boolean
  playing?: boolean
  status?: string
  current?: string
  queue_index?: number
  queue_total?: number
  /** 直播态摘要（nil = 这台在放音乐/空闲）；侧栏副标题优先显示它 */
  live?: LiveState
  /** 投屏摘要（mode=dlna 时才有） */
  dlna?: DLNAState
  /** 外部内容摘要（nil = 未检测到外部播放）；侧栏副标题次优先显示它 */
  external?: ExternalState
}

export interface Account {
  uid: number
  nickname: string
}

export interface SpeakerConfig {
  id: string
  name: string
  /** 设备固件：stock（原厂，默认）| enhanced（增强，自研 mediaplayer） */
  runtime?: 'stock' | 'enhanced' | string
  control: 'cloud' | 'ssh' | 'noop' | string
  status_mode?: 'cloud' | 'push' | 'ssh' | 'none' | string
  device_id?: string
  ssh_host?: string
  /** SSH 登录用户，默认 root；地址里写 user@host 时以地址为准 */
  ssh_user?: string
  /** 已废弃：私钥改为加密凭据（ssh.json），保留字段仅为读取老配置 */
  ssh_key?: string
  ubus_timeout?: number
  media?: string
  play_type?: number
  use_window?: boolean
  status_poll?: number
  poll_burst?: number
  poll_rounds?: number
  poll_drift_ms?: number
  /** 以下四项只在 status_mode='push' 有意义：服务端判定用的 daemon 节奏期望值，
   *  必须与音箱上 /data/etc/state_reporter.conf 一致 */
  report_interval?: number
  report_hb_play?: number
  report_hb_idle?: number
  report_seek_tol_ms?: number
}

export interface XiaomiConfig {
  user?: string
  password?: string
  device_id?: string
  token_file?: string
  key_file?: string
}

export interface AppConfig {
  listen: string
  public_base: string
  cookie_file: string
  cookie_key_file?: string
  /** 中继转码参数（全部中继共用：DLNA 投屏 /dm/、直播与网易云 /sr/）；保存即热生效 */
  relay?: RelayConfig
  quality: string
  /** 取直链时声明的客户端身份：pc-client / android / ios / web */
  netease_identity?: string
  window: number
  loop: string
  stream_mode: string
  hotmode_extend_below: number
  hotmode_extend_max_fail: number
  queue_persist: boolean
  scrobble?: boolean
  scrobble_min_seconds: number
  xiaomi?: XiaomiConfig
  speakers: SpeakerConfig[]
  live?: LiveConfig
  dlna?: DLNAConfig
}

/** DLNA 投屏（电视投屏）配置块（对应 Go config.DLNAConfig；整块可缺省 = 启用）。
 *  只有 SSDP 绑定（enabled / advertise_ip）需要重启生效；转码参数在顶层 relay 块。 */
export interface DLNAConfig {
  /** false = 不监听 SSDP/SOAP、不转码 */
  enabled?: boolean
  /** SSDP 广播与媒体分片用的局域网 IP；空 = 自动探测；不要填回环地址 */
  advertise_ip?: string
  /** 投屏内容经服务端转码：true/缺省=ffmpeg 转 audio-only（防设备 OOM），false=设备直连原始 URL（性能充裕的设备用） */
  relay?: boolean
}

/** 中继转码参数（对应 Go config.RelayConfig；保存即热生效，在播流不受影响）。
 *  旧配置这些参数在 dlna 块，服务端 Normalize 自动迁移。 */
export interface RelayConfig {
  /** auto=按 URL 判定（.m3u8/.ts 无界，其余有界）；bounded/unbounded 强制 */
  mode?: string
  /** 有界流转码保险丝（秒，ffmpeg -t）；0 = 86400（24h）。不要调小，长视频会被截断 */
  max_seconds?: number
  /** HLS 分片长度（秒），默认 6 */
  segment_seconds?: number
  /** HLS 滚动窗口保留分片数（无界流），默认 20 */
  window_size?: number
  /** ffmpeg 可执行路径，空 = /usr/bin/ffmpeg */
  ffmpeg?: string
  /** 允许拉局域网/私网上游（投本地 NAS 内容需要）；回环/链路本地/组播永远禁止 */
  allow_private_upstream?: boolean
}

/** 电视直播配置块（对应 Go config.LiveConfig） */
export interface LiveConfig {
  subscriptions?: LiveSubscription[]
  refresh_minutes?: number
  /** 播放器信息展示口径：channel=频道优先（缺省），program=节目优先；服务端持久设置 */
  display?: 'channel' | 'program'
  /** 服务端中继转码：true/缺省=ffmpeg 转 audio-only 送音箱（防设备 OOM），false=设备直连源站 */
  relay?: boolean
}

export interface LiveSubscription {
  name: string
  url: string
}

export interface XiaomiDevice {
  device_id: string
  name: string
  hardware: string
  presence: string
  miot_did: string
}

export interface XiaomiAuthStatus {
  ok: boolean
  logged_in: boolean
  user_id?: string
  device_id?: string
  updated_at?: number
  token_file: string
}

export interface XiaomiQRStart {
  ok: boolean
  session_id: string
  login_url: string
  qr: string
  timeout: number
}

export interface XiaomiQRCheck {
  ok: boolean
  status: 'waiting' | 'authorized' | 'expired' | 'failed'
  user_id?: string
  error?: string
}


// ---------- 首次启动配置向导（/api/setup/*）----------

/** GET /api/setup/state：是否已初始化、建议填入的地址、两个账号的登录态 */
export interface SetupState {
  ok: boolean
  initialized: boolean
  work_dir: string
  config_path: string
  listen: string
  public_base: string
  /** 从「浏览器此刻访问的地址」推出的 public_base，通常就是正确答案 */
  suggested_public_base: string
  /** 服务端当前配置（speakers 已清空，音频/窗口等默认值可参考） */
  defaults: AppConfig
  ncm_logged_in: boolean
  xiaomi_logged_in: boolean
}

export interface SetupProbeReply {
  ok: boolean
  available?: boolean
  /** 端口被占 / 格式错误时的原因 */
  error?: string
  /** 是否正是当前服务正在使用的端口（此时"绑不上"是正常的） */
  current?: boolean
  hint?: string
}

export interface SetupFinishReply {
  ok: boolean
  /** 写入的配置文件路径 */
  saved: string
  /** 最终生效的监听地址（端口可能变了，前端要据此跳转） */
  listen: string
  restarting: boolean
}

// ---------- SSH 凭据（/api/admin/ssh/*）----------

/** 只返回脱敏信息：私钥与密码永远不会回到浏览器 */
export interface SSHCredentialPublic {
  type: 'key' | 'password' | string
  username?: string
  has_passphrase: boolean
  updated_at?: number
}

export interface SSHCredentialListReply {
  ok: boolean
  path: string
  credentials: Record<string, SSHCredentialPublic>
}

export interface SSHTestReply {
  ok: boolean
  error?: string
  output?: string
  message?: string
}

// ---------- 访问密码（/api/auth/*）----------

export interface AuthStatus {
  ok: boolean
  /** auth.json 里是否已有密码 */
  password_set: boolean
  /** 本次请求是否已通过（cookie / Bearer / -no-password） */
  authenticated: boolean
  /** 启动时带了 -no-password */
  no_password: boolean
}
