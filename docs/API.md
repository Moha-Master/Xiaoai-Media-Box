## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 内置播放器 WebUI（见上） |
| GET | `/healthz` | 存活 + `version`/`api` + 登录状态 + 播放器类型 |
| GET | `/api/state` | 队列视图（当前曲、位置、接下来 5 首、`loop`/`repeat`/`shuffle`/`liked`）+ 顶层 `volume`/`muted`/`poll`；有设备状态时附带 `device` 段（含能力位 `window_pull` 与壳侧诊断字段 `source`/`audio_type`/`overlay`/`loadmore`）；`mode` 三态 `music`/`live`/`external`，另两个来源各带同名的元数据块（见下方两节）；设备无法访问时 `unreachable=true`（推送静默超时，或轮询连续 3 次探测失败；此时队列视图冻结、`playing=false`）；TTS/播报进行中时顶层 `overlay=true`（见「TTS 覆盖层」一节）；下发后设备迟迟不认领当前曲时 `play_error={song_id,label,at,reason}` |
| GET | `/api/queue` | **完整队列**（`tracks[]` + 当前下标），WebUI / HA 浏览用。曲目上的 `trial_start_ms`/`trial_end_ms` 是**上次解析**到的可播区间（VIP 曲在无畅听权益时只有片段）；权益/版权变化后由这首歌下次进入窗口时刷新，正在播的那首需重新起播 |
| POST | `/api/queue/remove` | 删除第 N 首：`{"index":5}`；`{"all":true}` = 清空并停止。播放中**不打断当前曲**：只标脏，推送模式在曲尾换窗、轮询模式等设备换歌后同步；暂停中只记标记、等 `/api/resume` 再同步（**不会突然出声**） |
| POST | `/api/queue/move` | 重排：`{"from":8,"to":2}`（`to` 是移动后的下标）。当前曲身份不变，设备侧同步规则同上 |
| GET | `/api/device` | 设备真相 + 队列摘要（`probe` / `audio_id` / `position_ms` / `last_error`） |
| GET | `/api/device/window?speaker=&after=&n=` | **设备主动拉下一批曲目**（增强壳 `window_pull=true` 用）：`after` 是设备当前列表最后一项的 `audio_id`，**必须等于其 `url` 里 `/s/<id>` 的网易云 song id**；`n` 缺省跟随 `window`（最多 100）。Bearer 鉴权（不接受 `?token=`）。响应 `{ok,speaker,items[],has_more,reason}`；`reason` 为空表示成功，`empty` / `unknown_after` / `queue_end` / `busy` 时 `items:[]` 且 HTTP 仍 200（只有 `busy` 带 `has_more:true`） |
| GET | `/api/device/live-sources?speaker=&key=` | **增强壳拉取直播最新线路**：设备自动换线触发时调用，返回当前订阅快照里该频道的最新线路列表 `{ok,key,lines[]}`。Bearer 鉴权（不接受 `?token=`）；当前未开播该频道返回 409，频道已不在快照返回 404 |
| GET | `/api/search?q=&limit=&type=` | 搜索（不建队列）。`type=song`（默认，响应与旧版逐字节兼容）/ `playlist` / `artist` / `album` |
| GET | `/api/search/hot` | 热搜词（只读） |
| GET | `/api/recommend/playlists` | 推荐歌单：登录态个性化（`source=recommend`），未登录自动降级热门个性化（`source=personalized`） |
| GET | `/api/toplist` | 官方排行榜列表（65 个榜单，带封面）；榜单即特殊歌单 id，曲目用 `/api/playlist/{id}` 拉 |
| GET | `/api/newalbums` | 新碟上架（12 张） |
| GET | `/api/fm` | 私人 FM 一批曲目（只读；未登录/失败返回空列表，不报错） |
| GET | `/api/palette/{songId}` | 封面取色 `{vibrant,dark,muted}`（沉浸播放页背景）；下载自动加 `?param=400y400` 缩略，失败回默认蓝 + `fallback:true` |
| GET | `/api/playlist/{id}` | 拉歌单曲目（不建队列） |
| GET | `/api/album/{id}` | 拉专辑曲目（不建队列；WebUI 点专辑先浏览再决定播放） |
| GET | `/api/daily` | 每日推荐曲目列表（只读，不触发播放） |
| GET | `/api/user/playlists` | 我的歌单列表（只读，WebUI 侧栏 / HA 浏览树用） |
| GET | `/api/account` | 账号信息 |
| POST | `/api/play` | 建队列并播放，body 五选一：`{"query"}` `{"playlist_id"}` `{"album_id"}` `{"song_ids":[]}` `{"daily":true}` |
| POST | `/api/tts` | **TTS/播报覆盖层**：body `{"url":"http(s)://…","duration_ms":8000}`（`speaker` 可省略/走 query）。设备以覆盖层方式播报该音频，**音乐队列不动**，播完自动回原曲原位置（见「TTS 覆盖层」一节）。Bearer/会话鉴权，**不接受 `?token=`** |
| POST | `/api/enqueue` | 加歌但**不打断当前曲**：body 同 `/api/play`，`"next":true` 插到当前曲后面，否则加到队尾。队列立即生效，设备侧窗口在曲尾（推送模式）或设备换歌（轮询模式）时重建 |
| POST | `/api/hotmode` | **心动模式**：`{"seed":"current"\|"liked"\|<歌曲id>}`，拉一批推荐**替换**当前队列并从种子开始播；之后无限续杯（见下） |
| POST | `/api/hotmode/stop` | 退出心动模式（回到普通列表播放）；停止原因会写进 `/api/state` 的 `hotmode.stop_reason` |
| POST | `/api/jump` | 跳到队列第 N 首：`{"index":0}` |
| POST | `/api/next` `/api/prev` | 切歌 |
| POST | `/api/pause` `/api/resume` `/api/stop` | 传输控制 |
| POST | `/api/seek` | 拖进度：`{"position_ms":60000}`（设备 `player_set_positon`，单位毫秒）。连发目标按时间窗口（静默 120ms / 最长 350ms）合并，只执行最后落点 |
| POST | `/api/loop` | 旧接口：`{"mode":"list"}` / `single` / `shuffle` / `none`（`shuffle` 等价于 list + 随机） |
| POST | `/api/mode` | **播放模式（HA 用）**：`{"repeat":"off"\|"all"\|"one", "shuffle":true\|false}`，两个字段可分别省略 |
| POST | `/api/volume` | `{"value":30}` 或 `{"delta":5}`。高频拖动按时间窗口（静默 200ms / 最长 500ms）合并，只下发最后目标 |
| POST | `/api/mute` | `{"value":true\|false}`，省略 `value` 则取反。设备无独立 mute 接口 → 音量置 0 + 记住原值 |
| GET | `/api/alarm_volume` | **闹钟音量**（0-100，云端 ubus）。与播放音量互不影响 |
| POST | `/api/alarm_volume` | 设闹钟音量：`{"value":40}` |
| POST | `/api/like` | 红心：`{"song_id":186016,"like":true}`；两个字段都可省略（默认当前曲 + 取反） |
| GET | `/api/events` | **SSE 实时流**：`event: state` / `event: lyric`，都是完整快照；`?speaker=living` 只要一台。HA 集成靠它，不再定时轮询 |
| GET | `/api/lyric` | 当前曲**正在唱的那一行**：`{"lyric":{"line","next_line","index","total","position_ms","song_id"}}`；`?full=1` 附上整首 `lines[]` |
| POST | `/api/login/cookie` | `{"cookie":"MUSIC_U=..."}` 手动登录 |
| GET | `/api/login/qr` | 返回二维码 PNG，`X-Unikey` 头带 unikey |
| GET | `/api/login/qr/check?key=` | 轮询扫码：800 过期 / 801 待扫 / 802 待确认 / 803 成功 |
| POST | `/api/logout` | **网易云登出**：清空持久化 Cookie 并清空红心缓存 |
| GET | `/api/admin/config` | **管理面**：读磁盘上的配置（凭据脱敏）+ `pending_changes`（已写盘但需重启才生效的项）+ `backups` + `runtime` |
| PUT | `/api/admin/config` | 合并写配置：从磁盘现值出发按字段覆盖，`Normalize` + 校验（未知键、重复 speaker id、非法枚举一律 400）；写前自动备份；响应给出 `changed` / `speakers_changed` / `requires_restart` / `missing_ssh_credentials`（非空表示这些 ssh 音箱还缺凭据，重启会直接失败） |
| GET | `/api/admin/backups` | 列出当前配置文件的备份（新到旧） |
| POST | `/api/admin/config/restore` | 回滚到某份备份：`{"name":"config-20260101-120000.json"}` |
| POST | `/api/admin/restart` | **原地重启**（`syscall.Exec`，pid 不变、systemd 无感）：先取消 ctx 让各 session 落盘队列快照，再替换进程 |
| GET | `/api/admin/logs?n=200` | 最近的日志行（内存环形缓冲，最多 500 行） |
| GET | `/api/admin/netease/rights` | 查询网易云「看广告免费听」权益：返回 `remaining_ms`（剩余毫秒）、`title`、`action_title`、`status`、`upper_limit`、`fetched_at`；纯查询不领取，失败回 502 |
| GET | `/api/admin/auth/xiaomi/status` | 查询小米云端登录状态与绑定设备 ID |
| POST | `/api/admin/auth/xiaomi/logout` | 清除小米登录凭据 |
| POST | `/api/admin/auth/xiaomi/qr` | 发起小米账号扫码/链接授权（返回 `login_url` 与二维码 PNG base64） |
| GET | `/api/admin/auth/xiaomi/qr/check` | 轮询小米授权结果（`waiting` / `authorized` / `expired` / `failed`） |
| GET | `/api/admin/auth/xiaomi/devices` | 获取当前小米账号名下所有小爱音箱列表及在线状态 |
| POST | `/api/admin/auth/xiaomi/check` | 小米凭据体检（强制 passToken 续期并测试拉取设备） |
| GET | `/s/{songId}` | **设备取流入口**：现取网易云直链 → 302 / 代理 |

