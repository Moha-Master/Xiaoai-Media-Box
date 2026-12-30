# DLNA 投屏接入（服务端 DMR + 音频转码）

2026-12-21 完成 M0（媒体管线）+ M1（最小 DMR）。目标：手机 / PC / B 站等 DLNA 控制点
投屏到 **xiaoai-mb 服务端**，服务端把源流转成 audio-only HLS 短分片，再像音乐/直播一样
下发给音箱的 `mediaplayer`。设备不再直接碰 321MB / 99 分钟的单 MP4——那种流在设备侧
`prepare` 阶段 RSS 会从 6.5MB 涨到 16MB 被 OOM Killer 杀死（实测，见
`device/mediaplayer-shell/README.md`）。

## 架构

```
DLNA 控制点 ──SSDP/SOAP──► xiaoai-mb (DMR, LAN-only)
                              │  ffmpeg -vn → audio-only HLS 分片（6s/片，滚动窗口）
                              │  临时目录 <工作目录>/dlna/<streamID>/
                              ▼
                     GET /dm/<streamID>/index.m3u8
                     （LAN locator，匿名，Range 可用）
                              │
                              ▼
                     player_play_music（单曲 payload, cp.name="dlna"）
                              │
                              ▼
                       音箱 mediaplayer（source=dlna）
```

- 每台音箱一个 DMR：`UDN = uuid:00000000-0000-0000-0000-<speaker id>`（speaker id 是 12 位 hex），
  LOCATION = `http://<LAN IP>:<listen port>/dlna/<speaker id>/description.xml`。
- 一个音箱同一时刻只归一个来源：music / live / dlna 互斥。投屏起播会清队列并旁路音乐调度
  （不写回网易云、不推歌词），与直播同一套模型。
- `source=dlna` 仍进入 `/api/state` 的 `external` 块（HA 的 `media_player.source`
  用户契约不变），同时新增 `mode=dlna` 与 `dlna` 块（title/stream_id/mode/playing 等，
  **完整签名 URL 绝不下发**）。

## 配置

`config.json` 可选 `dlna` 块（**留空 = 启用**）。转码参数已迁到顶层 `relay` 块
（2026-12-30，DLNA 投屏与直播/网易云共用；旧配置里 dlna 块的同名键自动迁移）：

```json
"dlna": {
  "enabled": true,
  "advertise_ip": "192.168.1.122",
  "relay": true
},
"relay": {
  "mode": "auto",
  "max_seconds": 86400,
  "segment_seconds": 6,
  "window_size": 20,
  "ffmpeg": "/usr/bin/ffmpeg",
  "allow_private_upstream": true
}
```

| 字段 | 默认 | 说明 |
|---|---|---|
| `enabled` | `true` | false = 不监听 SSDP、不注册控制端点、不转码 |
| `advertise_ip` | 自动探测 | SSDP LOCATION 与媒体 locator 的 LAN IP；**不要填回环地址** |
| `relay` | `true` | 投屏内容经服务端 ffmpeg 转 audio-only HLS 再送音箱（紧内存设备必需，见下「为什么中继」）。**`false` = 设备直连原始 URL**：服务端零转码，但设备自己消化全量码率——只建议性能充裕的设备（智能屏等）关闭；直连下 instant seek 与截断续转自动失效，seek 走整条重发，上游 URL 的 SSRF 校验也跳过（消费方是设备） |

`relay` 块（转码参数，全部中继共用）：

