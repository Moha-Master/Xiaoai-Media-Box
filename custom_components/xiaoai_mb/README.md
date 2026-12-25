# Xiaoai Media Box (Home Assistant 集成)

配套 `xiaoai-mb` 服务（本仓库根目录）的 HA 控制器。
**集成只做控制面**：网易云、队列、直链、设备通信都在 `xiaoai-mb` 里，HA 这边
只有 config flow + coordinator + `media_player` 实体。

## 安装

仓库采用 HACS 标准布局（根目录 `hacs.json` + `custom_components/xiaoai_mb/`）。

**方式一：HACS（推荐）**

1. HACS → 集成 → 右上角菜单 → 自定义存储库，填入本仓库地址，类型选「集成」；
2. 搜索 `Xiaoai Media Box` 并安装；
3. 重启 Home Assistant。

**方式二：手动**

1. 把 `custom_components/xiaoai_mb/` 整个目录复制到 HA 的 `custom_components/` 下：

   ```bash
   # 例：Docker 容器部署时复制进挂载的 config 目录
   cp -r custom_components/xiaoai_mb <HA_CONFIG_DIR>/custom_components/
   ```

2. 重启 Home Assistant。
3. 「设置 → 设备与服务 → 添加集成 → Xiaoai Media Box」，填 `xiaoai-mb` 地址
   （默认 `http://192.168.1.10:8088`）和**访问密码**，下一步会列出所有音箱，**多选**，
   每台生成一个独立设备。

### 访问密码

`xiaoai-mb` 启用访问密码后，集成的所有请求都会带 `Authorization: Bearer <密码>`。
地址或密码变了，**不需要删掉重加**：在集成卡片上点「重新配置」（Reconfigure），
修改地址/密码后保存即可，集成会自动重载。

如果服务端还没设置密码，配置流程会提示「请先在 WebUI 设置访问密码」——
服务端在未设密码时对除 WebUI 外的所有接口都返回 403，这是预期行为。

## 能做什么

- **一个配置条目管理一台 xiaoai-mb、多台音箱**：每台一个独立 `media_player` 设备，
  队列/状态/音量互不干扰；
- **Media Browser**：根节点下分「网易云音乐 / 电视直播」两个文件夹；
  - 网易云音乐：搜索、当前队列、每日推荐、排行榜（每个榜单可展开）、新碟上架（每张专辑可展开）、心动模式、我的歌单；
  - 电视直播：按订阅里的分组列出频道，点频道即起播（多线路由服务端自动选路/换线）；
  - 榜单 / 专辑 / 歌单都是**点一下整单播放、展开看曲目**；曲目点一下单曲播放；
  - 「当前队列」点任意一首是**在当前队列里跳播**（`jump:<index>`），不是新建队列；
  - 「心动模式」下两个入口和歌单一样是**点一下就播**：从红心歌单随机挑一首，或从当前歌为种子；
  - 点歌单直接整单播放，点曲目单曲播放；
- **播放模式**：`REPEAT_SET`（关闭 / 列表循环 / 单曲循环）+ `SHUFFLE_SET`（随机），
  两者正交，落到 `xiaoai-mb` 的 `/api/mode`；
- **进度跳转**：`SEEK` → `/api/seek`（设备 `player_set_positon`，服务端按通道能力确认：
  轮询通道回读、推送通道等下一帧核验，不自动重发）；卡片上的进度条可以直接拖；
- **静音**：`VOLUME_MUTE` → `/api/mute`。设备没有独立 mute 接口，所以是
  「音量置 0 + 记住原值」；`volume_level` 在静音期间保持原值，不会被拽到 0；
- **加入队列**：`MEDIA_ENQUEUE` → `/api/enqueue`，`enqueue: next` 插到当前曲后面、
  `enqueue: add` 加到队尾，**都不打断正在播的这一首**（内部靠“重推整窗 + seek 回原位”）；
- **TTS / 播报**：`tts.speak` 与 `media-source://` 媒体 id 走设备**覆盖层**
  （`/api/tts`）：音乐队列不动、播完自动回原曲原位置，播报期间实体属性
  `overlay: true`（见下方「TTS / 播报」一节）；
- **红心**：每台音箱一个 `switch.<speaker>_红心`，state 就是当前曲是否已收藏，
  `turn_on` / `turn_off` 直接调网易云收藏接口（HA 的 media_player 没有 LIKE 这个
  feature，所以只能做成独立实体）；`media_player` 上也有一份 `liked` 属性；