### 窗口续页：`GET /api/device/window`（第二批壳侧契约）

服务端持有完整队列，设备手里只有一个窗口（`window`，默认 20）。有拉取能力的增强壳在状态上报里带
`window_pull: true`，此时服务端**不再自动续推**，只在起播 / next/prev/jump / 队列编辑时下发一次整窗；
设备播到窗口尾部时主动来拉。没有该能力位（原厂机、老壳）时保持旧行为：服务端在窗口最后一首
刚起播、或绕回窗口开头时重推。两批可以独立上线/回滚。

**设备侧启用条件（缺了会静默失效，2026-12-08 踩过）**：`window_pull` 是壳里硬编码的能力位，
**上报它不等于会拉取**。壳的拉取地址来自 `/data/etc/mediaplayer_shell.conf`：

```ini
# 值不要加引号：report_init()/loadmore_init() 是手写 C 解析，trim() 只去空白不去引号。
# 与 /data/etc/state_reporter.conf 那套 sh `url="..."` 写法不通用，别照抄。
report_url=http://192.168.1.122:8907/api/device/state?speaker=living
report_token=<访问密码>
# window_url 可省略：缺省从 report_url 派生（只把 path 换成 /api/device/window，保留 query）
window_url=http://192.168.1.122:8907/api/device/window?speaker=living
hb_play=10
hb_idle=15
seek_tol=8000
```

