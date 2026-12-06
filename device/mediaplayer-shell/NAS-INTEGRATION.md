# xiaoai-mb 侧集成方案：`control: "custom"`

> 状态：设计稿，待壳片 6d（miplayer wrapper 引擎层）落地并全量回归后实施。

## 前提

自研壳**替换**镜像里的 `/usr/bin/mediaplayer`（对象名不变，39 个 ubus 方法契约不变），
所以 NAS 侧的 ubus 调用形态与 `control: "ssh"` 几乎一致。`custom` 的价值不是换通道，
而是**解锁壳才有的增强**，并避免 NAS 继续按原厂的限制绕路。

## 配置

```jsonc
{
  "id": "living", "name": "客厅",
  "control": "custom",        // 新枚举：ssh 通道 + 壳能力集
  "ssh_host": "192.168.1.201",// 必填（校验同 ssh）
  "status_mode": "push"       // 默认 push：壳内置上报，不再依赖 state_reporter.sh
}
```

- `config.Normalize`：`custom` 隐含 `player=ubus`、要求 `ssh_host`；
  `status_mode` 缺省改 `"push"`（壳自己 POST `/api/device/state`，触发语义与
  `state_reporter.sh` 一致且事件延迟 ≤200ms）。显式写 `poll` 也允许（调试用）。
- `validate.go` 枚举加 `custom`；WebUI 设置页音箱 control 下拉加「定制播放器」。

## 解锁的行为差异（相对 `control: "ssh"`）

| 能力 | ssh（原厂） | custom（壳） |
|---|---|---|
| 队列编辑 | 惰性窗口：编辑只改权威队列，等设备换歌/临近窗尾才推窗（`queue_edit.go`） | **APPEND/INSERT_FRONT 直接下发，不打断当前曲**（壳片 4 实测）：壳不跳曲、不重播当前曲，NAS 编辑后立即返回 |
| 追加歌曲 `/api/enqueue` | 进待推窗（可能要等几分钟才生效） | `APPEND` 即时入设备窗口尾 |
| 「添加到下一首」 | 标脏等换歌 | `INSERT_FRONT` 即时 |
| 状态上报 | 依赖设备上的 state_reporter.sh（5s 轮询 ubus） | 壳内置（事件级 ≤200ms，位置异常/心跳同款语义）；设备少装一个 daemon |
| 直播暂停/恢复 | 设备 pause 会冻结在缓冲位置（观感滞后） | 壳原生「停拉流 / 重发追边缘」（对齐服务端 PauseLive/ResumeLive 语义） |
| 起播确认 startack | 设备可能静默忽略 seek/播放 | 壳回报真实引擎态 + 位置，`seekVerified` 复核更可靠 |

## 代码触点（实施时）

1. `internal/config/config.go`：枚举注释 + `Normalize`（custom→ssh 传输层 + push 默认）；
   `validate.go`：枚举白名单加 `custom`。
2. `internal/app/app.go`（`newPlayer`）：`custom` 复用 `ubusSSHPlayer`，但加
   `Enhanced bool`（或新类型 `customPlayer` 包一层）暴露 `AppendWindow/InsertFront`；
   `IsNoop` 不受影响。
3. `internal/app/queue_edit.go`：`s.player` 支持增强接口时**立即推 APPEND/INSERT_FRONT**
   （不等窗尾），其余路径保持惰性窗口不变（兼容 ssh/cloud）。
4. `internal/player/ubus.go`：新增 `PushWindowDelta(items, behavior)` ——
   `player_play_music` 的 payload 带 `play_behavior: APPEND|INSERT_FRONT`
   （壳片 3 已按契约解析 `payload.play_behavior`）。
5. WebUI：设备表单 control 选项 + 说明文案；状态页 push 来源显示「内置上报」。
6. 文档：`AGENTS.md` 目录节与 `docs/` 对应更新；`scripts/state_reporter.*` 对 custom
   设备变为可选（设置页提示）。

## 不做的事

- 不改 HA 集成契约（`/api/state` 字段不变）；
- 不为 custom 新增独立窗口/队列模型（权威仍在 NAS，壳只是更顺从的执行器）；
- cloud 设备完全不受影响。

## 依赖顺序

壳片 6d（引擎层换 miplayer wrapper）→ 片 7（镜像替换 + 全量回归）→ NAS 侧
`control: "custom"` → 联调（APPEND 不打断、push 上报、直播换台）。
