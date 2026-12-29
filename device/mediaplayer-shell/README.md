# mediaplayer-shell

用厂商 `libxiaomimediaplayerlite.so`（静态 VLC 2.2 + FFmpeg）做引擎，
重写 `mediaplayer` 的业务壳。目标是在镜像里替换 `/usr/bin/mediaplayer`，
同时保持原厂 39 个 ubus 方法的契约不变。

> 契约文档：`xiaoai-lx05/docs/MEDIAPLAYER-CONTRACT.md`
> 反向工程脚本：`xiaoai-lx05/tools/ghidra/`

## 目录

```
device/mediaplayer-shell/
├── src/
│   ├── shell.c           # 39 个 ubus 方法 + 状态 + 续页触发 + 来源上报
│   ├── queue.c/.h        # 队列解析/APPEND/头部淘汰（纯逻辑，主机可单测）
│   ├── loadmore.c/.h     # 续页状态机：服务端 HTTP / 小米云 matool 两个 transport
│   ├── http.c/.h         # 通用非阻塞 HTTP 事务（上报 POST + 窗口 GET 各自一个实例）
│   ├── report.c/.h       # 状态上报触发/基线（传输走 http.c）
│   ├── engine.c/.h       # 厂商 libvlc wrapper
│   ├── volume.c/.h       # ALSA 音量链
│   └── compat_time64.c   # musl 1.2 → 1.1.16 的 __clock_gettime64 兼容
├── tests/                # 主机 gcc 纯逻辑单测（make test）
├── probe/
│   ├── probe_a.c         # 验证 libvlc_new + 单 URL 播放
│   └── probe_b.c         # 验证双播放器同时输出
├── third_party/
│   ├── libubox/          # 与固件匹配的头文件（2016-02-26）
│   ├── ubus/             # 与固件匹配的头文件（2016-01-26）
│   ├── prebuilt/         # 由上述源码编译的静态库（见下）
│   └── README.md         # 版本来源
└── Makefile
```

## 构建

```bash
make            # 产出 mediaplayer-shell（ARM32, musl 动态）
make mediaplayer # 发布产物：ubus 对象名 mediaplayer，用于镜像/热替换
make test       # 主机 gcc 跑 tests/ 纯逻辑单测（不需要设备/ubus）
```

- 交叉工具链：`xiaoai-lx05/firmware/arm-linux-musleabihf-cross`
- `libubox/libubus` 静态链入（设备上的 `.so` 被 strip 掉 section header，`ld` 不能直接链接）
- 运行时仍通过 `/var/run/ubus.sock` 与 ubusd 通信

### 重建 third_party/prebuilt

```bash
# 1. 拉对应 commit 的源码
git clone https://github.com/openwrt/libubox.git
git -C libubox checkout 5326ce1046425154ab715387949728cfb09f4083
git clone https://github.com/openwrt/ubus.git
git -C ubus checkout 619f3a160de4f417226b69039538882787b3811c

# 2. 编译 libubox 静态库
TC=.../arm-linux-musleabihf-gcc
for f in blob blobmsg uloop usock utils avl avl-cmp kvlist md5 base64 \
         runqueue safe_list vlist ulog ustream; do
  $TC -c -Os -fPIC -Ilibubox -o $f.o libubox/$f.c
done
ar rcs libubox.a *.o

# 3. 编译 libubus 静态库
for f in libubus libubus-obj libubus-req libubus-io libubus-sub; do
  $TC -c -Os -fPIC -DUBUS_MAX_MSGLEN=1048576 \
      '-DUBUS_UNIX_SOCKET="/var/run/ubus.sock"' \
      -I. -Iubus -o u_$f.o ubus/$f.c
done
ar rcs libubus.a u_*.o
```

## 上机测试（不替换原厂）

壳默认对象名是 `mediaplayer_shell`，可以和原厂 `mediaplayer` 并存：

```bash
scp mediaplayer-shell root@<speaker>:/tmp/
ssh root@<speaker> '
  start-stop-daemon -S -b -m -p /tmp/mps.pid -x /tmp/mediaplayer-shell
  sleep 1
  ubus list | grep mediaplayer
  ubus call mediaplayer_shell player_get_play_status
  ubus call mediaplayer_shell get_media_volume
'
```

正式镜像里用 `-DMP_OBJECT_NAME='"mediaplayer"'` 编译，替换原厂二进制。

## 契约回归（不需要真机）

壳是**同名替换** `/usr/bin/mediaplayer`，所以方法名和参数字段名都是硬契约：少一个方法、
改一个字段名，表现都是「某条链路静默失灵」——没报错、没日志，只有功能不见了。
这类问题在真机上极难归因，所以做成静态回归：

```bash
cd <repo> && go test ./device/...      # 或仓库根的 make test（= go test ./...）
```

- 基线：`tests/contract/contract_stock.json`（真机 `ubus -v list mediaplayer` 抓的原厂 39 个方法）
- 比对对象：直接解析 `src/shell.c` 的 `mp_methods[]` 与各 `pol_*` 定义，**不编译、不连设备**
- 覆盖三层：方法集合有无缺失/新增、每个方法的参数字段名、参数类型