没有这份 conf 时 `loadmore_init()` 拿不到 url → `http_ok=0` → `LM_SERVER` 降级成 `LM_NONE`，
而 `window_pull: 1` 照样上报。于是服务端以为设备会自己拉而彻底不推，设备又拉不动 →
**现象是长队列只播头 20 首循环、日志里一条错误都没有**。排障判据看 `device.loadmore`：
自有音乐窗口下应为 `server`，出现 `none` 就是 conf 缺失或写错，不是服务端路由的问题。
同一份 conf 也决定壳的内置状态上报是否启用（`runtime=stock` 才需要 `state_reporter.sh`，
固件侧 init.d 见 conf 存在就不启动，避免双推）。

**触发时机**（决定你怎么测得出它）：壳在每次 `queue_next()` 成功之后判
`count - index - 1 <= 2`（离本地队尾 ≤2 首）才发起。`next` 会让服务端重推整窗、设备本地
`index` 归 0，所以**连点 next 永远逼不出拉取**；要快速验证只能临时把服务端 `window` 调小
（如 4，播完第 2 首就触发），验完改回。

**实测边界**：`REPLACE_ALL` 且新列表含当前 audio_id 时不重启引擎（实测 pos 4035 → 9243 连续），
以及 `APPEND` 追加队尾不打断当前曲——这两条**只在 2026-12-07 living 的增强壳上实测过**，
**原厂固件（bedroom）未验证**。服务端推窗的「无接缝」前提依赖第一条；原厂机上重推整窗
**可能让当前曲从 0 秒重播**，这是已知风险而不是隐含假设，第二批在原厂机启用推窗前需实测确认。

