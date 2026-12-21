# 发布与版本机制

## 版本号：git tag 是唯一事实源

发布版本 = git tag `vX.Y.Z`（如 `v0.1.0`）。版本号**不写死在仓库任何文件里**，
构建期注入：

| 出现点 | 注入方式 |
|---|---|
| Go 二进制（`/healthz`、设置页「状态与调试」、`-version`、启动日志） | `-ldflags -X .../internal/app.version=<tag>`（本地 Makefile / CI release.yml） |
| PyPI wheel 元数据 | `packaging/make_wheel.py --version <tag>`；`packaging/pyproject.toml` 只有静态元数据 |
| HA 集成 `custom_components/xiaoai_mb/manifest.json` | **唯一例外**：HACS 从 tag 指向的 git 树里读版本，构建期注入够不着——由 `scripts/release.sh` 先改写、commit、再打 tag；release workflow 里有一致性校验（不一致直接失败） |

非发布构建的缺省行为：

- 仓库还没有任何 tag 时，本地 `make build` 与 CI 测试构建显示 `dev`；
- 有 tag 后，本地构建显示 `git describe` 结果（如 `v0.1.0-3-gabc1234`，
  未提交改动带 `-dirty` 后缀），release 构建显示精确 tag。

`apiVer`（当前 1）是**契约版本**，给 HA 集成做兼容判断用，与发布版本号相互独立，
改动 API 契约时才 +1。

## 发布步骤

```bash
# 1. 把要发布的改动提交到 main（发布提交本身除外）
git add -A && git commit -m "feat: …"

# 2. 一条龙：改写 manifest 版本 → commit（chore(release): v0.1.0）→ 打 tag
scripts/release.sh 0.1.0

# 3. 推送（tag 推送触发 .github/workflows/release.yml）
git push && git push origin v0.1.0
```

CI 自动完成：

1. 校验 manifest 版本 == tag；
2. 构建前端（go:embed 内嵌）→ 交叉编译 5 平台二进制；
3. GitHub Release：`xiaoai-mb-<版本>-<os>-<arch>.tar.gz`（Windows 为 `.zip`）+ `sha256sums.txt`；
4. 拼 5 个平台 wheel → 上传 PyPI（`xiaoai-media-box`）。

平台矩阵：`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64`、`windows/amd64`。
**Windows 支持是实验性的**（SSDP 组播为尽力而为，未实机验证），服务端的主场是 Linux。

## 安装方式

### 1. Release 二进制（服务端本体）

从 [GitHub Releases](https://github.com/Moha-Master/Xiaoai-Media-Box/releases)
下载对应平台的压缩包，用 `sha256sums.txt` 校验后解压出 `xiaoai-mb` 直接运行
（首次启动走 WebUI 向导；systemd 部署参考 README）。

### 2. pipx / pip（PyPI）

```bash
pipx install xiaoai-media-box    # 或 pip install xiaoai-media-box
xiaoai-mb
```

wheel 里只有二进制（装进 PATH 的 `xiaoai-mb`），没有 Python 代码；
**wheel-only、不发 sdist**——没有对应 wheel 的平台（如 linux/armv7）
pip 会正确报「no matching distribution found」，而不是装上一个空壳。

### 3. HACS（HA 集成）

仓库根有 `hacs.json`，集成在 `custom_components/xiaoai_mb/`。
HACS 里把本仓库加为 custom repository（类型 Integration），版本按 release tag 选择。
HACS 的更新判定 = 最新 release tag 与 `manifest.json` version 比对，二者必须一致
（`scripts/release.sh` + CI 校验强制）。`hide_default_branch: true` 表示只从
release 安装，不提供默认分支。

## PyPI 发布配置（一次性）

release workflow 用 `PYPI_API_TOKEN` secret 上传（与 Clash-Controller 同款方式）：

1. 登录 pypi.org（账号需启用 2FA），Account Settings → API tokens 创建 token；
   首次发布项目尚不存在，scope 选 **Entire account**（或先用 token 手动传一次
   占位，再改项目级 scope）；
2. GitHub 仓库 → Settings → Secrets and variables → Actions → 新建
   `PYPI_API_TOKEN`；
3. 完成。首次发布成功后建议在 PyPI 项目页把 token 收紧到项目级，或切换到
   **trusted publishing**（PyPI → 项目 → Publishing，填 owner/repo/workflow
   文件名 `release.yml`；切换后 secret 可删）。

## 日常 CI

`.github/workflows/ci.yml`：push 到 main / PR 时跑 gofmt + `go vet` +
`go test ./...` + Windows 交叉编译回归（防止 `listen_windows.go` 这类平台专属
代码悄悄坏掉）+ 前端 vue-tsc/vite 构建。