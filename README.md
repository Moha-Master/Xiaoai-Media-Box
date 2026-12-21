# 小爱盒子 · Xiaoai Media Box

通过小爱音箱的原生播放能力播放自定义内容。

> 项目不限定音箱型号；目前仅在 `xiaomi.wifispeaker.lx05` 上完整验证。
> 文档中涉及音箱行为的描述均以该型号为准。

```
        手机 / HA / curl
             │ HTTP
             ▼
   ┌──────────────────┐   网易云 API(cookie)     ┌───────────────┐
   │      xiaoai-mb   │ ───────────────────────► │ music.163.com │
   │  播放队列 / 直链 │ ◄─────────────────────── │               │
   └────────┬─────────┘       直链 + expi        └───────────────┘
            │ ① player_play_url(<public_base>/s/<id>)
            │ ② 音箱请求 GET /s/<id> → 302 到新直链
            ▼
   ┌──────────────────────┐
   │ 小爱音箱 mediaplayer │  原生解码 / 音量 / ducking / 按键 / App 状态
   └──────────────────────┘
```

## 安装

- **服务端二进制**：从 [Releases](https://github.com/Moha-Master/Xiaoai-Media-Box/releases)
  下载对应平台的包（linux/darwin 为 tar.gz，Windows 为 zip），校验 sha256 后运行；
- **pipx**：`pipx install xiaoai-media-box`（PyPI，装出来就是同一个二进制）；
- **HA 集成**：HACS 添加本仓库为 custom repository（类型 Integration）。

版本机制与发布流程见 [docs/RELEASE.md](docs/RELEASE.md)（git tag 唯一事实源，
`scripts/release.sh` 一条龙）。

## 快速开始

```bash
# 构建到 bin/（会先构建前端：首次自动 npm ci，之后 vite build 到 internal/app/web/dist）
make build

# 启动服务（默认工作目录 ~/.config/xiaoai-mb/）
./bin/xiaoai-mb
```

然后浏览器打开 `http://<本机 IP>:8088/`，进入设置向导：

0. **设置密码**：设置一个用于 WebUI 和接口调用的密码；
1. **服务地址**：监听端口与音箱取流地址（`public_base` 会用你此刻访问的地址自动填好）；
2. **网易云账号**：手机扫码登录（可跳过，但之后无法播放）；
3. **音箱**：添加音箱，选「原厂（云端）」或「刷机（SSH）」；云端音箱需要先扫码授权小米账号；
4. **确认**：摘要无误后点「开始使用」，配置写入 `config.json` 并自动重启。

全程不需要手工编辑 `config.json`。向导只在**配置文件不存在**时出现；之后的修改都在 WebUI 的「设置」页完成。
访问密码的规则（含 HA 集成与音箱端守护进程的认证方式）见下文的「访问密码」一节。

### 主要命令和参数

```bash
# 网易云扫码登录（在终端里显示二维码）
./bin/xiaoai-mb -login ncm

# 小米账号登录（扫码 / 密码 + 短信）
./bin/xiaoai-mb -login xiaomi

# 检查并续期小米凭据，列出账号下的音箱
./bin/xiaoai-mb -auth-check

# 自定义工作目录 / 直接指定监听地址
./bin/xiaoai-mb -dir ~/somewhere/xiaoai-mb -listen 0.0.0.0:8088
```

## 项目结构

```
cmd/xiaoai-mb/        程序入口：flag 解析、登录、装配与启停
internal/config/      配置类型、默认值、归一化、校验与原子保存（含备份/回滚）
internal/auth/        加密认证文件容器、cookie jar
internal/netease/     网易云 API 封装与直链解析
internal/queue/       播放队列模型（循环/随机/整窗/快照/编辑）
internal/player/      播放器接口、noop 与 ubus-over-ssh 实现
internal/xiaomi/      小米 MiNA 云端通道（登录、ubus、闹钟音量）
internal/app/         App/Session、HTTP 服务、轮询与 SSE、管理面、WebUI 静态服务
internal/app/web/dist/ 前端构建产物（go:embed，不进 git，只留 .gitkeep 占位）
internal/util/        跨包小工具（宽松 JSON 取值、明文 JSON 原子读写等）
web/                  前端源码：Vue 3 + Vuetify 4 + TS（src/{api,stores,components,views}）
custom_components/    Home Assistant 集成（HACS 布局）
scripts/              音箱端守护脚本：state_reporter.sh（状态主动上报）+ .initd / .conf.example
docs/                 音箱侧协议调研记录
```

## 高级

### 状态感知模式（`status_mode`）

每台音箱有三根独立的轴：

| 轴 | 取值 | 说明 |
|---|---|---|
| `runtime` | `stock`（默认） / `enhanced` | 设备固件：原厂 mediaplayer，或项目替换后的自研壳（见下文） |
| `control` | `cloud`（默认） / `ssh` | 控制指令走小米云端 MiNA，还是局域网 SSH（ubus） |
| `status_mode` | `cloud` / `ssh` / `push` / `none` | 状态来源；可与 `control` 不同源，凭据齐全即可 |

`status_mode` 的四种取值：

| 模式 | 适用场景 | 说明 |
|---|---|---|
| `cloud`（原厂默认） | 原厂音箱 / 未刷机音箱 | 服务端通过小米云端 MiNA 每 60 秒轮询状态 |
| `push` | 增强固件，或自行安装了上报脚本的音箱 | 音箱运行 `scripts/state_reporter.sh`（或壳内置上报）主动推送状态。机身按键状态的感知延迟从最多 60 秒降到 1～2 秒，且服务端不再发起 SSH 轮询 |
| `ssh` | 调试 / 不愿常驻守护进程的刷机音箱 | 服务端通过 SSH 定时执行 ubus 轮询 |
| `none` | 关闭状态回读 | 纯本地计时推算 |

不论哪条通道，连续 3 次探测失败（或推送静默超时）都会判定音箱不可访问：进度冻结，HA 实体不可用；任意一次成功即恢复。控制指令失败**不会**自动重发，也不改变「音箱是否在线」的结论（传输层故障除外）。

#### 启用音箱端主动上报（`push` 模式）

拥有音箱的 SSH 访问权限后，可通过项目附带的脚本主动上报状态，将状态感知延迟从最多 60 秒降到 1～2 秒：

1. **服务端**：将该音箱设为 `status_mode: "push"`；
2. **音箱**：将仓库内 `scripts/state_reporter.sh` 放到音箱文件系统的 `/<somewhere_you_want>/state_reporter.sh`；
   将 `scripts/state_reporter.conf.example` 放到 `/data/etc/state_reporter.conf`，
   填写实际的 `url`；**服务端已设置访问密码时还要填 `auth_token`（密码）**，否则上报会返回 401；
   建议执行 `chmod 600 /data/etc/state_reporter.conf`（文件内含密码）；
3. **开机自启**：将 `scripts/state_reporter.initd` 放到 `/etc/init.d/state_reporter`，
   再执行 `ln -s ../init.d/state_reporter /etc/rc.d/S78state_reporter`。

### 使用增强版 mediaplayer

项目在 `device/mediaplayer-shell/` 中提供了一个与原厂 mediaplayer 兼容的替换壳，用于替换固件镜像内的 `/usr/bin/mediaplayer`。

它复用厂商底层解码库 `libxiaomimediaplayerlite.so`，并提供以下能力：

- **动态加歌与插播**：支持 `APPEND` 追加和 `INSERT_FRONT` 插播，不打断当前播放曲目即可更新音箱内的曲目序列；
- **低开销**：不干预系统级麦克风与指示灯服务，兼容已接入 Home Assistant 语音卫星（如 `ha-agent`）的定制固件；常驻内存约 7.5 MB；
- **状态上报**：内置非阻塞 HTTP 状态推送（心跳、切歌、按键），可替代外部的 `state_reporter.sh` 脚本。

#### 启用步骤

1. **编译产物**：
   在 `device/mediaplayer-shell/` 下执行 `make release`，生成面向生产镜像的二进制文件 `mediaplayer`（ubus 对象名保持与原厂一致的 `mediaplayer`）。
2. **刷入固件**：
   将编译产物替换固件 rootfs 中的 `/usr/bin/mediaplayer`，重新打包 squashfs 并刷入音箱系统（详见 `device/mediaplayer-shell/README.md`）。
3. **（可选）配置内置状态上报**：
   若希望由播放器直接推送状态，在音箱的 `/data/etc/mediaplayer_shell.conf` 写入：
   ```ini
   report_url=http://<服务端IP>:<端口>/api/device/state?speaker=<音箱ID>
   report_token=<访问密码>
   ```
4. **服务端设置**：
   在 WebUI 设置页（或 `config.json`）中把该音箱设为 `runtime: "enhanced"`；`status_mode` 留空时增强固件默认使用 `push`（若不使用内置上报，可显式改为 `ssh` / `cloud`）。`control` 按实际使用的通道选择（`ssh` 或 `cloud`）。