```
GET /api/device/window?speaker=living&after=186016&n=20
Authorization: Bearer <访问密码>
```

- `after`：设备当前列表**最后一项**的 `audio_id`。本服务下发的 `audio_id` 就是 `url` 里
  `/s/<id>` 的网易云 song id，**两者必须完全一致**（例如 `url` 是 `.../s/186016` 就传
  `after=186016`）。**不要传小米云的 19 位 `audio_id`**——那是 App/语音内容的云端列表身份，
  本端点一定回 `unknown_after`（见下文来源分流）。不要传 cursor，本端点没有游标；
  `speaker` 语义与其它端点一致（只有一台音箱时可省略）。
- `n`：最多给几首；省略或非法时跟随 `window`，上限 100（ubus 单消息 65536 字节）。
- 鉴权：走全局 `a.gate`，接受 Bearer / 登录会话；**不接受 `?token=`**（那是 `/api/device/state`
  给只读 rootfs 老固件的临时兼容，别扩大）。失败按全局门禁返回 401/403。

成功响应（HTTP 200）：

```json
{
  "ok": true,
  "speaker": "living",
  "items": [
    {"audio_id": "186016", "url": "http://192.168.1.122:8907/s/186016",
     "duration_ms": 127000, "offset_ms": 0, "cp_id": "", "name": "晴天", "artist": "周杰伦"}
  ],
  "has_more": true,
  "reason": ""
}
```

| 字段 | 说明 |
|---|---|
| `audio_id` | 字符串形式的网易云 song id，**必须与 `url` 中 `/s/<id>` 完全一致**；服务端 `winIDs`/`FindByID` 都用这个 id 定位，壳回传的 `after` 只能取这里的值。19 位小米云 audio_id 不适用。`cp_id` 是保留字段（自己的队列没有 MiNA cp id，恒为空） |
| `url` | `deviceURL()` 生成的 `/s/<songID>` 稳定 locator；**绝不塞网易云直链**（会过期），壳按 APPEND 原样下发 |
| `duration_ms` | 设备真正拿到的文件长度：试听片段走 `ClipMs()` / `PlayInfo.ClipMs`，不是原曲总长 |
| `offset_ms` | 恒 0（可播片段起点由服务端现取直链时处理） |
| `name` / `artist` | 展示信息，来自权威队列曲目 |
| `has_more` | 服务端当前还能继续给（列表循环/心动恒 true；`busy` 时也为 true；不循环看队列是否到尾）。**字段恒出现**（true/false 都显式返回，cJSON 不会拿到缺字段） |
| `reason` | 成功为 `""`；`empty`=队列空、`unknown_after`=定位不到 after、`queue_end`=真的没有下一批、`busy`=心动这次暂时给不出（调度器正在取歌 / 退避 / 上游抖动）。四种都带 `items:[]` 且 HTTP 200，**只有 `busy` 的 `has_more=true`** |

**壳侧定位与重试规则**

1. 服务端记「最近给出去的有序 id 序列」`winIDs`（落进队列快照）。`after` 命中其中且后面还有 →
   回放剩余那段（最多 n 首），**同一个 after 重试一定同一批**，不需要游标也不会多送。