- **心动模式**：媒体浏览器「网易云音乐 → 心动模式」下的两个入口，**和歌单一样点一下就播**：
  拿种子歌向网易云要一批推荐、**替换**当前队列，之后由服务端无限续杯。
  「从当前歌曲出发」会把种子排第一并把进度拉回原处（先把手头这首放完再过渡），
  「从红心歌单出发」从「我喜欢的音乐」里随机挑一首当种子。执行完队列 `source`
  会显示 `心动模式·<种子>`；
- **闹钟音量**：每台音箱一个 `number.<speaker>_闹钟音量`（0-100），走云端
  `alarm.alarm_set_volume`，与播放音量/静音互不影响；设备需要在配置里带 `device_id`；
- **起播失败告警**：`xiaoai-mb` 每次下发都会等设备「认领」这首歌（回读里
  `audio_id` 对得上**且**位置真的在走）。窗口内没确认就先补发一次，再不认就判
  **起播失败**：队列停在原地不推进、这一笔不写网易云播放记录。HA 侧表现为
  `play_error=true`，附带 `play_error_label` / `play_error_reason` /
  `play_error_song` / `play_error_at`（设备重新接上后自动变回 `false`，无需干预）。
  典型场景：版权/VIP 曲目取不到直链、设备被闹钟或 DLNA 占住、`mediaplayer` 卡死。
  实体**不会**因此变成 unavailable——还得留给你点播放重试。它与 `unreachable` 是
  两件事：后者是「问不到设备」，前者是「设备答了、但没真的播」。自动化示例：

  ```yaml
  - trigger:
      - platform: state
        entity_id: media_player.bedroom
        attribute: play_error
        to: true
    action:
      - service: notify.mobile_app_pixel
        data:
          title: 音箱没出声
          message: >-
            {{ trigger.to_state.attributes.play_error_label }}：
            {{ trigger.to_state.attributes.play_error_reason }}
  ```
- **电视直播**：直播时 `media_player` 显示**频道名 / 台标 / 节目单**，媒体元数据
  遵循服务端「频道优先 / 节目优先」设置（WebUI 设置页或服务端配置 `live.display`）；
  上一首/下一首在直播态是**同分类内换台**；暂停/继续有直播语义（继续 = 重新拉最新流）；
  节目进度条只读（直播态自动去掉 `SEEK` 能力）；
- **媒体信息**：每台音箱一个 `sensor.<speaker>_media_info`（旧版叫「歌词」，
  升级时自动原地改名）：音乐时 state 是**正在唱的那一行**，电视直播时是**当前频道**；
  属性按内容源区分（音乐：`song_id` / `next_line` / `line_index` / `line_count`；
  直播：`program_title` / `program_next` / `line` / `lines` / `fault` / `line_switches` 等）；
- **搜索**：进入「网易云音乐 → 搜索」后顶部有搜索框；`media_player.play_media` 传纯文本
  （如 `晴天`）也走 `xiaoai-mb` 搜索；Assist 的「播放 晴天」意图同样走这条路
  （`HassMediaSearchAndPlay` → `search_media`）；
- **状态同步靠 SSE，不靠轮询**：集成连上 `xiaoai-mb` 的 `/api/events`，xiaoai-mb 只在"真变化"时推完整快照，
  HA 收到就刷新实体（`event_stream` 属性可看当前是 `connected` 还是 `polling`）。
  流断了自动指数退避重连，期间退回 60 秒兜底轮询，功能不瘸；
- 进度条：HA 用 `media_position` + `media_position_updated_at` 本地插值。
  锚点只在**带 `position_ms` 的 state 快照**到达时更新（SSE state 帧 / `fresh=1` 回读 /
  兜底轮询）；歌词帧也会刷新实体，但不带新位置，绝不能拿它当锚点。传输/切歌类
  操作后立即 `fresh=1` 强制回读，不等下一帧；
- 音量：`VOLUME_SET` → `xiaoai-mb` `/api/volume`（和米家控制的是同一个设备全局音量）。
  音量与进度跳转是连续操作：服务端按时间窗口合并只下发最后目标，集成这边不逐次
  `fresh=1` 强拉，状态由 SSE 回流。

## 心动模式怎么用

在媒体浏览器「网易云音乐 → 心动模式」里点「从红心歌单出发」或「从当前歌曲出发」即可；也可以直接调 `play_media`：

```yaml
# 卡片按钮 / 自动化：从红心歌单开始心动
- service: media_player.play_media
  target:
    entity_id: media_player.hou_ting_xiao_ai_yin_xiang_play
  data:
    media_content_id: hotmode:liked
    media_content_type: playlist
```