`tests/contract/contract_test.go` 里的 `knownDivergences` 是**双向锁死**的豁免表：
登记了但实际已修好 → 一样失败，逼着回来删记录，不让过期豁免掩盖真实状态。

### 已知偏差（登记在案）

| 方法 | 原厂 | 壳 | 影响 |
|---|---|---|---|
| `player_play_commad` | `type` | `command` | 当前无害：`h_play_command` 是空实现（只回 `code 0`，不解析参数）。一旦实现该命令就会取不到云端下发的 `type` |

注意方法名本身 `commad` 是原厂的拼写错误，**它是契约的一部分，不要顺手改成 command**。

### 更新基线

换 ROM 或要复核基线时，在**原厂壳**上重抓。原厂二进制随时可得（p3 分区不会被刷机影响）：

```bash
mount -t squashfs -o ro /dev/nand0p3 /mnt          # 原厂 rootfs
cp /mnt/usr/bin/mediaplayer /tmp/mp.stock && umount /mnt
/etc/init.d/mediaplayer stop                        # stop，不是 kill（procd 会 respawn）
/tmp/mp.stock                                       # 前台跑，另一个终端：
# ubus -v list mediaplayer > /tmp/ubus.txt
```

用脚本把 `ubus -v list` 转成 JSON 写回 `contract_stock.json`，**别手抄**（会漏字段）。

## 当前进度

- [x] 片 0：libVLC 初始化、单 URL 播放、双播放器同时输出（probe_a/probe_b 实测通过）
- [x] 片 1：39 个 ubus 方法注册、只读状态、音量/循环读写、参数校验（实测通过）
- [x] 片 2：引擎接入（play/pause/seek/stop）、状态回读（实测通过；seek 需用 int64 的 libvlc_time_t）
- [x] 片 3：`play_music` payload 解析、索引/循环（实测通过）
- [x] 片 4：列表热替换（APPEND/INSERT/REPLACE_ALL 均不打断当前播放，实测通过）
- [x] 片 5a：TTS stash/restore（单播放器 + 单 stash 槽，实测通过）
- [x] 片 5b：音量链（逐点实测 101 项映射表，ALSA 原始值落盘 / 恢复）、闹钟独立音量、audio_type 映射（实测通过）
- [x] 片 6：直播暂停=停拉流/重发追边缘、内置非阻塞 HTTP 上报（事件/心跳/位置异常）
- [x] 片 6d：引擎层重构为厂商 wrapper（`miplayer_create` 19 槽函数表）实测通过
- [x] 片 7：兼容回归、`make release` 产出目标名 `mediaplayer`、镜像替换与回滚方案、NAS 端 `runtime: "enhanced"` 支持
- [x] 第二批：窗口续页（LM_SERVER GET / LM_CLOUD matool）、QT_MAX 头部淘汰、来源上报、
      覆盖层位置冻结；`make test` 主机单测通过。**真机验证待主控方按下方清单执行。**

## 片 7：镜像替换与部署指南

### 构建

```bash
# 开发测试用：产物 mediaplayer-shell，ubus 对象名 mediaplayer_shell
make

# 正式发布用：产物 mediaplayer，ubus 对象名 mediaplayer（与原厂完全一致）
make release
```

### 写入固件镜像

1. 把编译产物 `mediaplayer` 拷贝到固件工程的 rootfs：
   ```bash
   # 备份原厂二进制
   cp /path/to/rootfs/usr/bin/mediaplayer /path/to/rootfs/usr/bin/mediaplayer.orig
   # 放入壳
   cp device/mediaplayer-shell/mediaplayer /path/to/rootfs/usr/bin/mediaplayer
   chmod +x /path/to/rootfs/usr/bin/mediaplayer
   ```
2. 重新打包 squashfs 并刷机。

### 回滚方案

若需回滚到原厂播放器：
- **镜像级**：恢复 `mediaplayer.orig` 为 `mediaplayer`，重新打包 squashfs 刷机；
- **运行时热回滚（调试用）**：若在测试期间通过 bind mount 或 tmpfs 覆盖，直接 `umount /usr/bin/mediaplayer` 并 `/etc/init.d/mediaplayer restart` 即可。

### 设备侧配置（内置状态上报 + 服务端拉取）

内置上报与窗口拉取共用同一份配置，写在 `/data/etc/mediaplayer_shell.conf`：

