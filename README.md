# 小爱盒子 · Xiaoai Media Box

在小爱音箱上调用原生方式播放自定义内容。

> 项目理论上不限定设备型号；目前只在 `xiaomi.wifispeaker.lx05` 上做过完整实测，
> 文档中涉及设备行为的部分均以该型号为准。

```
        手机 / HA / curl
             │ HTTP
             ▼
   ┌──────────────────┐   网易云 API(cookie)     ┌───────────────┐
   │      xiaoai-mb   │ ───────────────────────► │ music.163.com │
   │  队列真源 / 直链 │ ◄─────────────────────── │               │
   └────────┬─────────┘       直链 + expi        └───────────────┘
            │ ① player_play_url(<public_base>/s/<id>)
            │ ② 设备来 GET /s/<id> → 302 到新鲜直链
            ▼
   ┌──────────────────────┐
   │ 小爱音箱 mediaplayer │  原生解码 / 音量 / ducking / 按键 / App 状态
   └──────────────────────┘
```

## 快速开始

```bash
# 构建到 bin/（会先构建前端：首次自动 npm ci，之后 vite build 到 internal/app/web/dist）
make build

# 启动服务（默认工作目录 ~/.config/xiaoai-mb/）
./bin/xiaoai-mb
```

然后浏览器打开 `http://<本机IP>:8088/`，进入设置向导：

0. **设置密码**：设置一个用于 WebUI 和接口调用的密码；
1. **服务地址**：监听端口 + 音箱取流地址（`public_base` 会用你此刻访问的地址自动填好）；
2. **网易云账号**：手机扫码登录（可跳过，但之后无法播放）；
3. **音箱**：添加音箱，选「原厂（云端）」或「刷机（SSH）」；云端音箱需要先扫码授权小米账号；
4. **确认**：摘要无误后点「开始使用」，配置写入 `config.json` 并自动重启。

全程不需要手工编辑 `config.json`。向导只在**配置文件不存在**时出现；之后所有修改都在 WebUI 的「设置」页完成。
访问密码的规则（含 HA / 设备 daemon 如何认证）见下面的「访问密码」一节。

### 主要命令和参数

```bash
# 网易云扫码登录（在终端里画二维码）
./bin/xiaoai-mb -login ncm

# 小米账号登录（扫码 / 密码+短信）
./bin/xiaoai-mb -login xiaomi

# 检查和续期小米凭据，并列出账号下的设备
./bin/xiaoai-mb -auth-check

# 自定义工作目录 / 直接指定监听地址
./bin/xiaoai-mb -dir ~/somewhere/xiaoai-mb -listen 0.0.0.0:8088
```

## 项目结构

```
cmd/xiaoai-mb/        程序入口：flag 解析、登录、装配与启停
internal/config/       配置类型、默认值、归一化、校验与原子保存（含备份/回滚）
internal/auth/         加密认证文件容器、cookie jar
internal/netease/      网易云 API 封装与直链解析
internal/queue/        播放队列模型（循环/随机/整窗/快照/编辑）
internal/player/       播放器接口、noop 与 ubus-over-ssh 实现
internal/xiaomi/       小米 MiNA 云端通道（登录、ubus、闹钟音量）
internal/app/          App/Session、HTTP 服务、轮询与 SSE、管理面、WebUI 静态服务
internal/app/web/dist/ 前端构建产物（go:embed，不进 git，只留 .gitkeep 占位）
internal/util/         跨包小工具（宽松 JSON 取值、明文 JSON 原子读写等）
web/                   前端源码：Vue 3 + Vuetify 4 + TS（src/{api,stores,components,views}）
custom_components/     Home Assistant 集成（HACS 布局）
scripts/               音箱端守护脚本：state_reporter.sh（状态主动上报）+ .initd / .conf.example
docs/                  设备侧协议调研记录
```

## 内置 WebUI

浏览器打开 `http://<host>:<port>/` 访问 WebUI 以使用项目的主要功能。启动时如果工作目录下没有 `config.json`，WebUI 会自动进入配置向导。

## 高级

### 状态感知模式（`status_mode`）

每台音箱有三根正交的轴：