「从当前歌曲出发」在队列为空时会报「当前没有在放的歌」，这是预期行为——
没在放的时候用「从红心歌单出发」。

## TTS / 播报（覆盖层播放）

`speak` 服务（`tts.speak`）与任何带 `media-source://` id 的 `play_media`
（包括 `announce: true` 的调用）都走音箱的**覆盖层**通道，而不是音乐队列：

```yaml
- service: tts.speak
  data:
    message: "大门有人按门铃"
    media_player_entity_id: media_player.hou_ting_xiao_ai_yin_xiang_play
```

行为（服务端 `/api/tts`，设备侧 `player_play_url type=1 media=mibrain`）：

- 音箱临时借用主引擎播报，**音乐队列一个字不改**；播完自动回**原曲原位置**
  （原来在暂停就回到暂停态）；
- 播报期间实体属性 `overlay: true`，自动化可据此判断「正在播报」
  （例如播报完再恢复什么）；音乐进度条会冻结在打断点，恢复后不回跳；
- 播报期间不写网易云播放记录、不会误切歌；
- 覆盖层期间手动切歌 / 停止 / 点播放别的歌会**顶掉**播报（不恢复被打断的队列以外内容）；
- 依赖服务端 ≥ 本版本（`/healthz` 的 `api` ≥ 2）。老服务端没有 `/api/tts`，
  调用会报 404。

设备原生播报（整点报时、闹钟、音量语音反馈）不经过 HA，但服务端同样能从
状态上报里识别（`overlay=1`），行为一致。

## 电视直播

1. 先在 xiaoai-mb 的「设置 → 电视直播」里配好 m3u 订阅（WebUI 保存即热生效）；
2. HA 媒体浏览器 →「电视直播」→ 选一个分类 → 点频道即可起播；
3. 直播时 `media_player` 会显示频道名、台标和节目；标题的取法由服务端
   「频道优先 / 节目优先」设置决定（WebUI 设置页可改，HA 与 WebUI 共用）；
4. 上一首 / 下一首 = **在当前分类内换台**（环形）；暂停后点播放会重新拉最新流，
   而不是从暂停点续播（直播没有暂停点）；
5. 同一频道的多条线路由服务端探测并自动换线，实体属性里能看到
   `live_line` / `live_lines` / `live_fault` / `live_line_switches` / `live_state`。

`play_media` 也可以直接指定频道：

```yaml
- service: media_player.play_media
  target:
    entity_id: media_player.hou_ting_xiao_ai_yin_xiang_play
  data:
    media_content_id: "live:c:<频道 key>"
    media_content_type: channel
```

频道 key 来自媒体浏览器（或 `/api/live/channels`），订阅刷新、换序都不会变。

## 媒体信息的历史记录

媒体信息实体在音乐时**每换一行歌词就是一个 state**，写进 recorder 是纯噪声。

- 集成已经做了一半：`_unrecorded_attributes = {MATCH_ALL}`，实体属性不会进历史；
- state 本身 HA **没有**给集成提供 per-entity 开关，只能在 `configuration.yaml` 里排除：

```yaml
recorder:
  exclude:
    entities:
      - sensor.hou_ting_xiao_ai_yin_xiang_play_media_info
```

排除后实体照常更新、卡片和自动化都能用，只是不写历史。已经写进去的旧数据
用 `recorder.purge_entities` 清掉。

## 卡片上怎么放红心 / 媒体信息

HA 原生 `媒体控制` 卡片没有按钮位，两种做法：

```yaml
# ① mini-media-player（已装）：按钮区加一个红心，点它就切换收藏
type: custom:mini-media-player
entity: media_player.hou_ting_xiao_ai_yin_xiang_play
buttons:
  - type: service
    id: switch.toggle
    data: {entity_id: switch.hou_ting_xiao_ai_yin_xiang_play_hong_xin}
    icon: mdi:heart
# ② 任意卡片的实体行：把歌词当第二行显示
type: entities
entities:
  - entity: media_player.hou_ting_xiao_ai_yin_xiang_play
  - entity: switch.hou_ting_xiao_ai_yin_xiang_play_hong_xin
  - entity: sensor.hou_ting_xiao_ai_yin_xiang_play_media_info
```

语音侧（Assist 说「收藏这首歌」）用脚本即可，红心不需要实体也能操作：

```yaml
alias: 收藏当前这首歌
sequence:
  - service: switch.turn_on
    target: {entity_id: switch.hou_ting_xiao_ai_yin_xiang_play_hong_xin}
```

## media_id 约定