```ini
# ⚠️ 值一律不要加引号！本文件由 report_init()/loadmore_init() 手写解析，
#    trim() 只去空白与换行、**不去 `"`**，写成 url="http://..." 会把引号
#    一起塞进 URL，握手直接失败且静默降级（现象是"不上报也不拉取"）。
#    别照抄 /data/etc/state_reporter.conf 的 sh 写法——那份是给 `source` 用的，
#    语法规则不同。
report_url=http://192.168.1.122:8907/api/device/state?speaker=living
report_token=1First~Strike
# 续页端点（可选）：不填则从 report_url 派生，仅替换 path 为 /api/device/window、保留 query：
#   http://192.168.1.122:8907/api/device/state?speaker=living
#   → http://192.168.1.122:8907/api/device/window?speaker=living
window_url=http://192.168.1.122:8907/api/device/window?speaker=living
hb_play=15
hb_idle=30
seek_tol=8000
```

**只在进程启动时读一次**：改完 conf 要 `/etc/init.d/mediaplayer restart`（会打断当前播放），
运行期改文件不生效。

不写此文件时内置上报自动静默关闭，不影响播放功能；`window_url` 也拿不到时
LM_SERVER（服务端拉取）自动关闭，App 云端内容仍可走 LM_CLOUD。host/port/token
一律复用 `report_*`，**没有新增凭据种类**。

**⚠️ `window_pull` 能力位与这份 conf 无关**：它是状态里硬编码上报的 `window_pull: 1`，
缺 conf 时**照样上报**。结果服务端认定"设备会自己拉"而彻底停止续推，设备又拉不动 →
**长队列只播头 20 首循环，日志一条错误都没有**。自查请看状态里的 `loadmore` 字段：

| `loadmore` | 含义 |
|---|---|
| `server` | 正在放自有音乐窗口且 LM_SERVER 可用（会自己拉） |
| `cloud` | 当前内容是米家 App/语音的云端列表，走 `matool_get_loadmorev2_list` |
| `none` | 无续页通道：conf 缺失、直播/单 URL 直连、或队尾已知没有下一批 |

自有音乐下出现 `none` = conf 没到位，先去查文件与引号，**别怀疑服务端路由**。

**与 `state_reporter.sh` 的分工**：原厂壳（`runtime=stock`）不会自己推状态，只能靠
那个 daemon；增强壳自带内置上报，两者同时跑会让 `/api/device/state` 每 5s 收到两份 POST。
固件侧 `etc/init.d/state_reporter` 的闸门按「`/data/etc/mediaplayer_shell.conf` 存在就不启动」
处理（只看文件在不在、不解析内容），所以**同一个镜像同时适配两类设备，差异全在 `/data` 里**。
需要两份并存排障时：`touch /data/etc/state_reporter.force`。
2026-12-08 living 真机验证：内置上报独自接管后服务端 `poll.healthy=true`、播放中精确
15s 一跳；设备自主连拉两次窗口（本地 4 → 20 首、当前曲不停）。

## 窗口续页（第二批：服务端拉取 + 云端 matool）

### 一台状态机、两个 transport

`queue_apply_payload` 看 payload 顶层有没有 `list_params` 决定来源：

- **有 `list_params` → LM_CLOUD**：`needs_loadmore` / `listId` / `type` / `origin` /
  `loadmore_offset` 都来自 payload 顶层。每批 `fork()+execl` 调
  `/usr/bin/matool_get_loadmorev2_list <TYPE> <listId> <offset> <count> <origin>`，
  stdout 重定向到 `/tmp/xmb_lm.json`（先 `unlink`），父进程用 `uloop_process_add`
  等 SIGCHLD，25 秒 `uloop_timeout` 超时则 kill。返回是双层 JSON
  （外层 `code` → `data` 字符串 → 里层 `items` / `nextStartOffset`）。
  **`items[].item_id.audio_id` 是 19 位数字**：解析前用
  `loadmore_quote_numeric_ids` 把数字字面量逐字符改成字符串，绝不走 cJSON 的
  double（会丢精度）。`stream.authentication` 仍落 `qtrack.auth`，起播时复用
  已有的 MIoT 四段凭据 `auth_url()`，不新写取流逻辑。
- **没有 `list_params` → LM_SERVER**：`GET /api/device/window?speaker=…&after=…
  &n=20`，Bearer 复用 `report_token`，走 `http.c` 的**独立**事务实例
  （不与状态上报抢占）。`after` 恒取设备队列最后一项的 `audio_id`，与 `items[].url`
  里 `/s/<id>` 的网易云 song id 一致；**App 那套 19 位小米 audio_id 服务端不认识**。

两条路的 items 都经 `queue_append_tracks()` 以 APPEND 语义落地；超 `QT_MAX 200`
时只从头部淘汰**当前曲之前**的已播条目，`index` 同步左移，当前曲及其后一首不动。
触发点在 `queue_next()` 成功推进之后（用户 next 与自然播完两处）：
`count - index - 1 <= 2` 就提前取批，避免末曲尾部空档；SINGLE 不触发；
`no_more` / `inflight` / 退避期内不重复发起；失败阶梯 5s → 15s → 60s。
`REPLACE_ALL` 会让 `g_lm.gen++`，回调比对发起时 gen，陈旧结果一律丢弃。

`reason` 分流（以 `docs/API.md`「窗口续页」为准）：

| reason | 壳的动作 |
|---|---|
| `""` + items | APPEND 入队；`has_more=false` 时置 `no_more` |
| `busy` | **不置 no_more**，下次换歌再拉（心动暂时给不出，不能当到尾） |
| `unknown_after` | 丢弃本轮、用当前曲重新起播，等服务端下一次 REPLACE_ALL 整窗 |
| `queue_end` / `empty` | 置 `no_more`，停 |
| 云端空 items | 置 `no_more`（`listId` 长度以云端为准，能拿到多少算多少） |

### 状态上报新增字段（`player_get_play_status` / 上报 body）

| 字段 | 值 | 说明 |
|---|---|---|
| `window_pull` | `1` | 能力位：**服务端读到 true 后不再替这台自动续推整窗** |
| `source` | `music` / `app` / `live` / `tts` / `alarm` / `url` / `dlna` / `bt` / `idle` | 壳按入口自己判定：play_music 带 `list_params`=`app`，`audio_items[0].item_id.cp.name="dlna"`（DLNA 渲染器）=`dlna`，其余=`music`（2026-12-21 补）；play_resource 的 speak=`tts`，audio_player+src=alarm=`alarm`，chimehourly=`tts`；play_url=`url`（m3u8=`live`）；media_control/set_dlna_status=`dlna`/`bt` |
| `audio_type` | 字符串 | `MUSIC` 或 `TTS`，对齐原厂 `audio_meta.audio_type` 的字符串形态 |
| `overlay` | `0` / `1` | TTS/报时/闹钟占用主引擎、**或唤醒避让（player_wakeup）抑制主内容**期间为 1（2026-12-22 起） |
| `loadmore` | `cloud` / `server` / `none` | 当前上游来源；直播/单 URL 为 `none` |

**覆盖层位置冻结（本批必修）**：`play_status_json` 在 `overlay=1` 且 stash 有效时，
`position` 报 stash 里的**主曲位置**、`audio_id` 报 stash 里的**主曲 id**——
不能把播报 clip 的 0~4 秒报成主曲进度，否则服务端 `SyncPosition` 会把主曲拉回 0。
`context_json` 在有内容时补 `audio_meta{audio_id, cp{name}, favorites_id, audio_type}`，
无内容时整个字段不存在（原厂在 TTS 期间就是没有这个字段）。

**`status=3` 是过渡态**：`player_play_index` / `player_play_music` 后立刻读
`player_get_play_status` 会拿到 `{status:3, volume, loop_type}`（没有 `play_song_detail`），
几秒后才回 `status:1`（2026-12-07 living 增强壳实测）。对账逻辑不得把它当成设备停止。

### 与 `docs/API.md` 的对应关系

- `/api/device/window` 的 `items[].audio_id` ≡ `url` 中 `/s/<id>` 的 song id；
  壳回传的 `after` 必须用这个值（= 设备队列最后一项）。
- `duration_ms` 是设备真正拿到的文件长度（试听片段长度），壳直接填
  `stream.duration_in_ms`；不要用原曲总长。
- 续页给的 items 用 `play_behavior:"APPEND"` 下发。2026-12-07 living 增强壳实测：
  `code 0`、当前曲未打断（pos 105116 → 106144 连续）；`player_play_index 29` 回读
  `audio_id=165379 / duration=20062`，与 `items[9]` 的 `audio_id=165379 /
  duration_ms=20035` 一致（27ms 差是取流抖动）。
- `REPLACE_ALL` 含当前 audio_id 时不重启引擎、APPEND 不打断当前曲——
  **只在增强壳实测过，原厂机（bedroom）待实测**。

### NAS 服务端配置（`runtime: "enhanced"`）

在 `~/.config/xiaoai-mb/config.json` 或 WebUI 设置页中：

```json
{
  "id": "living",
  "name": "客厅小爱",
  "runtime": "enhanced",
  "control": "ssh",
  "status_mode": "push",
  "ssh_host": "192.168.1.201",
  "ssh_user": "root"
}
```

- `runtime: "enhanced"` 表示设备上跑的是本项目替换后的壳，解锁增量加歌等能力；
- `control: "ssh"` 表示指令走 SSH（也可以选 `cloud`，固件与传输层是两根独立的轴）；
- `status_mode` 留空时增强固件默认 `push`；用内置上报时保持 `push` 即可；
- 校验要求：`control` 或 `status_mode` 任一是 `ssh`，都必须配置 `ssh_host` 且有 SSH 凭据。

## DLNA 长直链与来源标记（2026-12-21 修复）

- **队列 URL 缓冲必须容得下带签名的直链**：`QT_URL_MAX` 从 512 提到 **2048**。
  实测 `xiaoai-dlna-render` 下发的 bilibili 直播回放直链长 **743 字符**，旧缓冲被
  `copy_str` 截成 511 字符 → libvlc 请求残缺 URL，CDN 回 **403**，播放起不来
  （实机证据：完整 URL 在设备上 `curl` 200；截到 511 字符就是 403，且 403 日志里
  的 URL 结尾与截断位置逐字吻合）。这条直链签名本身有效（deadline 还有约 2 小时），
  不是过期也不是防盗链。`QT_MAX=200` 时队列多占约 300KB，设备可用内存约 18MB。
- **DLNA 内容要上报 `source=dlna`**：`h_play_music()` 原来只按有无 `list_params`
  判来源，DLNA 渲染器的 AIVS payload 没有该字段 → 被误记成 `music`，服务端
  `external.go` 按 source 精确分流，会把 DLNA 内容当自有队列。现在优先识别
  `audio_items[0].item_id.cp.name="dlna"`。真机验证：743 字符 URL 起播后
  `status=1`、position 持续前进、`source=dlna`。
- **「只播音频 / no-video」救不了这条流**（2026-12-21 实测否定）：用真实 bilibili
  直链受控复现，`prepare` 阶段 RSS 以 1~2MB/s 从 6.5MB 涨到 **16.2MB**，
  全程 `status=3`（缓冲中，从未进入播放），约 8s 后进程被 OOM Killer 杀死。
  VLC 从这条流读到 `duration=5949314ms`（约 99 分钟），疑似超长/无限流让解封装
  持续膨胀。三种方案都验证无效：① 在 MRL 后追加 ` :no-video` 被 wrapper 把空格
  转成 `+`，HTTP 请求变成 `/x.mp4+:no-video` → 404；② `libvlc_video_set_track(-1)`
  返回 -1；③ **interpose `libvlc_new` 注入 `--no-video` 确实生效**（wrapper 传 39 个
  参数、无 `--video` 覆盖项），但真实流仍在 `prepare` 阶段 RSS 16844KB 被 Kill。
  结论：内存爆在**解封装/缓冲**而非视频解码；这类源只能在控制点/服务端先转成
  纯音频短流再投（见下面「电视直播 OOM 结论」），不应再往「跳过视频解码」方向改壳。

## 报时/闹钟音量与覆盖层过渡（2026-12-07 对齐原厂）

- **报时和闹钟用独立音量档位，不跟媒体音量**。alarmd 把档位作为 `player_play_resource`
  的 **int 参数 `volume`** 随调用一起下发（实测：`{"message":…,"src":"chimehourly","volume":25}`，
  值 = 设备当前的闹钟音量档位；App 里报时条目上那个 36 只是 alarmd 自己的配置字段，
  不会进播放器）。所以夜里媒体音量压到 1，整点报时依旧按档位响——这是原厂语义，
  壳必须复刻。
- 壳的处理：`pol_resource` 解析 `volume`；`src/media` 是 `chimehourly`/`alarm` 时起播前
  `alarm_volume_apply(req_vol)` —— 消息档位 >0 用它，否则回退 `st.alarm_volume`，仍 ≤0 不动音量；
  只改 `mysoftvol`/`notifyvol`，**不落 `volume.cfg`**（持久化只由用户主动调音量的 handler 触发）；
  覆盖层结束（`overlay_finish` / `overlay_cancel`）恢复报时前的媒体音量。
- **同一条 `player_play_resource` 里的多段 `speak` 必须按序播放**（2026-12-16 修复）：
  实测 `alarmd` 整点报时发来的是**一条** message 里两个 `speak`（先
  `/usr/share/common_sound/notify.opus` 叮，再 `/data/tts_cache/chime.mp3` 语音）。
  以前逐条直接 `overlay_start`，后一条立刻 `engine_stop` 停掉前一条，叮声被吞。
  现在同一条 message 内的多项进 `g_ovq` 队列，`status_poll` 检测到 covered 音频自然播完后
  依次 `overlay_play_queued()`（不恢复 stash），最后一项结束才 `overlay_finish()`；
  跨调用的语义仍是不叠加、后覆盖前（`overlay_start`/`overlay_cancel` 清空队列）。
- **覆盖层存续期间不许向服务端漏 `status=0`**：引擎自然播完覆盖层音频会短暂报 0，而
  `status_poll` 检出 `ended` 再走恢复又有一拍延迟，这一帧 0 会让服务端误判"设备已停止"→
  重下整窗 → 当前曲从头播（3s 的 gap 窗口盖不住重开 302 直链的 2.5~4s）。现在两层防护：
  `effective_status` 在 `g_overlay` 期间把 0 压成 3（覆盖层的 0 本来就是过渡态），
  `overlay_finish` 恢复主播放器改用 `gap_hold_ms(8000)`（闹钟循环重放的是本地缓存文件，
  维持 3s 不变）。真恢复失败时窗口过期后照旧如实报 0，不掩盖故障。
- **空闲时覆盖层不许复活队列残留**：`player_play_operation stop` 只停引擎、不清壳的内存队列，
  所以 `overlay_start` 只在主引擎真的在播/暂停（status 1/2）时才 stash，否则会把队列里上一首
  "恢复"成正在播——表现为空队列下凭空放歌；新内容起播统一走 `overlay_cancel()` 作废旧 stash。
- **stash 的 URL 必须显式拷贝 `auth_url()` 的返回值**（2026-12-10 修复）：`need_auth=0`
  （服务端推的 locator 就是这种）时 `auth_url()` **原样返回入参、不写 out**，直接把返回值
  丢弃会让 `g_stash.url` 保持空串 → `overlay_finish()` 的 `engine_play_url("")` 在
  `engine.c` 里静默返回 -1（无日志、无网络请求）→ 报时后主曲永远恢复不了，最后靠
  `gap_hold_ms(8000)` 过期如实报 0，服务端判"设备已停止"→ 重下整窗 → 当前曲从头播，
  还会把这一段误写回网易云。修法是 `const char *su = auth_url(...); if (su != g_stash.url)
  snprintf(g_stash.url, ...)`（`su == g_stash.url` 表示已经写进 out，不能重叠 snprintf）。
  实测修复后：1.4s 报时 + 约 1.2s 恢复、位置从 85.5s 原地续播，服务端无判停/整窗/假写回。
- **stash 还要保存并恢复 `source` / `audio_type`，且调用点必须"先 `overlay_start()` 再
  `set_source("tts")"`**：覆盖层起播时会把来源改成 tts，如果先改 source 再 stash，存进去的
  就是 tts 自己；恢复后设备会一直上报 `source:"tts"` / `audio_type:"TTS"` 而实际在放音乐，
  污染服务端的外部内容判断与 HA 展示。恢复时按 stash 值原样还原（`music` / `app` / `live` /
  `url` 都适用），不要把 source 写死成 music。