| 字段 | 默认 | 说明 |
|---|---|---|
| `mode` | `auto` | `bounded`（`-t max_seconds`，有限 playlist）/ `unbounded`（滚动窗口+delete_segments）/ `auto`（URL 含 `.m3u8`/`.ts` 走 unbounded） |
| `max_seconds` | 86400 | bounded 流转码的 **runaway 保险丝**（ffmpeg `-t`）：有界内容到文件 EOF 自然停，保险丝只防被误判成有界的无限流跑飞。**不要调小**——旧缺省 1800 会把 99 分钟的视频砍成 30 分钟（B站实测事故） |
| `segment_seconds` / `window_size` | 6 / 20 | HLS 分片长度与保留片数。分片越大设备端内存越省、起播/换线越慢 |
| `ffmpeg` | `/usr/bin/ffmpeg` | 需支持 aac 编码与 HLS muxer（本机 8.0.1 验证） |
| `allow_private_upstream` | `true` | 允许拉 LAN/私网源（投本地 NAS 内容需要）；回环、169.254/16、组播、CGNAT 永远禁止 |

改 `dlna` 块的 `enabled` / `advertise_ip` 会在管理页标记**需要重启**（SSDP 需重新绑定 1900）；
`relay` 块与其余配置保存即热生效——在播的流不受影响（参数在起流时烤进 ffmpeg 命令行），
新起的流按新参数走。

## 端点

| 路径 | 方法 | 鉴权 | 用途 |
|---|---|---|---|
| `/dlna/<speaker>/description.xml` | GET | 匿名 + LAN-only | UPnP root device |
| `/dlna/<speaker>/AVTransport.xml` 等 | GET | 匿名 + LAN-only | SCPD |
| `/dlna/<speaker>/control` | POST | 匿名 + LAN-only | SOAP：AVTransport / RenderingControl / ConnectionManager |
| `/dlna/<speaker>/event` | PUT/SUBSCRIBE | 匿名 + LAN-only | GENA 订阅（最小 LastChange NOTIFY） |
| `/dm/<streamID>/index.m3u8`、`seg-*.ts` | GET | 匿名 + LAN-only | 音箱取流，支持 Range |

**LAN-only**：`gate` 对非 `/api/` 路径默认放行（与 `/s/` 同一模式），但 DMR handler
自己按 `RemoteAddr` 过滤——只允许私网 / 链路本地地址，反代过来的 `127.0.0.1` 请求一律 403。
SSDP 用 `SO_REUSEADDR` 与同机 Home Assistant 的 SSDP 共存（已验证）。

实现的 SOAP 动作：`SetAVTransportURI / Play / Pause / Stop / Seek / GetTransportInfo /
GetPositionInfo / GetMediaInfo / GetDeviceCapabilities / GetTransportSettings /
GetCurrentTransportActions / GetVolume / SetVolume / GetMute / SetMute / GetProtocolInfo /
GetCurrentConnection*`；`SetNextAVTransportURI / Next / Previous / ListPresets` 返回空成功。

`Seek` 接受 `H:MM:SS`、`MM:SS`、秒数、`N%`：通过带 `-ss` 重启转码实现，不是设备侧 seek。

## SSRF 防护

控制点给的 URL 在交给 ffmpeg 前会：
1. 校验 scheme 只能是 http(s)；
2. 解析并校验**所有** DNS 结果（防 DNS rebinding 只看第一个地址）；
3. 自己跟随重定向（最多 5 跳）并逐跳校验，只把**最终 URL**交给 ffmpeg；
4. 禁止回环、链路本地（含 `169.254.169.254`）、组播、未指定地址、CGNAT 100.64/10；
   私网默认允许（可通过 `allow_private_upstream=false` 关闭）。

日志与 API 状态只输出 `uri_host`，不会输出带签名的完整 URL。

## 真机验证（2026-12-21，living）

测试实例跑在 `192.168.1.122:8928`，从 NAS 用 SOAP 模拟控制点：

| 项 | 结果 |
|---|---|
| SSDP 发现 | living/bedroom 都主动 GET 了 `description.xml` |
| SetAVTransportURI（30s 本地音视频文件） | `status=1`、position 持续前进、`source=dlna`、RSS 稳定 6.8MB |
| Pause / Play / Stop | 设备 `status` 依次 2 / 1 / 0；`GetVolume/SetVolume/GetPositionInfo` 正常 |
| 有界（bounded） | 正常，分片落盘、播完 2 分钟后自动清理临时目录 |
| 无界（unbounded，真实 HLS 直播源） | `status=1`、position 前进、RSS 稳定 6.6–7.0MB，无内存爬升 |
| `/api/state` | `mode=dlna` + `dlna` 块正确推送 |