| 形式 | 动作 |
|---|---|
| `song:186016` / `track:186016` | 单曲播放 |
| `playlist:3778678` | 整单播放（浏览树里的 id 会带名字后缀，播放只认前面的数字 id） |
| `toplist:19723756` | 榜单整单播放（等价于用榜单 id 当歌单） |
| `album:12345` | 整张专辑 |
| `daily` / `music:daily` | 每日推荐 |
| `hotmode:current` | 心动模式·以当前歌为种子 |
| `hotmode:liked` | 心动模式·从红心歌单随机挑一首 |
| `live:c:<频道 key>` | 起播电视直播频道（线路 1，多线路自动换） |
| `search:周杰伦` | 搜索并播放（取搜索结果整批入队） |
| 纯文本 `晴天` | 当搜索词 |

## 播放来源（source）

`media_player` 暴露一个只读的 `source` 属性，用来在自动化里判断「当前在放哪一类内容」。
值是稳定英文枚举，不随界面文案变化：

| `source` | 含义 |
|---|---|
| `music` | 网易云音乐（自有队列） |
| `live` | 电视直播 |
| `app` | 米家 App 音乐 |
| `dlna` | DLNA 投屏 |
| `bt` | 蓝牙音频 |
| `url` | 外部音频（裸 URL） |
| `unknown` | 原厂机上识别不出内容源的未知内容 |
| `idle` | 空闲（没有当前内容） |

具体是哪一首 / 哪个节目，用 `media_title` 或更稳定的 `media_content_id`
（音乐 `song:<id>`、直播 `live:c:<频道 key>`、外部内容 `external:<audio_id>`）；
不要把标题塞进 `source`——那是无界值，自动化里没法枚举。

自动化示例（直播时调暗灯光）：

```yaml
condition: state
entity_id: media_player.hou_ting_xiao_ai_yin_xiang_play
attribute: source
state: live
```

模板里也可以用 `state_attr('media_player.hou_ting_xiao_ai_yin_xiang_play', 'source')`。
`source_label` 是与之一一对应的中文展示值（如「电视直播」），只用于通知/卡片。

## 播放模式映射

| HA | `xiaoai-mb` |
|---|---|
| `repeat: off`（关闭） | `loop=none`：队列播完就停 |
| `repeat: all`（列表循环） | `loop=list` |
| `repeat: one`（单曲循环） | `loop=single` |
| `shuffle: on/off` | `shuffle=true/false`（独立开关，与 repeat 正交） |

## 当前限制

- **HA→xiaoai-mb 这一跳已经没有延迟了**（SSE，实测点"下一首"1.33 秒可见）；
  剩下的滞后全在 **xiaoai-mb→设备** 那一跳：设备不会主动上报（实测见
  `docs/MEDIA-ARCH.md` §8.4.3），只能靠回读，稳态间隔 `status_poll`（当前两台都 60s）。
  所以**机身按键 / 米家操作**的外部变更最坏晚 60 秒；
- ⚠ **混叠（aliasing）**：外部暂停如果持续时间短于一个采样周期，会被**完全漏掉**
  （实测 36 秒的暂停落在两次 60s 探测之间，HA 状态从没翻转）。
  要根治只有一条路：接上设备本地的埋点事件流（`tail -F /tmp/stat_points_rom.log`，
  实测按键 1 秒内可见），见 `docs/FEATURE-MAP.md` §16.2；
- 想要更跟手又不想等事件流，可把 `status_poll` 调小（ssh 机代价很低，一次 ubus ~50ms；
  云端机要照顾 MiNA）；
- 升级到多音箱后，**旧的单音箱配置条目仍能加载**（只有一台设备）；
  想要多选，删除旧条目后重新添加一次即可；
- 「当前队列」是浏览节点，不是 HA 原生播放列表控件（HA 的媒体播放器卡片没有队列视图）；
- 直播换台只在**当前分类内**环形（按订阅里的频道顺序），不跨分组；
  频道改名会换 Key（订阅名 + 分组 + 显示名参与 Key），改名后重新点一次即可；
- 直播没有可拖动的时间轴：`SEEK` 能力在直播态自动移除；节目进度依赖 EPG，
  没有节目单时不显示进度条；
- 搜索是**全网**搜索：进入「搜索」节点后搜索框的效果与所在歌单无关
  （歌单内的小输入框是前端做的本地筛选，不是搜索）；
- 升级时「歌词」实体会原地迁移成 `sensor.*_media_info`（显示名「媒体信息」）；
  引用旧 entity_id 的卡片/自动化需要改一次；
- 没有自定义服务；全部走标准 `media_player` 服务，方便自动化和 Assist。