2. `after` 正好是 `winIDs` 最后一项 → 现算下一批并追加：列表循环从队尾绕回队首继续给（141 首能放完）；
   不循环到队尾返回 `queue_end`，壳据此停；随机从未给出的池子抽，抽中顺序写进 `winIDs` 所以重试稳定；
   心动开启时服务端现场生成候选（绝不退化成列表循环）。
3. `after` 不在 `winIDs` 里（换过歌单 / 队列重建 / 服务端重启后壳手里还是旧列表）→ `unknown_after`。
   壳的正确反应是**用当前曲重新整窗**（重新调用起播/整窗路径），不要自己按队列下标猜。
4. `winIDs` 上界 `max(200, 4n)`，从**头部**淘汰；壳侧 `QT_MAX 200` 也淘汰头部，两边语义一致。
5. 服务端下发整窗后 `pushedTo` / `winIDs` 同步推进并落快照；一次成功拉取等价于窗口尾部前移，
   **不会再触发一次 REPLACE_ALL**。壳拿到 `items` 用 `APPEND` 追加到设备列表即可。
   **2026-12-07 living 增强壳实测**：把响应 `items` 原样拼成 `play_behavior:"APPEND"` 的
   `audio_items` 下发 → `code 0`，当前曲**没被打断**（pos 105116 → 106144 连续）；随后
   `player_play_index 29` 回读 `audio_id=165379 / duration=20062`，与 `items[9]` 的
   `audio_id=165379 / duration_ms=20035` 一致。`duration_ms` 同时验证为试听片段长度
   （35030 / 35040 / 20035 这类值，不是原曲总长）。原厂机仍未实测，见上方风险说明。
   **2026-12-08 补上壳侧自主发起的端到端实测**（固化固件，非 bind-mount）：设备连续两次自己
   `GET /api/device/window`，本地队列 4 → 20 首、队首四项不变、当前曲 `position` 连续增长
   （APPEND 不打断在真机上成立）；第二次拉取的服务端日志「窗口尾 `[52]` → `[56]`」是第 1 条
   「按最后一次出现定位」的**首个真机回归证据**——此前只验过 `curl` 打端点与 `LM_CLOUD`
   那条 transport，所以才让「缺 conf」潜伏了一整天。
6. 随机池不够时允许重复给（与心动 replay 同规则）；列表循环绕回后也会再次给出队首曲目，这是预期行为。
7. `reason:"busy"` 是心动**暂时**给不出（并发取歌 / 退避 / 上游抖动），不是播完：壳必须保留心动态，
   **下次换歌再拉**，不要停、不要把 `busy` 当成 `queue_end`。
8. **按来源分流，别混 id**：App/语音起播的内容 payload 带 `list_params`，其 audio_id 是小米云的
   19 位云端 id，本端点不认识（必然 `unknown_after`）；这类内容走小米云
   `matool_get_loadmorev2_list`。只有我们自己队列（`WindowTrack.SongID` → `/s/<songID>`）
   才走 `/api/device/window`。壳侧根据 payload 里有没有 `list_params` 判断来源。

**设备状态补充**：`player_get_play_status` 在 `player_play_index` / `player_play_music` 之后
立刻读会拿到 `{status:3, volume, loop_type}`（**没有 `play_song_detail`**），几秒后才回到
`status:1`。2026-12-07 living 真机连续两次观测到。`3 = 加载中/过渡态`，**对账逻辑不得把它
当成设备停止**（否则会把刚下发的整窗误判成停播并重推）。`1=播放中`、`2=暂停`、`0=停止`。

### 直播多线路：设备侧自动换线

服务端在 `player_play_url` 里向增强壳下发整组线路：`live_sources`（JSON 字符串数组，顺序与订阅快照一致）
与 `live_key`（频道 Key）；`url` 是本次起播线路。壳本地根据真实播放结果切源，触发切换时先拉一次最新线路：

```
GET /api/device/live-sources?speaker=living&key=<频道Key>
Authorization: Bearer <访问密码>
```

