# 配置文件 schema（config.json）

> 运行时配置的字段参考。**正常情况不需要手工编辑**——所有字段在 WebUI 设置页
> （`#/admin`）都有对应控件，保存走「解码自磁盘现值 + 全量校验」，拼错的键直接
> 400 而不是静默无效。本文档供排障、批量部署以及少数**只能手工改**的场景参考
> （典型：`control=noop`，管理接口拒绝把音箱改成 noop，只允许手工编辑配置文件
> 后重启）。

## 文件位置与写入语义

- 工作目录默认 `~/.config/xiaoai-mb/`（`-dir` 可覆盖）；配置文件名
  `config.json` 或 `xiaoai-mb.json`（启动时按存在性发现，写回时以实际加载的为准）。
- 保存 = 原子写 + 旧值备份到 `backups/`（保留 10 份），备份可在设置页回滚。
- 写盘前必经 `Normalize`（补默认值、升级旧格式）+ `Validate`（枚举/范围/唯一性），
  校验失败一律 400 且**不动磁盘**。
- **敏感凭据不在本文件**：网易云 `cookie.json`、小米 `.mina_token.json`、
  SSH 凭据 `ssh.json`、WebUI 访问密码 `auth.json`——都是独立的 AES-256-GCM
  加密容器。配置里只有指向它们的路径。

## 生效方式

| 改动 | 生效 |
|---|---|
| 绝大多数键（含 speakers 拓扑、网易云、直播订阅） | 热生效，保存即应用 |
| `listen` | **需重启**（重新绑定端口） |
| `dlna` 整块 | **需重启**（SSDP 重新绑定、转码管线构造期固定） |
| `live` 整块 | 热生效，且独立保存（订阅/刷新/显示口径） |

保存响应里的 `requires_restart` 会驱动设置页弹出重启确认。

## 顶层字段

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `listen` | string | `0.0.0.0:8088` | 监听地址，`host:port`；改动需重启 |
| `public_base` | string | `http://127.0.0.1:8088` | 音箱取流地址（`http(s)://主机[:端口]`）；向导里硬拦回环地址。音乐 `/s/<id>` 与直播/网易云中继 `/sr/<owner>` 都用它（设备 → 反代 → 本服务） |
| `cookie_file` | string | `cookie.json` | 网易云凭据容器路径（相对配置文件目录解析） |
| `cookie_key_file` | string | 由 cookie_file 推导 | 密钥容器（0600） |
| `quality` | string | `exhigh` | 取直链音质：`standard` / `higher` / `exhigh` / `lossless` / `hires` / `jyeffect` / `sky` / `jymaster` |
| `netease_identity` | string | `pc-client` | 取直链声明的客户端身份：`pc-client` / `android` / `ios` / `web`。上游按 `os`/`appver` 头判定客户端才按账号权益结算 VIP 曲；`web` 无直链。详见 AGENTS.md「客户端身份」 |
| `window` | int | `20` | 一次下发给音箱的曲目数，1–200 |
| `loop` | string | `list` | 默认循环：`none` / `list` / `single` / `shuffle` |
| `stream_mode` | string | `redirect` | 取流通道：`redirect`（302 到 CDN，推荐）/ `proxy`（服务端代理音频字节）/ `relay`（服务端 ffmpeg 中继成 audio-only HLS，设备最省内存，起播多等 2~6s） |
| `hotmode_extend_below` | int | `0` | 心动续杯阈值：当前曲之后不足 N 首时提前取下一批。`0` = 载入时归一为 `window`；负数 = 关闭主动续杯（仅手写配置有效，管理页校验拒绝负数） |
| `hotmode_extend_max_fail` | int | `3` | 连续取推荐失败几次后放弃续杯，1–20 |
| `queue_persist` | bool | `true` | 队列快照持久化（`state/queue-<id>.json`）；重启恢复但**不自动出声** |
| `scrobble` | bool | `true`（键缺失也算 true） | 真实播放写回网易云「最近播放/排行」 |
| `scrobble_min_seconds` | int | `30` | 单次播放超过多少秒才记账，1–3600；整首不足门槛的按「完整播完」算 |