## B站投屏实测与对策（2026-12-21，living）

用 B站 App 投屏（直播回放，真实时长 5949s）打出来的一串坑，全部实测确认：

1. **B站的 DIDL 元数据不带 duration**：item 里只有 title/storageMedium/
   writeStatus/longDescription/res，没有 `duration` 属性。其它渲染器（电视等）
   能显示时长是因为**它们自己探测流**，不是控制点给的。对策：服务端用
   ffprobe 探测上游时长（`Stream.ProbedDuration`），`GetPositionInfo` 的
   `TrackDuration` 与 `/api/state` 的 `dlna.duration_ms` 都走它。
2. **B站 CDN 拒绝浏览器头**：同一条签名 URL，ffprobe 不带任何头 ~8s 探测成功；
   带 Chrome UA/Referer 直接断连（`End of file`）。**ffprobe/ffmpeg 都不要加
   UA/Referer**（签名参数里已有 `ua=tvproj`，CDN 按它结算）。
3. **探测必须异步**：同步等 ffprobe 会把 SetAVTransportURI/Seek 拖到 15~25s，
   控制点超时、拖动显得无效。现在探测在后台跑（20s 超时），完成后写入
   `probedMs`；控制点每秒轮询 `GetPositionInfo`，几秒后自然捡到时长。
4. **B站 CDN 会掐长连接**：`-ss` 续转的管线实测在 ~306s 内容处被上游截断，
   ffmpeg 把截断当 EOF **干净退出（code 0，无日志）**，playlist 停在 51 个
   分片；设备耗尽分片、重试 404 五次后引擎放弃（表现为「投屏播几分钟后
   无声、进度条停走」）。done handler 现在对 bounded 流做**截断检测**：
   干净退出但 playlist 覆盖 < 探测时长−30s → 回调 `OnBoundedTruncated`，
   app 层从「offset + 覆盖 − 2s」**断点续转**并重新下发设备（间隙约几秒；
   覆盖 < 60s 视为续转风暴，放弃）。注意：done handler 只在 `err != nil`
   时打「ffmpeg 退出」日志——干净退出是静默的，排查时别被它骗了。
5. **设备位置是心跳式的**（播放中 ~20s 一报），B站每秒轮询：`dlnaStatus`
   在播放且未暂停时按「上次上报 + 本地流逝时间」插值，否则 RelTime 一跳一跳。
6. **日志卫生**：DIDL 元数据里的 `<res>` 是带签名的播放地址（deadline 可查），
   任何进 journal 的元数据都必须先抹掉 URL。调试期结束后元数据片段日志已移除
   （只保留起播一行的标题）；ffmpeg 报错里的 URL 由 `sanitizeLog` 去掉签名。
7. **探测结果按 URI 缓存 + 流间继承**：并发探测会被 B站 CDN 限速（同 IP 同
   签名 URL 多路连接互相拖慢，实测 7.6s 的探测被拖过 20s 超时）。现在同一
   URI 只探一次（`Pipeline.probedByURI`，FIFO 8 条），seek/断点续转直接继承，
   分母不再随「哪条流活着」闪烁；`Stream.Stop()` 同时取消在飞的探测协程。
