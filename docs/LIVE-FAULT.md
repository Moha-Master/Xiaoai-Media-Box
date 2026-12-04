# 电视直播故障检测实测记录

> 这份文档回答一个问题：**服务端怎么知道「音箱的电视直播播不下去了」**。
> 结论来自 LX05（小爱音箱 Play，ROM 1.82.10）上的 7 轮故障注入、3612 帧
> 1 秒/帧设备采样（`player_get_play_status`）+ 2 秒/帧 `mediaplayer` CPU 采样
> （`/proc/<pid>/stat` 的 `utime+stime` 增量）+ mock 源站的请求流水。
>
> 结论直接决定了 `internal/live/probe.go` 与 `internal/app/live.go` 的判定逻辑，
> 改代码前先把本文看完，尤其是 §2 与 §5。

---

## 0. 一句话结论

**设备说的「在播」不能证明有画面，设备说的「停了」也不能证明源坏了。**
唯一能独立证实的故障是「源站坏了」，所以自动换线只由**服务端源探测**授权。

---

## 1. 直播是直连，服务端不在数据路径上

`player.Play(ctx, url, t)` 把 m3u8 地址交给设备，设备直连源站取流。
服务端不经手一个字节，因此**拿不到「设备是否还在取流」这个信号**——
这与音乐不同（音乐的 `/s/<songID>` 由设备来取，服务端天然站在中间）。

---

## 2. `status` 语义表（`player_get_play_status`）

直播态返回体只有 `{"status":N,"volume":N,"loop_type":1}`，**没有 `play_song_detail`**
（无 `audio_id` / `position` / `duration`），也**没有 `media_type`**。
`media` 参数（`{}` / `{"media":"common"}` / `{"media":"app_ios"}`）返回完全相同。

| 情形 | `status` | `mediaplayer` CPU |
|---|---|---|
| 空闲 / `stop` / 程序 `pause` | 0 | ≈0.5 jiffies/s |
| **真在放音**（本地 HLS、外网 HLS、mp3 一致） | 1 | **14–16.5** |
| 起播即坏：404 / 200+JSON / 200+HTML / 空清单 / 截断 / 垃圾字节 / 拒连 / DNS 失败 / 自签证书 | **0**（部分先 1 一秒） | ≈0 |
| **播着断流**（清单+分片同时 404） | **1 坚持约 81 秒** | **14–15 同样坚持** |
| **播着清单冻结**（僵尸流） | 1 持续 >120s **未回落** | 未下降 |
| **播着分片全 404** | 1 持续 >108s **未回落** | 未下降 |
| 源挂起（TCP 连上不给数据） | **1@+1s** | — |
| 播放器进程崩溃 | `ubus call` 阻塞约 7 秒，新 PID 后为 0 | 0 |

三条推论：

1. `status=1` 只代表「接了任务」，**不代表有数据**（hang 场景当秒就是 1）；
2. 断流后设备有 **81 秒双重盲区**，僵尸流/分片丢失甚至永远不承认；
3. CPU 与 `status` **同步塌陷**，不比它更早——CPU 只适合区分进程死活与诊断，
   不值得为它改固件交付。

`status=3` 只在真实外网线路失败时被观察到两次（11:42、11:45），7 轮实验
（含逐字复现现场动作序列）**一次未复现**，语义未定位。设计上按「`!=1` 即可疑」
处理，不需要为它定义专门含义。

---

## 3. 「用户主动停」无法与「设备侧异常停」区分

面板键、语音暂停、播放器崩溃**都落 0**。刷机机上把四条可能的按键通道全试过：

| 通道 | 结果 |
|---|---|
| `/dev/input/event0` 直读 | 打开成功但**永不返回数据**（`touchpad` 进程 `EVIOCGRAB` 独占） |
| `ubus listen`（180 秒） | **0 字节**，按键不产生任何广播 |
| `logread` | 该固件**不存在**这个命令 |
| `/tmp/stat_points_rom.log`（埋点） | **0 字节**，`statpoints_daemon` 没运行 |

原厂机更不用说。所以 `status != 1` **不能作为自动动作的授权**——
否则用户在夜里按一下暂停键，系统会自作主张把电视重新打开。
这也解释了为什么 `ResumeLive` 必须重发 m3u8：**URL 模式下 pause 就是把播放器拆掉**，
`player_play_operation{play}` 恢复不了（实测 12 秒后仍是 0）。