- **暂停曲恢复绝不能「先开播再补暂停」**（2026-12-19 修复）：`overlay_finish()` 恢复暂停态
  时旧路径是 `engine_play_url` 立刻从 0 起播，等 `status_poll` 下一拍才 `seek + pause`，
  引擎 start 到吃 pause 之间约 100~200ms 加上缓冲残余会漏响一瞬；wire slot `+0x1c
  pre_pause` 实测拦不住出声（`prepared→pre_pause→start` 照样进 core=3、pos 前进，见
  `probe/prepause_probe.c`）。现在 `overlay_finish()` 改走 `engine_arm(url, pos_ms)`：
  `set_src + prepare`，core 到 8 后在 prepared 阶段 `seek`，**永不 start**，对外维持
  status=2 / stash 位置；用户真按播放时 `engine_resume()` 撤 armed、补 `pump()` 的
  delayed start（先 seek 再 start，落点=目标位）。arm 失败才退回旧的 play 路径。
  在播曲恢复也走同一路径（arm 完立刻 resume），避免「从 0 闪头」。同时 `g_resume_seek_ms`
  的哨兵改成 `-1`、判断改 `>= 0`（旧 `> 0` 在暂停位置恰为 0 时永假，`g_resume_pause`
  不执行会直接续播）。
