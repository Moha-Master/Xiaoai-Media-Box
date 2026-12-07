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
│   ├── shell.c           # 39 个 ubus 方法 + 状态 + 参数解析（片 1）
│   └── compat_time64.c   # musl 1.2 → 1.1.16 的 __clock_gettime64 兼容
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
make          # 产出 mediaplayer-shell（ARM32, musl 动态, ~64KB）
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

### 设备侧可选配置（内置状态上报）

若使用内置推送上报（替代 `state_reporter.sh`）：
在 `/data/etc/mediaplayer_shell.conf` 写入：

```ini
report_url=http://192.168.1.122:8907/api/device/state?speaker=living
report_token=1First~Strike
hb_play=15
hb_idle=30
seek_tol=3000
```

不写此文件时内置上报自动静默关闭，不影响播放功能。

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
- **覆盖层存续期间不许向服务端漏 `status=0`**：引擎自然播完覆盖层音频会短暂报 0，而
  `status_poll` 检出 `ended` 再走恢复又有一拍延迟，这一帧 0 会让服务端误判"设备已停止"→
  重下整窗 → 当前曲从头播（3s 的 gap 窗口盖不住重开 302 直链的 2.5~4s）。现在两层防护：
  `effective_status` 在 `g_overlay` 期间把 0 压成 3（覆盖层的 0 本来就是过渡态），
  `overlay_finish` 恢复主播放器改用 `gap_hold_ms(8000)`（闹钟循环重放的是本地缓存文件，
  维持 3s 不变）。真恢复失败时窗口过期后照旧如实报 0，不掩盖故障。
- **空闲时覆盖层不许复活队列残留**：`player_play_operation stop` 只停引擎、不清壳的内存队列，
  所以 `overlay_start` 只在主引擎真的在播/暂停（status 1/2）时才 stash，否则会把队列里上一首
  "恢复"成正在播——表现为空队列下凭空放歌；新内容起播统一走 `overlay_cancel()` 作废旧 stash。
- **`player_play_operation` 必须支持 `action:"toggle"`**：机身播放/暂停键走
  `mphelper play_toggle` → `toggle`，缺了它按键静默失灵。语义：1→暂停、2→恢复、
  0 且队列非空→重新起播；直播下按"停拉流 / 重发 m3u8 追边缘"处理，不能走 `engine_pause`。

## 电视直播 OOM 结论（与原厂等价）

- **现象**：播放高清视频 HLS 流（如供应商 CCTV relay 约 4Mbps h264，单 TS 分片 ~2.4MB/5s）时，进程在 VLC `prepare` 阶段 RSS 达 9.5–10.9MB，被 Linux 内核 OOM Killer 杀掉（SIGKILL 137）。
- **对照证实**：原厂 `mediaplayer` 在播放同一流时同样在 RSS ~10.5MB 被 OOM Killer 终止；设备总内存 58MB，用户空间在稳态仅剩 ~2MB 物理空闲。
- **结论**：这是**硬件与供应商高清流的物理上限**，非壳的缺陷；纯音频流（如本地 audio-only HLS，RSS 仅 6.0MB）可长时间稳定播放。
- **推荐方案**：若需恢复电视直播功能，建议在 NAS 端用 ffmpeg 对电视流做纯音频（audio-only）转码中继后再送音箱。

## 已知环境差异

- **设备 musl 是 1.1.16**，工具链是 1.2（time64）：`compat_time64.c` 提供
  `__clock_gettime64`，内部用设备 32 位 `clock_gettime` 转换。
- 设备 `/lib/libubox.so`、`/lib/libubus.so` 被 strip 掉 section header，
  无法作为链接输入；因此静态链入自己编译的同版本库。
- 固件版本：1.82.10；ubus socket：`/var/run/ubus.sock`。
