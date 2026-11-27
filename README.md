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

然后浏览器打开 `http://<本机IP>:8088/`。**全新安装的第一屏是「设置访问密码」**
（之后所有接口才放行），然后进入四步配置向导：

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

主题默认**跟随系统的亮/暗**（系统切换夜间模式时页面实时跟着变），顶栏右侧的按钮可以在
「跟随系统 → 浅色 → 深色」之间切换，选择记在浏览器本地（`localStorage` 的 `xmb-theme`），
不写进服务端配置——它只影响这台设备的显示，手机和电脑各用各的更合理。

## 高级

### 状态感知模式（`status_mode`）

每个音箱的主动控制（`control`）与状态感知（`status_mode`）已完全正交解耦：

| 模式 | 适用场景 | 说明 |
|---|---|---|
| `cloud`（**默认**） | 原厂设备 / 未刷机音箱 | 服务端通过小米云端 MiNA 每 60s 稳态轮询状态 |
| `push`（**推荐**） | 已获取 root/SSH 权限的音箱 | 音箱端运行 `scripts/state_reporter.sh` 守护脚本主动向服务端推送状态。机身按键感知延迟从最坏 60s 降到 **1~2s**，且服务端不再发起任何 SSH 轮询 |
| `ssh` | 调试 / 不愿常驻 daemon 的刷机音箱 | 服务端通过 SSH 定时执行 ubus 轮询 |
| `none` | 关闭状态回读 | 纯本地计时推算 |

#### 启用音箱端主动上报（`push` 模式）

如果获取了音箱的 ssh 权限，通过项目附带的一个脚本可以主动上报机身状态，极大降低状态感知延迟：

1. **服务端**：该音箱设 `status_mode: "push"`；
2. **音箱**：将仓库内 `scripts/state_reporter.sh` 放置到音箱的文件系统中 `/<somewhere_you_want>/state_reporter.sh`；
   仓库内 `scripts/state_reporter.conf.example` 放置到音箱的文件系统中 `/data/etc/state_reporter.conf`，
   填写实际的 `url`；**服务端已设置访问密码时还要填 `auth_token`（= 访问密码）**，否则上报会一直 401；
   建议 `chmod 600 /data/etc/state_reporter.conf`（里面现在有密码）；
3. **开机自启**：将仓库内 `scripts/state_reporter.initd` 放置到音箱的文件系统中 `/etc/init.d/state_reporter`，
   再 `ln -s ../init.d/state_reporter /etc/rc.d/S78state_reporter`。

手工试跑（不装 init.d，命令行首参覆盖 conf 里的 url）：

```bash
sh /tmp/state_reporter.sh "http://<本服务局域网IP>:8088/api/device/state?speaker=<音箱ID>"
```

手工试跑只覆盖 `url`；服务端启用密码时 `auth_token` 仍然从 conf 读取，先填好再试。
脚本全程**零磁盘写入**。