- **`g_source` 必须是 `char[]` 字符数组，不能是 `const char *` 指针**（2026-12-19 修复）：
  指针版在 `set_source(g_stash.source, …)` 恢复时会与 `g_stash.source` 数组别名，下一次
  `overlay_start` 执行 `snprintf(g_stash.source, …, "%s", g_source)` 变成同缓冲自拷贝，
  musl 实测把内容毁成空串 → 第二次覆盖层结束后 `source` 永久卡在 `tts`（ovdbg 钉死
  `gs` 与 stash 数组同地址）。改成字符数组后 `set_source` 永远拷贝副本，无别名。
- **`player_play_operation` 必须支持 `action:"toggle"`**：机身播放/暂停键走
  `mphelper play_toggle` → `toggle`，缺了它按键静默失灵。语义：1→暂停、2→恢复、
  0 且队列非空→重新起播；直播下按"停拉流 / 重发 m3u8 追边缘"处理，不能走 `engine_pause`。

## 唤醒避让（player_wakeup，2026-12-22 补齐）

固件 `/bin/wakeup.sh` 在语音对话的开始/结束调 `player_wakeup`：
`play_wakeup` / `play_wakeup_first` / `play_wakeup_oneshot` / `multirounds`(multistart)
发 `action=start`；`ready` / `ready_delay` / `continous_md_end` / `stop` 发 `action=stop`。
原厂 mediaplayer 据此做**唤醒避让**（rootfs1 反汇编 0x15c20 → 0x1e044：
is_wakeup / lock_start / restoreCurrentPlayer）——对话开始压住音乐、结束从原位置恢复。
壳此前把该接口做成空实现（只回 code=0），导致整个「听 + 想」阶段背景音乐照常播
（xiaoai-ha 2026-12-22 报告）。现在对齐：