唯一可用的折中是 `sawPlaying`：先报过在播、后来又不播才算用户停；
起播失败（从未报过在播）仍然照常换线。

---

## 4. 设备看门狗：不要加密轮询

```
/etc/crontabs/root:  */10 * * * * /usr/bin/check_mediaplayer_status
check_mediaplayer_status: ubus -t 10 call mediaplayer test || /etc/init.d/mediaplayer restart
```

1 秒/帧的 ubus 采样期间观察到 **4 次 `mediaplayer` 进程重启**（12:46 / 13:00 /
13:03 / 13:05），时刻不符合 10 分钟周期——采样洪水挤掉了 `test` 的 10 秒窗口。
另外 `procd` 的 `respawn 3600 5 0` 会在真崩溃后拉起新进程（PID 变化）。

因此：**`status_poll` / `report_interval` / `poll_burst` 一律不许为了「早点发现断流」加密**；
任何基于 `/proc/<pid>` 的探针都要处理 PID 变更；设备读操作必须带短超时，
一次 ubus 阻塞不得判成断流。

---

## 5. 源探测判据（`internal/live/probe.go`）

一次 GET、8 秒超时、只读前 8KB（实测清单约 3.2KB），按顺序判定：

| 观察 | 判定 | 依据 |
|---|---|---|
| 连接失败（DNS/超时/拒连/TLS） | `unreach` | — |
| HTTP 非 2xx | `dead` | — |
| **body 首行不是 `#EXTM3U`** | `dead` | 现场线路 1：HTTP **200** + `application/json` + 中文错误文本 |
| 含 `#EXT-X-STREAM-INF` | `live`（master） | 线路 3 是 master，要求序号前进会误杀 |
| 直播清单出现 `#EXT-X-ENDLIST` | `dead` | 直播不该有收尾 |
| `MEDIA-SEQUENCE` 在 `max(3×TARGETDURATION,30s)` 内未前进 | `zombie` | bestv 实测每 10 秒 +1，可靠 |

**绝不缓存 302 之后的地址**：migu 型线路的签名绑定 `client_ip` 与时间戳，
缓存等于拿服务端出口 IP 的签名去投毒。

**已知盲区（直连架构无解，不要假装覆盖）**：

- 服务端探测健康、设备却连不上（migu 型——签名 URL 里的 `client_ip` 是服务端的出口
  IPv6，设备拿着它去连必然被拒）；
- 用户主动停、播放器崩溃（与断流同形，见 §3）。

要覆盖这两类只有一条路：**HLS 中继**（让「设备是否持续取流」成为可观测量）。
代价是所有直播流量收敛到单出口 IP，会加剧上游限流；`AGENTS.md` 已预留位置，
但当前决定保持直连。

---

## 6. 换线动作（`internal/app/live.go`）

- 触发：同一线路**连续 2 次**判坏（`probe_seconds` 默认 20 → 最迟约 28 秒动手，
  一次网络抖动不切）；
- 选线：从当前 +1 起环形、跳过本轮已试过的，**每次回查 `Snapshot().Channel(key)`
  取新地址**（`liveRef.url` 是快照，签名会过期）；
- 全失败：清理已试集合、回第 1 条，按 `30s → 1min → 2min → 5min` 退避，
  退避期间不探测（该聚合器故障本就是暂时性限流，且会自愈——13:08 复测线路 1
  已恢复 `MEDIA-SEQUENCE` 前进）；
- `halted`：曾报在播 → 现在不播 → 停手（不换线、不再探测），任何服务端写操作清除。

`live` 块新增字段：`fault` / `fault_reason` / `line_switches` / `last_switch_at` /
`probe_state` / `probe_checked_at` / `lines_tried`；`stalled`（恒 false 的死逻辑）已删除。

---

## 7. 复现实验（未入库）

夹具是临时搭的，没有提交：一个可控故障源（正常 / 僵尸清单 / 分片 404 / 断流 /
挂起 / 200+JSON / 自签 TLS）+ ffmpeg 1 秒分片生成器 + 设备侧 1 秒采样。
要重做时注意：

- 采样间隔别低于 5 秒/帧（§4 的看门狗）；
- 实验期间只允许一个驱动脚本，`kill` 要杀**最内层**进程（曾因只杀 wrapper
  导致两个驱动并发 4 分钟，数据作废）；
- 现场等价条件：`media=app_ios` + `type=1` + `duration=0`（cloud 通道）。