旧版 `player` 块（单设备）只在 `speakers[]` 为空时被升级成一台音箱，升级后保存
即消失；`ssh_key` 字段已废弃（启动时自动迁入 `ssh.json` 加密容器并清空）。

## speakers[]（音箱，至少一台）

三根正交的轴：`runtime`（设备固件）、`control`（控制通道）、`status_mode`（状态来源），
允许跨源组合；用到 SSH 就必须有 `ssh_host` + 凭据。

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `id` | string | 自动生成（12 位 hex） | 稳定标识：会话 key、快照文件名、HA entity_id 来源。唯一、≤64 字符、不含斜杠/空白、不以点开头 |
| `name` | string | — | 显示名 |
| `runtime` | string | `stock` | 固件形态：`stock`（原厂壳）/ `enhanced`（自研壳，自带上报与拉窗） |
| `control` | string | `cloud` | 控制通道：`cloud`（MiNA 云端）/ `ssh`（局域网 ubus）/ `noop`（静默占位，仅手工配置） |
| `status_mode` | string | 按 control 推导 | 状态来源：`cloud`（云端轮询）/ `ssh`（SSH 轮询）/ `push`（设备上报）/ `none` |
| `device_id` | string | — | 音箱的 MiNA deviceID（UUID）。`control=cloud` 或跨源云端轮询必填 |
| `ssh_host` | string | — | `user@host:port` 或 `host`；`control=ssh` 或 `status_mode=ssh` 必填 |
| `ssh_user` | string | `root` | 地址里带 `user@` 时以地址为准 |
| `ubus_timeout` | int | — | SSH 通道 ubus 调用超时（秒） |
| `media` | string | 按通道 | ubus media 参数：ssh 用 `common`，cloud 用 `app_ios` |
| `play_type` | int | `1` | `player_play_url` 的 type |
| `use_window` | bool | `true` | 整窗下发（payload 分支，音乐记账/同步引擎依赖它） |
| `status_poll` | int | 按 control | 稳态回读间隔（秒）：`0` = 默认（60），`-1` = 关闭 |
| `poll_burst` | int | `5` | 不稳定态（刚操作完）回读间隔（秒） |
| `poll_rounds` | int | `3` | 不稳定态持续几轮 |
| `poll_drift_ms` | int | `4000` | 位置偏差多大算不可靠（毫秒） |
| `report_interval` | int | `5` | 仅 `status_mode=push`：daemon 本地采样间隔（秒），0–60。**必须与设备上 `state_reporter.conf` 一致** |
| `report_hb_play` | int | `10` | 仅 push：播放中心跳（秒），0–300。离线阈值 = max(3×此值, 2×空闲值)，默认 30s |
| `report_hb_idle` | int | `15` | 仅 push：暂停/空闲心跳（秒），0–300 |
| `report_seek_tol_ms` | int | `8000` | 仅 push：位置异常容差（毫秒），0–60000 |

> push 四项是**服务端判定用的期望值**，与设备端 daemon 配置不一致会误判离线，
> 改一边必须同步改另一边。

## xiaomi（小米云端账号）

| 键 | 类型 | 说明 |
|---|---|---|
| `user` / `password` | string | 只用于 `-login xiaomi` 交互式登录，**运行时永不使用**；登录后一切以 token 文件为准 |
| `device_id` | string | 登录用的手机设备 id（16 位，来自 `.mi.token`），与 passToken 绑定，必须稳定。**不是音箱的 device_id** |
| `token_file` | string | `.mina_token.json`（AES-256-GCM 加密容器） |
| `key_file` | string | 由 token_file 推导（`+ ".key"`，0600），一般不填 |
| `pass_token` | string | 已废弃：仅兼容旧配置，运行时不读 |

## live（电视直播，整块可缺省）

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `subscriptions[]` | `{name, url}` | — | m3u 订阅。`name` 不可重复（参与频道 Key）；`url` 必须 `http(s)://` 完整地址 |
| `refresh_minutes` | int | `360` | 订阅（含 EPG）自动刷新间隔（分钟）：`0` = 默认，`-1` = 只手动刷新，上限 7 天 |
| `display` | string | `channel` | 播放器信息口径：`channel`（频道优先）/ `program`（节目优先）；WebUI 与 HA 共用 |
| `relay` | bool | `true` | 服务端中继转码：ffmpeg 把电视流转成 audio-only HLS 再送音箱（高清流不会把设备压到 OOM；起播/换台多等 2~6s）。`false` = 设备直连源站。开启时下发给设备的 `live_sources` 全部是确定性 locator（`/sr/<频道Key#线路>/index.m3u8`，base = `public_base`），不含直连 URL；设备取流那一刻服务端才惰性起转码 |