成功响应（HTTP 200）：`{"ok":true,"key":"<key>","lines":["<url1>","<url2>",...]}`。
当前该音箱没在播这个频道 → 409；频道不在最新订阅快照里 → 404。壳拿到新列表后继续本地选线
（地址变化的线路会重置已试标记）；全部线路失败进入本地退避（30s → 1m → 2m → 5m）。

**中继模式**（`live.relay`，默认开）时 `lines[]` 与下发给设备的 `live_sources` 都是本服务的
中继 locator（`/sr/<owner>/index.m3u8`，owner = 频道 Key#线路下标），不是源站地址，且
**整组线路都是 locator、不含任何直连 URL**。locator 是确定性句柄：设备每次来取 playlist 时，
服务端才按**当前订阅快照**解析该线路的源站 URL 并惰性起 ffmpeg（audio-only HLS）——
订阅刷新/签名轮换后旧 locator 依然有效，设备缓存不需要更新；转码就绪后由中继管线自行
持有生命周期，与起播请求的上下文无关；设备超过 5 分钟无人取用的线路会被自动回收。
中继 playlist 面向设备播放器（VLC 2.2）做了两件事：`temp_file` 原子写（分片与 playlist 均
rename 落地，设备读不到半行）+ 窗口钳到 8 个分片让 `MEDIA-SEQUENCE` 尽快滚动（设备靠
sequence 前进识别新分片，长时间不滚 = 播完初始窗口后拿不到新内容而卡死）；拉上游时带
`Referer`（部分 IPTV CDN 按它放行分片）并从倒数第 3 个分片起播（最老分片的防盗链签名
多半已过期），保证输出 PTS 连续。

壳在 `player_get_play_status` 的 `info` 里追加 `live_state`（`playing\|switching\|backoff\|paused\|stopped`）、
`live_line`、`live_lines`、`live_line_switches`、`live_tried_mask`；服务端镜像到 `/api/state` 的 `live` 块
（`state` / `line` / `lines` / `line_switches` / `last_switch_at` / `fault` / `fault_reason` / `lines_tried`）。
用户主动停由壳上报 `live_state=stopped`，服务端据此置 `fault_reason=halted`，不再依赖源探测。
原厂壳忽略 `live_sources`/`live_key`，只播 `url`（仅手动切换线路），也不上报上述字段。

### 外部内容：`mode=external`（第三批契约）

音箱被**不是本服务起播**的内容占用时（米家 App 点歌、DLNA 投屏、蓝牙、外部 URL），
`/api/state` 与 SSE 的 `state` 帧把 `mode` 切成 `"external"` 并附 `external` 块：

```json
{
  "mode": "external",
  "external": {
    "active": true, "source": "app", "label": "米家音乐",
    "audio_id": "2867665181549265285", "audio_type": "MUSIC",
    "playing": true, "status": 1
  }
}
```

三态优先级：`live` > `external` > `music`（直播占用的设备不会同时被判成外部抢占）。
`/api/speakers` 的每个条目同样带 `external` 块（与 `live` 互斥），侧栏据此显示
「外部 · 米家音乐」而不是「空闲」。

| 字段 | 说明 |
|---|---|
| `source` | 增强壳：`app` / `dlna` / `bt` / `url`；原厂机：只有 `unknown`。`music` / `idle` / `live` / `tts` / `alarm` **不会**进外部态 |
| `label` | 服务端算好的展示名：`米家音乐` / `DLNA 投屏` / `蓝牙音频` / `外部音频` / `未知内容`。WebUI 与 HA 共用，别各写一套映射 |
| `audio_id` / `audio_type` | 设备回报原值（可能是 19 位小米云 id，仅作展示与排查，**不可**拿去查网易云） |
| `playing` / `status` | 外部内容自身的播放态；`status=0` 时服务端直接清除外部态，不会留着「暂停的外部内容」 |

**判据按固件能力分两条，宁漏不误报**（`internal/app/external.go`）：

- **增强壳**上报 `source` → 直接按来源定性，能精确区分 App / DLNA / 蓝牙 / URL；
  `overlay: true`（TTS / 报时 / 闹钟借用主引擎）期间**不算抢占**，忽略该帧。