| 轴 | 取值 | 说明 |
|---|---|---|
| `runtime` | `stock`（默认） / `enhanced` | 设备固件：原厂 mediaplayer，还是项目替换后的自研壳（见下文） |
| `control` | `cloud`（默认） / `ssh` | 控制指令走小米云端 MiNA，还是局域网 SSH（ubus） |
| `status_mode` | `cloud` / `ssh` / `push` / `none` | 状态事实从哪来；与控制通道可以不同源（凭据齐了即可） |

`status_mode` 的四种取值：

| 模式 | 适用场景 | 说明 |
|---|---|---|
| `cloud`（原厂默认） | 原厂设备 / 未刷机音箱 | 服务端通过小米云端 MiNA 每 60s 稳态轮询状态 |
| `push` | 增强固件，或自行安装了上报脚本的音箱 | 音箱端运行 `scripts/state_reporter.sh`（或壳内置上报）主动推送状态。机身按键感知延迟从最坏 60s 降到 **1~2s**，且服务端不再发起任何 SSH 轮询 |
| `ssh` | 调试 / 不愿常驻 daemon 的刷机音箱 | 服务端通过 SSH 定时执行 ubus 轮询 |
| `none` | 关闭状态回读 | 纯本地计时推算 |

不论哪条通道，连续 3 次探测失败（或推送静默超时）都会判定设备不可访问：冻结进度、HA 实体不可用；任意一次成功即恢复。控制指令失败**不会**自动重发，也不改变"设备是否在线"的结论（除非是传输层故障）。

#### 启用音箱端主动上报（`push` 模式）

如果获取了音箱的 ssh 权限，通过项目附带的一个脚本可以主动上报机身状态，极大降低状态感知延迟：

1. **服务端**：该音箱设 `status_mode: "push"`；
2. **音箱**：将仓库内 `scripts/state_reporter.sh` 放置到音箱的文件系统中 `/<somewhere_you_want>/state_reporter.sh`；
   仓库内 `scripts/state_reporter.conf.example` 放置到音箱的文件系统中 `/data/etc/state_reporter.conf`，
   填写实际的 `url`；**服务端已设置访问密码时还要填 `auth_token`（= 访问密码）**，否则上报会一直 401；
   建议 `chmod 600 /data/etc/state_reporter.conf`（里面现在有密码）；
3. **开机自启**：将仓库内 `scripts/state_reporter.initd` 放置到音箱的文件系统中 `/etc/init.d/state_reporter`，
   再 `ln -s ../init.d/state_reporter /etc/rc.d/S78state_reporter`。

### 使用增强版 mediaplayer

项目在 `device/mediaplayer-shell/` 中提供了一个完全兼容原厂的自研业务壳，用于替换固件镜像内的 `/usr/bin/mediaplayer`。

它复用厂商底层解码库 `libxiaomimediaplayerlite.so`，具有以下增强特性：
- **无感动态加歌与插播**：支持列表 `APPEND` 追加和 `INSERT_FRONT` 插播，在不打断当前播放曲目的前提下即时更新播放列表；
- **纯净低开销**：不主动干预系统级麦克风与指示灯服务，完美适配已接入 Home Assistant 语音卫星（如 `ha-agent`）的定制固件，常驻内存仅约 7.5MB；
- **内置轻量上报**：自带非阻塞 HTTP 状态推送（心跳、切歌、按键感知），可直接替代外部的 `state_reporter.sh` 脚本。

#### 启用步骤

1. **编译产物**：
   在 `device/mediaplayer-shell/` 下执行 `make release`，生成面向生产镜像的二进制产物 `mediaplayer`（ubus 对象名保持与原厂一致的 `mediaplayer`）。
2. **刷入固件**：
   将编译产物替换固件 rootfs 中的 `/usr/bin/mediaplayer`，重新打包 squashfs 并刷入音箱系统（详见 `device/mediaplayer-shell/README.md`）。
3. **（可选）配置内置状态上报**：
   若希望免去常驻 shell 脚本直接由播放器推送状态，在音箱 `/data/etc/mediaplayer_shell.conf` 写入：
   ```ini
   report_url=http://<服务端IP>:<端口>/api/device/state?speaker=<音箱ID>
   report_token=<访问密码>
   ```
4. **服务端设置**：
   在 WebUI 设置页（或 `config.json`）中把该音箱设为 `runtime: "enhanced"`；`status_mode` 留空时增强固件默认使用 `push`（若你不想用内置上报，可显式改成 `ssh` / `cloud`）。`control` 照旧按你实际使用的通道选择（`ssh` 或 `cloud`）。