8. **instant seek（分段级即时跳转）**：有界流的 seek 不再重启转码管线——
   管线一直在后台往本地写分片，拖动目标落在已转范围内时，只把设备重新指向
   `index.m3u8?from=<分片>` 的动态视图（设备每几秒重拉、跟着增长，转完带
   ENDLIST），显示 offset = 目标分片前的累计时长（`castRef.offset` 机制复用）。
   实测 Seek 从 10~30s 降到 **0.09s**（含设备下发 ~190ms），全程不碰 CDN、
   不产生 SOAP fault。目标超出已转范围 / 无界流 / 下发失败才回退整管线重启。
   **显示冻结（seek freeze）**：设备引擎重启要几秒（远拖整管线重启要几十秒），
   期间回报的还是旧视图位置——「旧位置 + 新 offset」会算出离谱值，按旧位置
   如实报又会让控制点的乐观 UI 被「拉回旧位置」闪一下。现在 Seek 入口就把
   显示**冻结在目标值（不推进）**。冻结期间 `CurrentTransportState` **保持
   PLAYING、不覆盖成 TRANSITIONING**：实测（2026-12-21）B站看到 TRANSITIONING
   会停读 RelTime、切去轮询 GetTransportInfo 等状态翻转，进度条停在旧值不放；
   保持 PLAYING + 冻结目标位（UPnP 渲染器 seek 期间的常见做法）反而让进度条
   在 Seek 后 ~1s 就跳到目标位、先于声音到位。
   **冻结解除有三道闸 + 一根保险丝**（少一道就出过实测的 seek 风暴）：
   ① 没有投屏起播/seek 重启在进行（`castBusy`）；② 设备帧比冻结时刻新；
   ③ 帧的 audio_id 与当前投屏流一致（`8e15 + 流 id 前 12 位 hex`；壳侧对
   16 位 SongID 按 `%lld` 转字符串，2026-12-21 实测逐字符一致）。
   缺③的后果：重启期间旧流的残留帧（分片 404 停顿、引擎收尾）同样「比冻结
   时刻新」，拿它们解除冻结会让显示弹回旧位置，B站看到位置归零以为续播失败、
   **再补发进度 Seek**，形成「重启→弹回→再补发」风暴（实测 30s 内 3 次重启、
   控制点 UI 卡异常态一分多钟）。保险丝：45s（比最长合法重启还长）强制解除，
   防归属永远对不上时显示卡死。instant seek 换视图但流不变（audio_id 相同），
   残留帧由**位置上限**兜住：显示位置高出冻结值 60s 以上必是旧引擎残留帧。
   效果：进度条从松手起停在目标位，声音到位后无缝继续——没有拉回闪烁，
   也没有设备接棒时的回跳（instant 路径会把冻结对齐到分片起点，接棒差 ≤2s）。
   失败路径（起播 fault）会解除冻结，显示回到设备真值。
   **起播 / seek 重启 / 停止都走 `dlnaStartMu` 串行**：防止两个管线同时启动
   互杀流（先者报错 → SOAP fault → 控制点轮询循环永久冻结）。
   **SOAP fault 会让 B站 App 的轮询循环永久冻结**（UI 停在拖动值、不再问
   RelTime），所以「不出 fault」比「fault 了怎么办」重要得多。
9. **截断续转的续点 = 用户视角位置**（`castRef.offset + 设备最近上报位置`），
   不是转码前沿：instant seek 后用户可能离前沿很远，从前沿续会把已看内容跳掉。
10. **EXTINF 解析的尾逗号坑**：`#EXTINF:6.0,` 的时长 token 带尾逗号，直接
    `ParseFloat` 恒失败 → 覆盖时长恒为 0 → 截断检测会在每次正常完成时误报
    续转（无限重转循环）。解析必须先截到逗号。单测 `TestParsePlaylistLocateSegment`
    兜着。
11. **起播后头十几秒的 00:00/00:00 是预期行为**：B站 DIDL 不带 duration（第 1 条），
    分母靠 ffprobe 异步探测（B站 CDN 对探测请求响应慢，~8s）；同一 URI 第二次
    投屏命中探测缓存立即显示。此窗口内的进度调节走「整管线重启 + 冻结」路径
    （已串行化、不出 fault），行为正常；起播后 B站会补发一次「手机端进度」Seek，
    冻结保证这段时间显示停在目标位（见第 8 条的解除三道闸）。
    注意：**每次投屏都会重新探测**——B站每次重签播放 URL（签名/deadline 不同），
    按 URI 的探测缓存必 miss。好在探测与首分片等待并行，TrackDuration 从第一次
    轮询起就是对的（实测 1:39:09），00:00/00:00 只是 B站页面在 SetAVTransportURI
    响应前的自身状态。

