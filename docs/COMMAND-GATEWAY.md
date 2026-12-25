# 设备命令 Intent Queue（详细设计）

> 目标：把「高频率控制意图」在服务端合并成少量真实操作，且不牺牲界面的即时反馈。
>
> 范围：`play` / `next` / `prev` / `jump` / 直播频道切换。  
> 不在本期：`volume` / `seek`（已有各自的合并机制）、`enqueue`（每一条都有语义）。

---

## 1. 问题

一次「下一首」在服务端的真实路径：

```
next()
  → q.Move(1)
  → startCurrent()
      → resolve(直链)        ← 网络请求
      → player.PlayWindow()  ← SSH / MiNA
      → 回读设备状态          ← SSH / MiNA
```

连点 50 次时，现在会串行或并发地走 50 遍上述路径；`/api/play` 更重，还要先
`resolveTracks`（请求网易云）再走上面这一套。

只在 `player` 里加锁只能避免「同时握手」；**挡不住重复的重路径**。

---

## 2. 目标与不变量

1. 同一台音箱的控制意图在服务端合并，**重路径最多走一次（每批）**；
2. 合并发生在 `resolveTracks` / `resolve` / `pushWindow` **之前**；
3. 界面必须立即反映用户操作（乐观显示），不能被服务端的合并窗口拖成「点了没反应」；
4. 服务端执行结果仍然唯一权威，SSE 到达后以服务端为准；
5. 其他客户端（HA、自动化）不需要自己实现防抖。

---

## 3. 架构

```
WebUI / HA / 自动化
        │  只提交「意图」（不解析媒体、不碰设备）
        ▼
POST /api/play|next|prev|jump|live/play|live/line
        │
        ▼
Session.intentQ（每台音箱一个）
        │  quiet window（60ms）+ 合并规则
        ▼
单个 worker：执行聚合后的一条意图
        │
        ├─ play      → resolveTracks → q.Replace → startCurrent
        ├─ nav       → moveBy(delta) → startCurrent
        ├─ jump      → q.Jump → startCurrent
        └─ live      → StartLive / LiveStep
        │
        ▼
Session 状态 → SSE（含 intent_seq）→ WebUI / HA
```

**为什么放在 handler 层而不是 Session 方法里**：`/api/play` 的
`resolveTracks` 发生在 `Session` 之前；必须先把意图收进来，才能在解析媒体前合并。

---

## 4. Intent 模型与合并规则

### 4.1 意图类型

```go
type intentKind int

const (
    intentPlay   intentKind = iota // 建新队列并起播
    intentNext                     // 相对 +1
    intentPrev                     // 相对 -1
    intentJump                     // 绝对跳转
    intentLivePlay                 // 直播频道
    intentLiveStep                 // 直播分组内换台
)
```

每个意图带：

- `seq`：单调递增，用于 UI 与服务端对账；
- `done chan result`：调用方等待结果（被合并时立即返回）；
- `at`：入队时间（quiet window 用）。

### 4.2 合并状态

```go
type pending struct {
    play    *playReq   // 最新一次「建新队列」
    live    *liveReq   // 最新一次直播起播
    jump    *int       // 绝对值（相对 pending.play / 当前队列）
    delta   int        // next/prev 净位移
    waiters []waiter
    firstAt time.Time
    lastAt  time.Time
}
```

### 4.3 规则

| 新意图 | 合并动作 |
|---|---|
| `next` | `delta++`；若 `jump` 已存在，则 `jump++`（等价于先跳再下一首） |
| `prev` | `delta--`；若 `jump` 已存在，则 `jump--` |
| `jump(i)` | `jump = i`；清空 `delta`；若存在 `play`，保留并让 jump 作用于新队列 |
| `play(req)` | `play = req`；清空 `live`、`jump`、`delta`（旧队列上的操作作废） |
| `livePlay(ch)` | `live = ch`；清空 `play`、`jump`、`delta` |
| `liveStep(±1)` | `liveDelta += ±1`（与直播起播一起作为一个聚合） |

示例：