- **原厂机**没有 `source`。实测 `player_get_context` 在 TTS / 报时期间**根本没有
  `audio_meta` 字段**、且 `audio_type` 是字符串不是整数 → TTS / DLNA / 裸 URL 三者
  在原厂机上**不可区分**。所以判据收窄为：设备在播 + 报出了**不在自有队列里的
  `audio_id`**（有 CP 记账依据）才报「未知内容」；**没有 `audio_id` 时什么都不宣称**。
  宁可漏报，也不要在用户关电视、音箱报个空帧时谎报「被抢占」。
- **自有残留不算抢占**（2026-12-08 bedroom 实测到的误报）：`/api/stop` 会清空权威队列，
  而原厂壳 `player_play_operation stop` 只回 `code 0`、状态可以长期停在 `2` 且
  `play_song_detail` 整段残留（位置冻结 = 没出声）。那枚 id 会同时满足「陌生 + `status≠0`」。
  服务端因此记住**最后一次被自有队列认领的 id**（`Session.lastOwnID`，随队列快照
  `ack.last_own_id` 落盘，否则重启后残留会重新被报一遍），命中即按自有残留清除。
  副作用：若有人之后用机身键把那首残留恢复播放，仍显示空闲——按「宁漏不误报」的口径是有意的。

**外部态下的服务端行为**：调度器旁路自有队列的一切动作——不 `advanceByTimer`、不续杯、
不推歌词、不累计 scrobble 时长（否则会把别人的歌写回网易云）、不跑 `syncWithDevice` 对齐；
自有队列的 `playing` 被标成暂停并记 `markUnstable("外部内容抢占")`，但**队列内容一个字不改**，
外部内容结束后不需要重建状态。`/api/pause` / `/api/resume` / `/api/stop` 在外部态下直接
作用于设备并同步 `external.playing/status`（`stop` 会同时清外部态）；
`/api/play` / `/api/jump` / `/api/enqueue` **不拦**——它们就是「用自有音乐覆盖外部内容」的入口，
`startCurrent` 会 `clearExternal()`。`stateSig` 含 `active/source/playing/status/audio_id`，
所以外部内容的起播、暂停、停播都能推出一帧。

**HA 侧**：`coordinator.py` 透传 `mode` 与 `external`（SSE 与兜底轮询两条路都带），
`media_player.py` 在外部态下 `media_title=label`、`media_artist="音箱外部播放 (<source>)"`、
`media_album_name="ID: <audio_id>"`，`media_position` 置空（没有可信时间轴），
`supported_features` 去掉 `SEEK` / 队列相关能力，只留播放/暂停/停止/音量。

### TTS 覆盖层：`POST /api/tts`

HA 的 `tts.speak` / 通知音走这里：音箱把一段外部音频当**覆盖层**播出，
音乐队列真值一个字不改，播完设备自动回原曲原位置（增强壳 `overlay_start`/
`overlay_finish` 的 stash/restore；原厂壳由厂商库的 mibrain 通道做同样的事，
`type=1` 与整点报时同款，2026-11-24 实机对照见 xiaoai-ha-agent `VOICE-HA.md` §5.1）。

```
POST /api/tts?speaker=living
Authorization: Bearer <访问密码>
{"url": "https://home.example.org/api/tts_proxy/abc123.mp3", "duration_ms": 8000}
```

- `url`：必填，**http(s) 且带 host**（设备直接拉流，不做服务端中继）；
  HA 集成会先把 `media-source://tts/…` 解析成 `/api/tts_proxy/…` 再补成
  带签名的绝对地址。**日志不记完整 URL**（tts_proxy 路径里带访问凭据）。
- `duration_ms`：可选。>0 时随 `player_play_url` 下发（设备侧仅作展示/估算），
  并用于服务端覆盖层时限估算；不填按默认宽限处理。
- 响应：`{"ok":true,"speaker":"living","overlay":true}`。
  播放器不支持覆盖层（`control=noop`）回 **501**；设备下发失败回 **502**（不重发）。