12. **起播全流程实测时序（2026-12-21，B站投屏 + 手机已有进度）**：
    ```
    T+0s    点击投屏 → SetAVTransportURI 到达
            服务端：解析 URL → ffmpeg 起跑（并行 ffprobe 探测时长 ~8s）
            → 等首分片（CDN Range 响应，1~27s 视缓存状态）
    T+9s    管线就绪 → 下发 locator → 返回 ok（B站页面结束 00:00/00:00）
    T+10s   Play → ok；设备引擎起播（从 0），首帧上报
    T+11s   B站首次轮询 → 进度条同步到设备实际位置（00:0X）
    T+11~19s B站补发「手机进度」Seek（延迟 2~8s 不定，协议上必须在
            SetAVTransportURI 响应之后）→ 冻结在目标位（~1s 内进度条可见）
            → 目标超出已转范围 → 整管线重启（CDN 冷/热 1~27s）
    +2~5s   重启完成 → 新 locator 下发 → 设备引擎重启 → 声音跳到手机进度位
    +1~2s   设备新帧（新 audio_id）→ 解除冻结 → RelTime 从目标位继续 +1/s
            → B站进度条跟随，进入稳态（此后拖动 = instant seek ~0.1s）
    ```
    **「从 0 起播几秒再跳到手机进度」的开头段无法消除**：B站的进度补发只能在
    SetAVTransportURI 响应之后（控制点要先确认渲染器接受 URI），且延迟 2~8s
    不定——服务端无法在响应前知道手机进度；「延迟下发设备等 Seek」的宽限窗口
    方案因 Seek 延迟不定而不可靠，还会拖累无续播场景的起播。

## 与设备侧 `dlna-render` 的关系（迁移待办）

设备上的 DMR **只有**自研 `xiaoai-dlna-render`（原厂只有 `upnp-disc` 控制点工具）。
本服务 DMR 验收通过后，必须**二选一**，不能两个都开：两个 DMR 都会回 M-SEARCH、
都宣称「小爱音箱」，控制点会看到两个同名渲染器，投给谁全靠运气。

**2026-12-21 已完成设备侧切换**：从 `xiaoai-lx05` 镜像移除三件套
（`usr/bin/dlna-render`、`etc/init.d/dlna-render`、`etc/rc.d/S75dlna-render`），
重打 `rootfs2_custom.img` 并刷写 living(192.168.1.201) / bedroom(192.168.1.202)；
设备上 `dlna-render` 已不存在，只保留 `upnp-disc` 与壳的 `source=dlna` 上报。
正式实例 `192.168.1.122:8907` 随后实测：SOAP 投屏 `status=1`、position 前进、
`source=dlna`、`/api/state` 同时给出 `mode=dlna` + `dlna` + `external(source=dlna)`，
Stop 后回到 `mode=music`。

`xiaoai-lx05` 的 `docs/DLNA-RENDERER.md` 与 `AGENTS.md` §11 已标注退役，仅作历史记录。

## 已知限制（M2 再做）

- GENA 只发最小 LastChange，不维护完整状态变量表与 SUBSCRIBE 续期。
- 多控制点 session ownership 未实现；后一个 `SetAVTransportURI` 直接覆盖前一个。
- WebUI 没有专门的投屏控制页（`/api/state` 已有 `dlna` 块，HA 可消费）。
- 测试实例的设备状态仍上报给生产实例，所以测试实例的 `GetPositionInfo` 位置为 0；
  正式部署后设备回报同一实例，位置正常（已实测前进）。