```
next ×5, prev ×2                 → delta=+3          → 一次移动 +3
next ×2, jump(10)                → jump=10           → 一次跳到 10
jump(10), next ×2, prev ×1       → jump=11           → 一次跳到 11
next ×3, play(歌单A), next ×2    → play=A, delta=+2  → 播 A 后移动 2（见 §6）
play(A) ×5                       → play=A（最后一条）→ 只解析/起播 A
live(ch1), live(ch2)             → live=ch2          → 只起播 ch2
```

### 4.4 净位移的执行

`moveBy(delta)` 不是循环调用 `next()`：

1. 按当前队列与 repeat/shuffle 规则计算目标下标（越界时按 `loop` 决定 wrap / 停止）；
2. `q.Move(delta)` 一次；
3. `startCurrent()` **一次**（整窗重推或单曲下发，只走一遍重路径）。

这样 50 次点击最终只有一次 `resolve + Play + 回读`。

---

## 5. 状态机与窗口

```
IDLE ──submit──► DEBOUNCE(60ms) ──到期──► EXECUTING ──完成──► IDLE
                    ▲                         │
                    └──── 新意图覆盖/累加 ◄─────┘（执行期间继续收）
```

- **quiet window = 60ms**：单个点击只多 60ms 延迟（无感）；一阵连点会在这 60ms 内
  聚成一条。
- 执行期间到达的意图继续合并，执行完再跑下一批。
- 上限：`pending` 只保留聚合状态，不保存原始请求列表，内存 O(1)。
- 每批执行完成后 `intentSeq++`，并随 `/api/state` 下发（见 §7）。

**为什么是净位移**：用户点 5 次 next + 2 次 prev，意图是「最终前进 3 首」；只保留最后
一次会丢掉用户的操作，全部执行又会走 7 遍重路径。

---

## 6. 与其它命令的关系

| 命令 | 处理 |
|---|---|
| `pause` / `resume` / `stop` | **不合并**，但通过 `Session.execMu` 与导航 worker 串行；保证「next 后立刻 pause」的顺序 |
| `volume` / `seek` | 走各自的时间窗口合并（HTTP 侧静默后只下发最后目标；DLNA 控制与内部同步调用不变），不进入导航队列 |
| `enqueue` | 不合并；如果以后发现连续入队也是重路径，再单独做批量 append |
| 调度器自动切歌 | 不经过 intentQ，但执行 `startCurrent` 时同样持有 `execMu`，避免和用户意图交错 |
| 队列编辑（remove/move） | 不合并；与 `execMu` 串行 |

`execMu` 锁序：`execMu → seekApplyMu → player`（与现有 `transportMu` 合并后保留一层保险）。

---

## 7. API 与对账

### 7.1 请求

现有端点不变，只把处理动作改成「提交意图」：

```
POST /api/next    {speaker}          → intent = next
POST /api/prev    {speaker}          → intent = prev
POST /api/jump    {index, speaker}   → intent = jump
POST /api/play    {…, speaker}       → intent = play
POST /api/live/play {key, line}      → intent = live
POST /api/live/line {line}           → intent = liveStep
```

（可选）后续增加 `delta` 参数，让前端把一阵连点压成一次 HTTP；本期不做也正确。

### 7.2 响应

```json
{
  "ok": true,
  "intent_id": "…",
  "status": "queued | applied | superseded | error",
  "seq": 42,
  "predicted": {
    "index": 7,
    "song_id": 186016,
    "name": "晴天",
    "artists": "周杰伦",
    "album": "叶惠美",
    "cover": "https://…"
  },
  "queue": { … }          // applied 时附带
}
```

- `queued`：已入队，`predicted` 是服务端按当前队列算出的目标；请求立即返回。
- `applied`：这条意图所在的批次执行完成（单次点击通常走这里）。
- `superseded`：被后续意图覆盖，立即返回；不报错。
- `error`：执行失败（媒体解析失败、设备拒绝等），附带原因。

**predicted 由服务端算**，不要求前端有完整队列：目标下标、歌曲元数据都从服务端
`queue` 取（不需要解析直链）。这样界面可以在 worker 还没执行时先显示目标。

### 7.3 状态对账

`/api/state` 与 SSE 增加：

```json
"intent_seq": 42
```

前端收到 `intent_seq >= 自己最后一个意图的 seq` 时，清除乐观状态，以服务端为准。

---