- **start**：引擎在播/暂停（status 1/2）→ `stash_current()` 存主曲
  （url/source/audio_type/audio_id/position/status/media_type/direct）→ `engine_stop()`
  + `reset_edge()`（主动停不得被 status_poll 当成自然播完而自动接歌）。
  **重复 start 幂等**，不覆盖已有 stash。TTS 正占用引擎（g_overlay=1）时只置
  「延迟恢复」标记，不动 stash 与引擎（stash 里已经是主曲）。
- **stop**：清标志；TTS 还在播 → 交给 `overlay_finish`（它结束时 g_wakeup 已清，
  正常恢复）；有 stash → `restore_main_content()`（从 overlay_finish 抽出的共享恢复：
  engine_arm + seek + 还原播放/暂停态；暂停曲恢复后仍是暂停态、零漏声）。
  无 stash（主内容本就没被抑制）→ 什么都不做，**绝不复活队列残留**。
- **multistart** 同 start（幂等）；**stopalarm** 停闹钟响铃（wakeup 中则延迟恢复）；
  未知 action 回错误码 1。
- **与 TTS 覆盖层的交互（关键坑）**：`g_wakeup` 与 `g_overlay` 正交、stash 槽共用。
  `overlay_finish` 在 `g_wakeup` 存续时**只结束 TTS、不恢复主曲**——否则
  `play_wakeup_first` 的开场白（start 后紧跟一条 type=1）一播完，主曲立刻盖过
  mipns 的对话音频。`overlay_start` 同理：引擎已停 + `g_wakeup` 时**不作废旧 stash**
  （引擎停着正是 wakeup 干的）。