## relay（中继转码参数，2026-12-30 从 dlna 块迁出）

DLNA 投屏（`/dm/`）与直播/网易云（`/sr/`）共用；**保存即热更新**——在播的流不受影响（参数在起流时烤进 ffmpeg 命令行），新起的流按新参数走。旧配置里 dlna 块的同名键由 Normalize 自动迁移，无需手工改。

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `mode` | string | `auto` | `auto`（URL 含 `.m3u8`/`.ts` 走无界，其余有界）/ `bounded` / `unbounded` |
| `max_seconds` | int | `86400` | 有界流转码的 runaway 保险丝（ffmpeg `-t`），0–86400；`0` = 86400。**不要调小**——会把长视频截断（B站 99 分钟被砍成 30 分钟的事故） |
| `segment_seconds` | int | `6` | HLS 分片长度（秒），0–60。分片越大设备端内存越省（playlist 解析与分片缓冲按比例减），起播/换线越慢；紧内存设备建议 10 |
| `window_size` | int | `20` | 无界流滚动窗口保留的分片数；直播（无界）实际生效值钳到 8——窗口太大时 `MEDIA-SEQUENCE` 长时间不滚动，设备播放器认为 playlist 无新分片，播完初始窗口即缓冲耗尽卡死（VLC "playback too late" → SIGSEGV，2026-12-28 实测） |
| `ffmpeg` | string | `/usr/bin/ffmpeg` | 需支持 aac 编码与 HLS muxer |
| `allow_private_upstream` | bool | `true` | 允许拉私网/局域网源（投本地 NAS 需要）；回环、链路本地（含 169.254.169.254）、组播**永远禁止** |

## dlna（电视投屏 / DLNA MediaRenderer，整块可缺省 = 启用）

只有 SSDP 绑定两项（`enabled` / `advertise_ip`）改动需重启；转码参数在 relay 块。详见 `docs/DLNA.md`。

| 键 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `enabled` | bool | `true` | `false` = 不监听 SSDP/SOAP、不转码 |
| `advertise_ip` | string | 自动探测 | SSDP LOCATION 与 DLNA 媒体 locator 用的 LAN IP；**不要填回环**。只影响 DLNA 投屏——开机早于 DHCP 就绪会探测失败退回 127.0.0.1（2026-12-26 事故），固定此值可消除该竞态；直播/网易云中继 locator 走 `public_base`，不受影响 |
| `relay` | bool | `true` | 投屏内容经服务端转码：ffmpeg 转 audio-only HLS 再送音箱（视频流不会把紧内存设备 OOM）。`false` = 设备直连原始 URL——只建议性能充裕的设备（智能屏等）关闭；直连下 instant seek 与截断续转自动失效，seek 走整条重发 |

## 校验速查（Validate 白名单与范围）

- 枚举：`quality`（8 档）、`loop`、`stream_mode`（redirect / proxy / relay）、`netease_identity`、
  `control`（cloud/ssh/noop）、`runtime`（stock/enhanced）、`status_mode`
  （cloud/ssh/push/none）、`relay.mode`（auto/bounded/unbounded）。
- 范围：`window` 1–200；`hotmode_extend_below` 0–1000（UI 路径）；
  `hotmode_extend_max_fail` 1–20；`scrobble_min_seconds` 1–3600；
  `relay.max_seconds` 0–86400；`relay.segment_seconds` 0–60；
  push 四项见上表。
- 结构：`speakers[]` 非空、`id` 唯一且字符集受限；SSH 通道必有 `ssh_host`；
  跨源云端轮询必有 `device_id`；`listen` 为合法 `host:port`；
  `public_base` 为 `http(s)://主机`；直播订阅名唯一、URL 完整。
- 校验一次报全部问题（不是遇错即停），设置页一轮改完。