## 8. 前端乐观显示

### 8.1 状态

```ts
type OptimisticNav = {
  seq: number
  delta: number          // 本地累积
  jump?: number
  predicted?: Track      // 服务端/本地预测的目标曲目
  kind: 'nav' | 'play' | 'live'
  at: number
}
const navPending = ref<OptimisticNav | null>(null)
```

### 8.2 点击时

1. 立即更新本地显示：
   - `next/prev`：`navPending.delta += ±1`；用服务端返回的 `predicted` 或本地队列
     快照立即换标题/封面，进度归零，播放态保持；
   - `jump`：显示目标曲目并清掉 delta；
   - `live`：从 `liveGroups` 取目标频道，立刻换台标/频道名；
   - `play`：显示「正在打开…」，队列内容等 worker 解析完再换（无法凭空预测曲目）。
2. 发一个 intent（可选：客户端 80ms 合并后再发，减少 HTTP；服务端合并仍是权威）。
3. 播放条显示轻量状态：`切换中 · +3` / `正在打开…`，按钮保持可点（允许继续累积）。

### 8.3 收到服务端状态时

- `intent_seq >= navPending.seq` → 清除乐观状态，采用服务端 `current/index`。
- 如果服务端目标与预测不一致（例如队列在合并窗口内自动前进、或越过队尾），
  **直接吸附到服务端**，不弹错误（这是正常的对账）。
- 执行失败 → 清除乐观状态、刷新状态，并按现有 `play_error`/toast 展示原因。

### 8.4 为什么要「先显示再确认」

服务端合并窗口 60ms + 执行时间几百 ms；如果 UI 等 SSE 才动，连续点击会感觉
「按钮没反应」。乐观显示让每一次点击都有即时反馈，同时对账保证最终一致。

HA 没有这个问题（标准卡片会等 service 返回 + SSE 更新），不需要前端改动。

---

## 9. 失败与边界

| 场景 | 处理 |
|---|---|
| 批次执行时队列已空 | 返回 `error`；UI 吸附到服务端（idle） |
| 目标越界且 `loop=none` | 执行 `stopAtEnd`，UI 显示停止 |
| 合并期间用户切换了音箱 | 意图绑定提交时的 speaker，执行时若 session 仍存在才执行 |
| 请求 ctx 取消 | 意图仍可执行（用户可能只是 HTTP 超时），但不再等待结果 |
| worker panic | 恢复并记录日志；清空 pending，避免队列卡死 |
| 进程重启 | intentQ 不持久化；未执行的意图丢弃（与现在一致，重启本来就不自动播放） |

---

## 10. 测试计划

**纯逻辑（无设备）**

- 合并规则：next/prev 净位移、jump 覆盖、play/live 清空、jump 后再 next。
- 50 条混合意图 → worker 只执行 1 次（fake executor 计数）。
- 响应状态：queued / applied / superseded。
- `predicted` 计算：wrap、loop=none、空队列。

**集成（fake player + queue）**

- 5×next + 2×prev → 一次 `moveBy(+3)`，只调用一次 `startCurrent`。
- next 到队尾 + loop=none → `stopAtEnd`。
- play 后跟 next：先 play，再 move+start（两次重路径，明确接受）。
- pause 在导航批次后执行，顺序正确。

**前端**

- 点击立即换标题/封面；SSE 到达后一致。
- 预测与服务端不同（自动切歌）时吸附，不闪烁。

---

## 11. 分阶段落地

1. **服务端 intentQ + 合并 + predicted + intent_seq**（本轮核心）；
2. **前端乐观显示 + 对账 + 切换中指示**；
3. 可选：`volume/seek` 也迁入同一网关（统一入口）；
4. 可选：`enqueue` 批量化（一次推窗加入多首）。

---

## 12. 待确认

- `play` 与 `next` 混在同一批：是先 play 再 move（两次重路径），还是把
  `req.index += delta` 合并成一次？后者更快，但要求队列长度/顺序在解析后仍成立。
  默认先按「先 play 再 move」实现，简单可预期。
- quiet window 60ms 是否合适（可配置）。
- 是否需要在 UI 上区分「已合并」与「已执行」两种状态（推荐只显示一个轻量「切换中」）。