- **接管一致性**：新内容起播（`overlay_cancel`：start_current / 直播 / 单 URL）与
  `player_play_operation stop` 同步清 `g_wakeup` 并作废 stash——对话结束后不再恢复旧主曲。
- **上报语义**：wakeup 期间（非 TTS）`play_status_json` 报 `status=2`（暂停）+
  `overlay=1` + stash 冻结的主曲 position/audio_id——与 TTS 覆盖层同形。服务端按
  `overlay=1` 冻结音乐逻辑（不推进/不写回/不对账/不重推窗口），恢复后由
  `overlay=0` 数据帧解除并重锚，不会误判停止导致从头播。
- **直播**：wakeup 期间直播看门狗挂起（引擎停着会被误判卡顿而换源）；
  stop 后经 `live_resume_after_overlay` 重开当前线路。

## 真机验证清单（主控方执行；本轮代码未在设备上替换）

> 本轮只在本地交叉编译 + 主机单测通过，**没有 scp / bind-mount / 重启服务**。
> 以下命令供主控方在 living 上验证；每一步都要求把日志/回读贴回。

1. **构建与核对**
   ```bash
   cd /webservices/xiaoai-media-box/device/mediaplayer-shell && make mediaplayer
   md5sum mediaplayer
   ssh -o BatchMode=yes root@192.168.1.201 'md5sum /usr/bin/mediaplayer'
   ```
   期望：设备原版仍是 `8ffdebfd5459070b63ab84259b89bf7c`（110284 字节）；新产物 md5 不同。

2. **bind-mount 热替换**（rootfs 只读，禁止写 `/data`、`/etc/init.d/*`、刷机）
   ```bash
   scp -o BatchMode=yes mediaplayer root@192.168.1.201:/tmp/mp.new
   ssh root@192.168.1.201 'chmod +x /tmp/mp.new && mount --bind /tmp/mp.new /usr/bin/mediaplayer && /etc/init.d/mediaplayer restart'
   ssh root@192.168.1.201 'grep mediaplayer /proc/mounts'
   ```
   期望：挂载行存在；`ubus -t 5 call mediaplayer player_get_play_status` 返回 code 0。

3. **能力位上报与服务端路由**
   ```bash
   curl -s "http://127.0.0.1:8907/api/state?speaker=living" -H "Authorization: Bearer 1First~Strike" | grep -o '"window_pull":[^,}]*'
   curl -s "http://127.0.0.1:8907/api/device/window?speaker=living&after=186016&n=20" -H "Authorization: Bearer 1First~Strike"
   ```
   期望：`window_pull:1`；服务端日志不再出现 living 的「窗口续推」整窗下发
   （用户点播/切歌的 REPLACE_ALL 仍会有）。`play_status_json` 的 `source` 在 App 歌单时为 `app`。

4. **141 首 App 歌单跨批无接缝**
   - 用米家 App 下发 141 首歌单（payload 带 `list_params`），确认首屏 20 首能播；
   - 播到第 18~19 首时抓取日志，期望 `loadmore: cloud +20 tracks`；
   - 连续观察 3 次取批，每次执行：
     ```bash
     ssh -o BatchMode=yes root@192.168.1.201 'ubus -t 5 call mediaplayer player_get_play_status'
     ```
     期望：`code 0`，`position` 连续增长、`audio_id` 不回退；
     `track_list` 长度最多 19~20 与真实队列无关，不要用倒数；
     `play_status_json` 的 `loadmore` 为 `cloud`。
   - 用 `player_play_index` 跳到新加入的曲目（如 29），回读 `audio_id` /
     `duration` 与 matool items 一致（duration 允许几十 ms 抖动）。

5. **服务端拉取路（LM_SERVER）**
   - 用服务端 `/api/play` 起一个 141 首队列（payload 无 `list_params`），
     `source` 应为 `music`、`loadmore` 为 `server`；
   - 播到第 18~19 首时抓日志期望 `loadmore: server +20 tracks`；
   - 服务端 `state/queue-living.json` 的 `hotmode.win_ids` 应随之增长，
     连续拉取 5 次能覆盖 42/141 首并正确绕回（第一批已验证服务端侧）。