- 鉴权走全局 gate：Bearer / 登录会话；**不接受 `?token=`**（那是设备状态上报专用）。

**服务端闸门（`internal/app/overlay.go`）**：覆盖层期间调度器整体旁路音乐——
不推进、不续杯、不推歌词、**不累计/写回播放时长**、不做 `syncWithDevice` 对账
（覆盖层帧里的 position/audio_id 是主曲的 stash 冻结值，对账没有意义）；
对外视图位置冻结在覆盖层开始那一刻（恢复后设备锚回 stash 位置，进度条不回跳）。
闸门的置位/解除：

- **置位**：`/api/tts` 下发成功当拍（不等设备帧）；或收到 `overlay=1` 的上报帧
  （设备原生覆盖层：整点报时/闹钟/音量播报，不经过本服务）；
- **解除**：收到 `overlay=0` 的新帧（且已过 1.5s 最小保持时间——dispatch 前
  在途的旧帧不可信；恢复中的 `status=3` 过渡帧——gap_hold、无曲目数据——也
  不解除，等下一帧带数据的，解除与位置重锚同拍完成，进度不回跳）；或时限
  到期（`duration_ms`+90s / 默认 150s，每收到一帧 `overlay=1` 顺延 60s，
  覆盖闹钟循环响铃）；或新内容接管（`/api/play`、切歌、直播、投屏、停止——
  设备侧同样会 `overlay_cancel`，两边一致）。

**状态暴露**：`/api/state` 与 SSE 的 `state` 帧在闸门生效期间带顶层 `overlay:true`
（`stateSig` 含这一位，开始/结束都推帧）。它与 `device.overlay`（设备上报原值）
是两回事：前者是服务端音乐逻辑的冻结开关，下发当拍就为真。
HA 集成透传为实体属性 `overlay`（自动化可据此判断「正在播报」）。

**与音乐的关系**：覆盖层不打断音乐——TTS 结束后设备从原位置续播（暂停曲恢复后
仍是暂停态）。覆盖层期间用户仍可正常操作（音量/暂停/切歌/停止都作用于设备当前
发声内容）；切歌/停止/新起播会顶掉覆盖层（设备 `overlay_cancel` 丢弃 stash，
不恢复），服务端闸门同步解除。

`/api/play` 也接受 query 参数写法（`?q=` / `?playlist_id=` / `?daily=1`），方便 HA 的 `rest_command` 直接拼 URL。

**管理面（`/api/admin/*`）**：写盘走 `Normalize` + 校验，**除 `listen` 外全部就地热生效**
（`applyConfig` 更新全局参数、`live` 订阅与音箱拓扑，响应里 `requires_restart=false` +
`note` 说明）。只有监听地址变了才 `requires_restart=true`（要重新绑定端口），
再调 `/api/admin/restart`（`syscall.Exec`，pid 不变）或 `systemctl restart` 才生效。
唯一的例外是 **SSH 凭据**：`newPlayer` 在构造期就把 auth 拷进播放器实例，换凭据必须重启
（`/api/admin/ssh/*` 一律回 `requires_restart: true`）。写盘校验：
枚举值拼错、`speakers[].id` 重复（id 是 session key / 快照文件名 / HA entity_id 的来源）、
ssh 缺 `ssh_host`、音箱列表为空都会 400，且**校验失败不会动磁盘**。
敏感字段（`xiaomi.password` / `xiaomi.pass_token`）读出来只有掩码：PUT 里留空表示「没改」，
不是「清空」。整个 `/api/admin` 目前**没有鉴权**（内网可信是明确选择）——要让别的机器改不了，
就把 `listen` 绑到内网/loopback 或用反代限源。

**多音箱**：所有按音箱的端点都接受 `?speaker=<id>`（`/api/state`、`/api/queue`、
`/api/device`、`/api/play`、`/api/next`、`/api/pause`、`/api/volume`、`/api/jump`…）；
只有一台时可以省略。`GET /api/speakers` 返回所有 session 及其实时状态。
闹钟音量（`/api/alarm_volume`）同样接受 `?speaker=<id>`。