6. **覆盖层期间位置不再被拉回 0**
   ```bash
   ssh -o BatchMode=yes root@192.168.1.201 'ubus -t 5 call mediaplayer player_get_play_status'  # 记主曲 position
   ssh -o BatchMode=yes root@192.168.1.201 'ubus -t 5 call mediaplayer mibrain text_to_speech "{\"text\":\"测试\"}"'
   ssh -o BatchMode=yes root@192.168.1.201 'ubus -t 5 call mediaplayer player_get_play_status'
   ```
   期望：覆盖层期间 `overlay:1`、`source:"tts"`、`audio_type:"TTS"`，
   `play_song_detail.audio_id` 仍是主曲、`position` 等于起播前记录的值（不回到 0）；
   播报结束后约 1~3s 内 `status` 回到 1、`source` / `audio_type` 回到起播前的值
   （音乐为 `music` / `MUSIC`），位置从原处继续；服务端 `journalctl -u xiaoai-mb`
   不应出现「设备停止…重新下发整窗」，也不应出现这一小段的播放写回。

7. **务必恢复镜像原版**
   ```bash
   ssh root@192.168.1.201 '/etc/init.d/mediaplayer stop; sleep 2; umount /usr/bin/mediaplayer; /etc/init.d/mediaplayer start'
   ssh root@192.168.1.201 'md5sum /usr/bin/mediaplayer'
   ```
   期望：回到 `8ffdebfd5459070b63ab84259b89bf7c`。必须先 stop 再 umount
   （进程 mmap 占用时 umount 会 EBUSY）。

## 电视直播 OOM 结论（与原厂等价）

- **现象**：播放高清视频 HLS 流（如供应商 CCTV relay 约 4Mbps h264，单 TS 分片 ~2.4MB/5s）时，进程在 VLC `prepare` 阶段 RSS 达 9.5–10.9MB，被 Linux 内核 OOM Killer 杀掉（SIGKILL 137）。
- **对照证实**：原厂 `mediaplayer` 在播放同一流时同样在 RSS ~10.5MB 被 OOM Killer 终止；设备总内存 58MB，用户空间在稳态仅剩 ~2MB 物理空闲。
- **结论**：这是**硬件与供应商高清流的物理上限**，非壳的缺陷；纯音频流（如本地 audio-only HLS，RSS 仅 6.0MB）可长时间稳定播放。
- **推荐方案**：若需恢复电视直播功能，建议在 NAS 端用 ffmpeg 对电视流做纯音频（audio-only）转码中继后再送音箱。

## audio-only HLS 滚动窗口崩溃定位（2026-12-28 夜，服务端侧修复）

audio-only 中继上线后设备 `mediaplayer`（`libxiaomimediaplayerlite.so`，静态 VLC 2.2）仍会在
播放 **47s~3min** 后 SIGSEGV，三次会话崩溃 PC/LR 页内偏移完全一致（0x11e0/0x2074）、
崩溃现场寄存器 `r4=r2=0x7fffffff`（INT32_MAX 参与运算）。两台设备同崩，与壳版本无关。

三个触发因素（服务端中继 playlist 形态，全部已修）：

1. **`EXT-X-INDEPENDENT-SEGMENTS`（→ `EXT-X-VERSION:6`）+ 滚动窗口 = 崩溃触发器**。
   ffmpeg 的 `independent_segments` flag 会让 playlist 写成 VERSION:6；VLC 2.2 处理
   该组合在直播滚动场景走到整数溢出崩溃。**bounded 流（不滚动）播同形态 3 分钟稳定**
   （对照实验：position/duration 正常走完 180s）。audio-only TS 天然 IDR 对齐，
   该标签零收益，中继 playlist 已去掉 → VERSION:3。
2. **MEDIA-SEQUENCE 长时间不滚**：滚动窗口 20×6s=120s 内 sequence 恒为初值，
   VLC 靠 sequence 前进识别新分片 → 播完初始窗口后认为"无新内容" → 缓冲耗尽 →
   `playback too late (…): flushing buffers` → 卡死。窗口已钳到 8（48s）。
3. **上游分片 403 造成输出 PTS 跳变**：IPTV CDN（ysp）按 Referer 放行分片且最老分片
   签名已过期；ffmpeg 不带头拉取会随机 403 → 音频缺口 → 输出 PTS 跳变 →
   设备时钟判定输入 late 185s。已加 `Referer: <上游 origin>` 并 `-live_start_index -3`
   （跳过最老 3 个分片起播，实测 403 归零、PTS 连续）。

修复后形态与源站（ysp）playlist 对齐：VERSION:3、无 INDEPENDENT、分片 6s、sequence 快速滚动、
无 PDT（VLC 不依赖它）。

## 已知环境差异

- **设备 musl 是 1.1.16**，工具链是 1.2（time64）：`compat_time64.c` 提供
  `__clock_gettime64`，内部用设备 32 位 `clock_gettime` 转换。
- 设备 `/lib/libubox.so`、`/lib/libubus.so` 被 strip 掉 section header，
  无法作为链接输入；因此静态链入自己编译的同版本库。
- 固件版本：1.82.10；ubus socket：`/var/run/ubus.sock`。
