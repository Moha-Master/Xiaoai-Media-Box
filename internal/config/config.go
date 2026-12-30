package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultScrobbleMinSeconds 是播放记录写回的默认门槛（秒）。
//
// 网易云的口径：单次播放要超过 30 秒才算一次有效播放（听歌量 / 听歌排行），
// 整首不足 30 秒的歌曲要求完整播完。低于这条线的上报会被服务端丢掉，
// 发出去只是白跑。整首不足门槛的情况由 playTracker.gateMs 特判。
const DefaultScrobbleMinSeconds = 30

// newSpeakerID 生成对用户无感的内部 id：12 位十六进制随机串。
//
// 不用 spk1/spk2 这种序号，因为它是 state/queue-<id>.json 的文件名、也是 HA
// unique_id 的组成部分：序号在同名设备进场、删掉中间一台、或两台机器各配各的
// 时候都会撞上，撞了就是队列快照互相覆盖。随机串一次生成、写进配置后就不再变，
// 用户不需要看见也不需要理解它（界面上只显示 name）。
func newSpeakerID(taken map[string]bool) string {
	var b [6]byte
	for attempt := 0; attempt < 8; attempt++ {
		if _, err := rand.Read(b[:]); err != nil {
			break // 随机源异常：退化成时间戳，字符集与长度仍然合法
		}
		id := hex.EncodeToString(b[:])
		if !taken[id] {
			return id
		}
	}
	id := fmt.Sprintf("%x", time.Now().UnixNano())
	return id[len(id)-12:]
}

// PlayerConfig 是旧版单设备配置，保留兼容；新配置请用 speakers[]。
type PlayerConfig struct {
	Type        string `json:"type"`         // noop | ubus-ssh | mina
	SSHHost     string `json:"ssh_host"`     // root@192.168.1.20
	SSHKey      string `json:"ssh_key"`      // 私钥路径，空则用 ssh 默认
	UbusTimeout int    `json:"ubus_timeout"` // 秒
	Media       string `json:"media"`        // mediaplayer 通道，音乐用 common
	PlayType    int    `json:"play_type"`    // player_play_url 的 type
	UseWindow   bool   `json:"use_window"`   // true 时用 player_play_music 推整窗
	StatusPoll  int    `json:"status_poll"`  // 回读间隔（秒），-1=关闭
}

// SpeakerConfig 描述“一台音箱以及怎么操控它”。
//
// 三根正交的轴（2026-12 拆分，别再混）：
//   - Runtime    设备上跑的是什么固件：stock（原厂，默认）| enhanced（增强，自研 mediaplayer）
//   - Control    控制指令走哪条路：cloud（MiNA）| ssh | noop（仅调试，UI 不提供）
//   - StatusMode 状态事实从哪来：cloud（MiNA 轮询）| ssh（ubus 轮询）| push（设备上报）| none
//
// control / status_mode 可以跨源（例如云端控制 + SSH 轮询），凭据齐了就行。
// 旧值 control=custom 会在 Normalize 里升级成 runtime=enhanced + control=ssh。
type SpeakerConfig struct {
	ID         string `json:"id"`                    // 稳定标识，默认随机生成
	Name       string `json:"name"`                  // 显示名
	Runtime    string `json:"runtime,omitempty"`     // stock（默认）| enhanced
	Control    string `json:"control"`               // cloud（默认）| ssh | noop
	StatusMode string `json:"status_mode,omitempty"` // 状态感知：cloud | ssh | push | none
	DeviceID   string `json:"device_id"`             // 云端：MiNA 设备 deviceID（UUID）
	SSHHost    string `json:"ssh_host"`              // ssh：root@192.168.1.20
	SSHUser    string `json:"ssh_user,omitempty"`    // ssh：登录用户（默认 root；地址里带 user@ 时以地址为准）
	// SSHKey 已废弃：私钥改为存进加密容器（ssh.json），运行时只认凭据。
	// 保留字段只为兼容老配置的 JSON（Load 后由 app.MigrateSSHKeys 自动导入并清空）。
	SSHKey      string `json:"ssh_key,omitempty"`
	UbusTimeout int    `json:"ubus_timeout"`  // ssh：ubus 超时（秒）
	Media       string `json:"media"`         // 通道：ssh 用 common，cloud 用 app_ios
	PlayType    int    `json:"play_type"`     // player_play_url 的 type，默认 1
	UseWindow   *bool  `json:"use_window"`    // 整窗下发，默认 true
	StatusPoll  int    `json:"status_poll"`   // 稳态回读间隔（秒），0=按 control 默认，-1=关闭
	PollBurst   int    `json:"poll_burst"`    // 不稳定态回读间隔（秒），0=默认 5
	PollRounds  int    `json:"poll_rounds"`   // 不稳定态持续几轮，0=默认 3
	PollDriftMs int    `json:"poll_drift_ms"` // 位置偏差多大算不可靠，0=默认 4000

	// 以下四项只在 status_mode=push 时有意义，是**服务端判定用的期望值**，
	// 必须与音箱上的上报 conf 保持一致：增强壳用 /data/etc/mediaplayer_shell.conf
	// （hb_play/hb_idle），原厂机 sh daemon 用 /data/etc/state_reporter.conf
	// （daemon 的静默阈值由这里推出来，两边不一致就会误判离线）。
	ReportInterval        int `json:"report_interval,omitempty"`    // daemon 本地采样间隔（秒），0=默认 5
	ReportHBPlay          int `json:"report_hb_play,omitempty"`     // 播放中心跳（秒），0=默认 10
	ReportHBIdle          int `json:"report_hb_idle,omitempty"`     // 暂停/空闲心跳（秒），0=默认 15
	ReportSeekToleranceMs int `json:"report_seek_tol_ms,omitempty"` // 位置异常容差（毫秒），0=默认 8000
}

// XiaomiConfig 是云端 MiNA 需要的账号凭据。
//
// 注意两个 device_id 不是一回事：
//   - xiaomi.device_id      登录用的手机设备 id（16 位，来自 .mi.token），不是音箱
//   - speakers[].device_id  音箱自己的 MiNA deviceID（UUID）
type XiaomiConfig struct {
	// user / password 只用于 `-login xiaomi` 的交互式登录，运行时永不使用。
	// 登录成功后一切以 token_file（加密的认证文件）为准，见 mina_auth.go。
	User      string `json:"user"`       // userId（可留空，登录时提示输入）
	Password  string `json:"password"`   // 可选：留空则登录时提示输入（不回显）
	PassToken string `json:"pass_token"` // 已废弃：仅为兼容旧配置保留，运行时不再读取
	DeviceID  string `json:"device_id"`  // 登录设备 id，与 passToken 绑定，必须稳定
	TokenFile string `json:"token_file"` // 认证文件（AES-256-GCM 加密）
	KeyFile   string `json:"key_file"`   // 密钥文件（0600），默认 token_file + ".key"
}

// DLNAConfig 把 xiaoai-mb 变成 DLNA/UPnP MediaRenderer（DMR）：控制点投屏到
// 服务端，服务端用 ffmpeg 把任意视频流转成 audio-only HLS 短分片再喂音箱，
// 避免 321MB/99 分钟的单 MP4 在设备解封装阶段把 58MB 内存的设备 OOM。
//
// 端点只在 LAN 可达（反代过来的 loopback 请求会被拒绝），不需要访问密码。
type DLNAConfig struct {
	// Enabled 默认 true；设 false 完全不监听 SSDP/SOAP、不转码。
	Enabled *bool `json:"enabled,omitempty"`
	// AdvertiseIP 是 SSDP LOCATION 与媒体 locator 用的 LAN IP。空 = 自动探测。
	AdvertiseIP string `json:"advertise_ip,omitempty"`
	// Relay 决定投屏内容是否经服务端转码：true/缺省 = ffmpeg 转 audio-only HLS
	// （LX05 这类紧内存设备必需——原始流会在解封装阶段把设备 OOM）；
	// false = 设备直连原始 URL（性能充裕的设备/智能屏可关，服务端零转码负担，
	// 设备性能由用户自己负责）。控制面（SSDP/SOAP/状态上报）不受影响。
	Relay *bool `json:"relay,omitempty"`

	// DeprecatedTranscode 是历史包袱：转码参数（mode/max_seconds/
	// segment_seconds/window_size/ffmpeg/allow_private_upstream）2026-12-30 起
	// 迁到顶层 relay 块。内嵌指针保留是为了 DisallowUnknownFields 不炸旧配置；
	// Normalize 迁移后写回时该字段有 omitempty 且为 nil，不再输出。
	*DeprecatedTranscode `json:",omitempty"`
}

// DeprecatedTranscode 是 dlna 块迁移走的旧转码参数（只读不写，见 DLNAConfig）。
type DeprecatedTranscode struct {
	Mode                 string `json:"mode,omitempty"`
	MaxSeconds           int    `json:"max_seconds,omitempty"`
	SegmentSeconds       int    `json:"segment_seconds,omitempty"`
	WindowSize           int    `json:"window_size,omitempty"`
	FFMpeg               string `json:"ffmpeg,omitempty"`
	AllowPrivateUpstream *bool  `json:"allow_private_upstream,omitempty"`
}

// RelayConfig 是中继转码参数（全部中继共用：DLNA 投屏 /dm/、直播与网易云 /sr/）。
type RelayConfig struct {
	// Mode: auto（默认，m3u8/ts 视为 unbounded，其余 bounded）| bounded | unbounded。
	Mode string `json:"mode,omitempty"`
	// MaxSeconds 是有界流转码的 runaway 保险丝（ffmpeg -t），0 = 86400（24h）。
	MaxSeconds int `json:"max_seconds,omitempty"`
	// SegmentSeconds / WindowSize 是 HLS 分片长度与滚动窗口大小。
	SegmentSeconds int `json:"segment_seconds,omitempty"`
	WindowSize     int `json:"window_size,omitempty"`
	// FFMpeg 是可执行文件路径，空 = /usr/bin/ffmpeg。
	FFMpeg string `json:"ffmpeg,omitempty"`
	// AllowPrivateUpstream 允许拉私网/局域网地址（投本地 NAS 上的内容需要）。
	// 回环、链路本地（含 169.254.169.254）、组播永远禁止。
	AllowPrivateUpstream *bool `json:"allow_private_upstream,omitempty"`
}

// DLNAEnabled 报告 DMR 是否启用（未配置 = 启用）。
func (c Config) DLNAEnabled() bool { return c.DLNA == nil || c.DLNA.Enabled == nil || *c.DLNA.Enabled }

// DLNARelay 报告投屏内容是否经服务端转码（未配置 = 中继）。
func (c Config) DLNARelay() bool { return c.DLNA == nil || c.DLNA.Relay == nil || *c.DLNA.Relay }

// DLNAAllowPrivate 是否允许拉私网源（未配置 = 允许）。
func (c Config) DLNAAllowPrivate() bool {
	if c.Relay != nil && c.Relay.AllowPrivateUpstream != nil {
		return *c.Relay.AllowPrivateUpstream
	}
	return true
}

// RelayCfg 返回中继转码参数块（Normalize 保证非 nil）。
func (c Config) RelayCfg() RelayConfig {
	if c.Relay != nil {
		return *c.Relay
	}
	return RelayConfig{Mode: "auto", SegmentSeconds: 6, WindowSize: 20, MaxSeconds: 86400, FFMpeg: "/usr/bin/ffmpeg"}
}

// LiveSubscription 是一条电视直播订阅（m3u 播放列表地址）。
type LiveSubscription struct {
	Name string `json:"name"` // 用户起的来源名（参与频道 Key，改名 = 换台）
	URL  string `json:"url"`  // m3u 订阅地址（http/https）
}

// LiveConfig 是电视直播来源的配置。整块可缺省：nil/空 = 功能未启用。
type LiveConfig struct {
	Subscriptions []LiveSubscription `json:"subscriptions,omitempty"`
	// 订阅（含 EPG）自动刷新间隔（分钟）。0 = 默认 360，负数 = 只手动刷新。
	RefreshMinutes int `json:"refresh_minutes,omitempty"`
	// 直播播放器里的信息展示口径：channel（频道优先）或 program（节目优先）。
	// 空 = 默认 channel。以前只存在 WebUI 的 localStorage，现在落服务端，
	// 让 WebUI 与 HA 集成共用同一个口径（见 app.livePayload 的 live.media）。
	Display string `json:"display,omitempty"`
	// 直播播放模式：relay = 服务端 ffmpeg 中继成 audio-only HLS（默认，规避设备
	// OOM——高码率视频流的 demux/缓冲能把 LX05 压到 ALSA NOMEM 崩溃）；
	// direct = 设备直连源站（省服务器 CPU，但设备吃全量码率）。
	// *bool 是为了让老配置（没有这个键）默认 relay。
	Relay *bool `json:"relay,omitempty"`
}

// 直播信息展示口径。
const (
	LiveDisplayChannel = "channel" // 标题=频道名，副标题=分组
	LiveDisplayProgram = "program" // 标题=当前节目，副标题=频道名
)

// LiveRelay 报告直播是否走服务端中继（nil = 默认开启）。
func (c *LiveConfig) LiveRelay() bool {
	return c == nil || c.Relay == nil || *c.Relay
}

// DefaultLiveRefreshMinutes 是订阅自动刷新间隔缺省值。
const DefaultLiveRefreshMinutes = 360

type Config struct {
	Listen        string `json:"listen"`
	PublicBase    string `json:"public_base"`
	CookieFile    string `json:"cookie_file"`
	CookieKeyFile string `json:"cookie_key_file"`
	Quality       string `json:"quality"`
	// NeteaseIdentity 是取直链时声明的**客户端身份**（web / android / ios / pc-client）。
	//
	// 这是实测出来的关键开关（2026-12-15）：上游按 `os`/`appver` 两个 header 判定客户端类型，
	// 判定成客户端才按账号的畅听权益结算 VIP 曲；不带这两个 header 一律按网页端，只给
	// 20-35 秒试听片段。UA 完全不影响结果。
	//
	// 默认 pc-client：与 jar（登录时带进来的 os=pc）和播放记录写回（桌面端身份）天然一致，
	// 三者不会互相冲突。换别的值时注意 **同一套身份要贯穿全部请求**——
	// 实测「安卓 xeapi 请求里混进 os=pc cookie」会让上游直接返回空响应（HTTP 200 + 空体）。
	NeteaseIdentity string `json:"netease_identity"`
	Window          int    `json:"window"`
	Loop            string `json:"loop"`

	// 无限心动（续杯）：队列里当前曲之后不足 HotmodeExtendBelow 首时再取一批推荐。
	// 0 = 跟随 window；负数 = 关闭（心动模式退回"取一次、循环这一窗"）。
	HotmodeExtendBelow int `json:"hotmode_extend_below"`
	// 连续取歌失败几次后放弃续杯，退回普通列表播放。0 = 3。
	HotmodeExtendMaxFail int `json:"hotmode_extend_max_fail"`

	StreamMode string          `json:"stream_mode"`
	Speakers   []SpeakerConfig `json:"speakers"`
	Xiaomi     XiaomiConfig    `json:"xiaomi"`
	// Live 是电视直播来源（见 internal/live 与 app/live.go）。
	// 指针 + omitempty：没配置就不往 config.json 里塞空块。
	// 这块支持热更新（管理页保存即刷新，不需要重启）——它只影响
	// live.Service 的订阅列表，不碰任何 Session/播放器拓扑。
	Live *LiveConfig `json:"live,omitempty"`
	// Relay 是中继转码参数（/dm/ 投屏 + /sr/ 直播与网易云 relay 共用）。
	// 旧配置把这些字段放在 dlna 块里，Normalize 迁移后 dlna 里的同名键作废。
	// 转码参数支持热更新（在播流不受影响，新流按新参数起）。
	Relay *RelayConfig `json:"relay,omitempty"`
	// DLNA 是投屏接收端（DMR + SSDP/SOAP 控制面）。整块可缺省，默认启用。
	DLNA *DLNAConfig `json:"dlna,omitempty"`
	// Player 是旧版单设备配置，只在 speakers[] 为空时被升级成一台音箱。
	// 用指针 + omitempty：升级完成后保存配置就不会再带上这个块。
	Player *PlayerConfig `json:"player,omitempty"`

	// 播放队列持久化：每台音箱一份 <工作目录>/state/queue-<id>.json，
	// 重启后恢复列表/进度/心动/音量。恢复时不会自动出声（设备端还在播就接着认领）。
	QueuePersist bool `json:"queue_persist"`

	// 播放日志写回：把真实播放记录写进网易云「最近播放 / 听歌排行」。
	// 用 *bool 是为了让**老配置**（没有这个键）也默认为开——bool 的零值是 false，
	// 直接写 bool 会让所有升级用户静默丢掉这个能力。
	Scrobble *bool `json:"scrobble,omitempty"`
	// 一首歌至少播多少秒才上报（默认 30，见 DefaultScrobbleMinSeconds）。
	// 不足的上报会被网易云丢掉；整首比这个门槛短的按「完整播完」算。
	ScrobbleMinSeconds int `json:"scrobble_min_seconds"`

	// 下面两个不是配置项，由 Normalize 填：
	// BaseDir  = 配置文件所在目录（认证文件与运行态快照都相对它解析）
	// ConfigPath = 实际加载的文件（discoverConfig 可能选中 xiaoai-mb.json 也可能是 config.json，
	//            写回时必须知道到底是哪一个）
	BaseDir    string `json:"-"`
	ConfigPath string `json:"-"`
	// SSHCredFile / SSHCredKeyFile 是 SSH 凭据容器（AES-GCM）的绝对路径，
	// 由 Normalize 按配置文件目录填，不写进配置。
	SSHCredFile    string `json:"-"`
	SSHCredKeyFile string `json:"-"`
	// AuthFile / AuthKeyFile 是访问密码容器（auth.json，AES-GCM）。
	// 同样只由 Normalize 填：密码不在 config.json 里留任何痕迹。
	AuthFile    string `json:"-"`
	AuthKeyFile string `json:"-"`
}

func boolPtr(v bool) *bool { return &v }

// ScrobbleEnabled 判断是否写回播放记录：没写这个键的老配置一律视为开启。
func (c Config) ScrobbleEnabled() bool { return c.Scrobble == nil || *c.Scrobble }

func Default() Config {
	return Config{
		Listen:     "0.0.0.0:8088",
		PublicBase: "http://127.0.0.1:8088",
		CookieFile: "cookie.json",
		Quality:    "exhigh",
		// 默认与 jar / 播放记录写回保持同一套桌面端身份，见 NeteaseIdentity 的注释。
		NeteaseIdentity: "pc-client",
		Window:          20,
		Loop:            "list",
		StreamMode:      "redirect",

		QueuePersist: true,

		Scrobble:           boolPtr(true),
		ScrobbleMinSeconds: DefaultScrobbleMinSeconds,

		HotmodeExtendBelow:   0, // 0 → 跟随 window（在 Load 里解析）
		HotmodeExtendMaxFail: 3,
		Xiaomi: XiaomiConfig{
			TokenFile: ".mina_token.json",
			// KeyFile 故意留空：必须由最终确定的 token_file 推导出来。
			// 这里若给个默认值，就会挡住下面的推导逻辑，
			// 结果密钥按相对路径落到进程 cwd（实测跑到 /root/），而认证文件用绝对路径。
		},
		// 故意**不**预置 Player 块：全新安装时 speakers 为空是合法状态，
		// 由配置向导负责添加第一台音箱。以前这里塞一个 noop 占位，结果用户的
		// config.json 里会出现一台他没配过的「默认」音箱，HA 里还会长出四个实体。
		// 旧配置的 player 块仍然会在 NormalizeSpeakers 里被升级成音箱（兼容）。
	}
}

// NormalizeSpeakers 把旧 player 块升级成 speakers[]，并补齐每台的默认值。
// 独立出来是为了让命令行 -player 覆盖后还能再跑一遍。
func NormalizeSpeakers(cfg *Config) error {
	// 只有**显式的旧版 player 块**才升级成 speakers[]。
	// 手工构造的 Config、或者配置里 speakers 被清空的情况都不该凭空造出一台音箱。
	if len(cfg.Speakers) == 0 && cfg.Player != nil {
		pl := cfg.Player
		sp := SpeakerConfig{
			ID:          "default",
			Name:        "默认",
			SSHHost:     pl.SSHHost,
			SSHKey:      pl.SSHKey,
			UbusTimeout: pl.UbusTimeout,
			Media:       pl.Media,
			PlayType:    pl.PlayType,
			StatusPoll:  pl.StatusPoll,
		}
		w := pl.UseWindow
		sp.UseWindow = &w
		switch pl.Type {
		case "", "mina":
			sp.Control = "cloud"
		case "ubus-ssh":
			sp.Control = "ssh"
		case "noop":
			// 显式写 noop 才保留；缺省/未知值不能静默变成 noop
			sp.Control = "noop"
		default:
			return fmt.Errorf("旧版 player.type=%q 不支持（mina / ubus-ssh / noop）", pl.Type)
		}
		if sp.Control == "ssh" {
			sp.Name = "默认（SSH）"
		} else if sp.Control == "cloud" {
			sp.Name = "默认（云端）"
		}
		cfg.Speakers = []SpeakerConfig{sp}
	}

	needCloud := false
	// 已显式给出 id 的先占位：自动生成时避开它们，一次 Normalize 内不产生重号。
	taken := make(map[string]bool, len(cfg.Speakers))
	for _, sp := range cfg.Speakers {
		if sp.ID != "" {
			taken[sp.ID] = true
		}
	}
	for i := range cfg.Speakers {
		sp := &cfg.Speakers[i]
		// 旧值：custom 同时表达"增强固件 + SSH 传输"。拆成两根轴之后不再接受 custom。
		if strings.EqualFold(sp.Control, "custom") {
			sp.Runtime = "enhanced"
			sp.Control = "ssh"
		}
		if sp.Control == "" {
			sp.Control = "cloud" // 用户约定：不设置默认走云端
		}
		sp.Control = strings.ToLower(sp.Control)
		sp.Runtime = strings.ToLower(strings.TrimSpace(sp.Runtime))
		if sp.Runtime == "" {
			sp.Runtime = "stock"
		}
		if sp.StatusMode == "" {
			switch {
			case sp.Runtime == "enhanced":
				// 增强固件默认让设备自己上报（毫秒级感知、免轮询）
				sp.StatusMode = "push"
			case sp.Control == "ssh":
				if sp.StatusPoll == -1 {
					sp.StatusMode = "none"
				} else {
					sp.StatusMode = "ssh"
				}
			case sp.Control == "cloud":
				if sp.StatusPoll == -1 {
					sp.StatusMode = "none"
				} else {
					sp.StatusMode = "cloud"
				}
			default:
				sp.StatusMode = "none"
			}
		}
		sp.StatusMode = strings.ToLower(sp.StatusMode)
		if sp.StatusMode == "push" || sp.StatusMode == "none" {
			sp.StatusPoll = -1
		}
		if sp.ID == "" {
			// 随机内部 id（用户只看到 name），不用 spk1 序号——见 newSpeakerID 注释
			sp.ID = newSpeakerID(taken)
			taken[sp.ID] = true
		}
		if sp.Name == "" {
			sp.Name = sp.ID
		}
		if sp.PlayType == 0 {
			sp.PlayType = 1
		}
		// 轮询用的稳态间隔只看状态通道，和控制通道无关（跨源时也是这个口径）。
		if sp.StatusPoll == 0 {
			switch sp.StatusMode {
			case "ssh", "cloud":
				// 稳态统一 60s：外部变更靠 5s×3 的 burst，以及 SSE（变化才推）
				sp.StatusPoll = 60
			default:
				sp.StatusPoll = -1
			}
		}
		if sp.UseWindow == nil {
			w := sp.Control != "noop"
			sp.UseWindow = &w
		}
		// SSH 参数：控制走 SSH 或状态走 SSH 轮询，任一成立就必须有地址。
		if sp.Control == "ssh" || sp.StatusMode == "ssh" {
			if sp.SSHHost == "" {
				return fmt.Errorf("speaker %q 选择了 SSH（control 或 status_mode），但缺少 ssh_host", sp.Name)
			}
			if sp.SSHUser == "" {
				sp.SSHUser = "root"
			}
			if sp.UbusTimeout <= 0 {
				sp.UbusTimeout = 5
			}
		}
		switch sp.Control {
		case "ssh":
			if sp.Media == "" {
				sp.Media = "common"
			}
		case "cloud":
			needCloud = true
			if sp.Media == "" {
				sp.Media = "app_ios"
			}
		case "noop":
			if sp.Media == "" {
				sp.Media = "common"
			}
		default:
			return fmt.Errorf("speaker %q 的 control=%q 不支持（cloud / ssh / noop）", sp.Name, sp.Control)
		}
		// 状态走云端轮询也需要小米凭据（与控制通道无关）。
		if sp.StatusMode == "cloud" {
			needCloud = true
		}
	}

	if needCloud {
		if cfg.Xiaomi.TokenFile == "" {
			cfg.Xiaomi.TokenFile = ".mina_token.json"
		}
		if cfg.Xiaomi.KeyFile == "" {
			cfg.Xiaomi.KeyFile = cfg.Xiaomi.TokenFile + ".key"
		}
	}
	// 旧 player 块的使命到此完成：要么被升级成 speakers[]，要么本来就被 speakers[] 取代。
	// 留着它，配置页保存时就会把一堆废弃字段又写回文件。
	cfg.Player = nil
	return nil
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return cfg, err
			}
		} else if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, err
		}
	}
	if err := Normalize(&cfg, path); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Normalize 补齐缺省值、按配置文件目录解析认证路径、把旧 player 块升级成 speakers[]，
// 并记下 BaseDir / ConfigPath。
//
// 导出它是因为**保存必须走同一套**：否则网页写回去的东西和重启后 Load 出来的不是
// 同一回事（默认值忽有忽无、相对/绝对路径来回变），也没法可靠地比对“改了哪些项”。
func Normalize(cfg *Config, path string) error {
	d := Default()
	if cfg.Listen == "" {
		cfg.Listen = d.Listen
	}
	if cfg.PublicBase == "" {
		cfg.PublicBase = d.PublicBase
	}
	if cfg.CookieFile == "" {
		cfg.CookieFile = d.CookieFile
	}
	if cfg.CookieKeyFile == "" {
		cfg.CookieKeyFile = cfg.CookieFile + ".key"
	}
	if cfg.Quality == "" {
		cfg.Quality = d.Quality
	}
	if cfg.NeteaseIdentity == "" {
		cfg.NeteaseIdentity = d.NeteaseIdentity
	}
	if cfg.Window <= 0 {
		cfg.Window = d.Window
	}
	// 无限心动：0 = 跟随 window，负数 = 关闭；上限缺省 3 次
	if cfg.HotmodeExtendBelow == 0 {
		cfg.HotmodeExtendBelow = cfg.Window
	}
	if cfg.HotmodeExtendBelow < 0 {
		cfg.HotmodeExtendBelow = 0
	}
	if cfg.HotmodeExtendMaxFail <= 0 {
		cfg.HotmodeExtendMaxFail = d.HotmodeExtendMaxFail
	}
	if cfg.Loop == "" {
		cfg.Loop = d.Loop
	}
	if cfg.StreamMode == "" {
		cfg.StreamMode = d.StreamMode
	}
	// 老配置没有 scrobble 键：nil → 开启（显式 false 才关）。
	if cfg.Scrobble == nil {
		cfg.Scrobble = d.Scrobble
	}
	if cfg.ScrobbleMinSeconds <= 0 {
		cfg.ScrobbleMinSeconds = d.ScrobbleMinSeconds
	}
	if cfg.Player != nil {
		p := *cfg.Player
		if p.Type == "" {
			p.Type = d.Player.Type
		}
		if p.Media == "" {
			p.Media = d.Player.Media
		}
		if p.UbusTimeout <= 0 {
			p.UbusTimeout = d.Player.UbusTimeout
		}
		cfg.Player = &p
	}
	if cfg.Xiaomi.TokenFile == "" {
		cfg.Xiaomi.TokenFile = d.Xiaomi.TokenFile
	}
	if cfg.Xiaomi.KeyFile == "" {
		cfg.Xiaomi.KeyFile = cfg.Xiaomi.TokenFile + ".key"
	}
	// 电视直播订阅：名字/地址去空白；没名字自动补「订阅N」；刷新间隔缺省 6 小时。
	if cfg.Live != nil {
		lv := *cfg.Live
		// 切片要另开一份：直接改 lv.Subscriptions[i] 会写进调用方原来的底层数组，
		// 让「保存前/后」两份配置互相污染（ChangedKeys 依赖两边独立可比）。
		lv.Subscriptions = append([]LiveSubscription(nil), cfg.Live.Subscriptions...)
		for i := range lv.Subscriptions {
			lv.Subscriptions[i].Name = strings.TrimSpace(lv.Subscriptions[i].Name)
			lv.Subscriptions[i].URL = strings.TrimSpace(lv.Subscriptions[i].URL)
			if lv.Subscriptions[i].Name == "" {
				lv.Subscriptions[i].Name = fmt.Sprintf("订阅%d", i+1)
			}
		}
		if lv.RefreshMinutes == 0 {
			lv.RefreshMinutes = DefaultLiveRefreshMinutes
		}
		if lv.Display == "" {
			lv.Display = LiveDisplayChannel
		}
		cfg.Live = &lv
	}

	if cfg.DLNA != nil {
		// 深拷贝：json.Decode 会原地复用非 nil 指针，浅拷贝会让 ChangedKeys 永远查不出
		// DLNA 块的变动（与 LiveConfig 同样的坑，见 AGENTS.md）。
		dl := *cfg.DLNA
		cfg.DLNA = &dl
	}

	// 中继转码参数：顶层 relay 块。旧配置把参数放在 dlna 块（DeprecatedTranscode）
	// ——迁移过来（relay 键优先，dlna 键兜底）。注意从磁盘现值取旧键时必须**读值
	// 而不是复用指针**：嵌入结构体的 *bool 与调用方共享底层数据，直接引用会别名。
	// 迁移完把 dlna.DeprecatedTranscode 置 nil：写回时旧键消失（新 schema 收敛）。
	// Relay 为 nil 老配置也会建一份默认块：管理页保存时整块提交，避免 nil 丢键。
	rl := cfg.Relay
	if rl == nil {
		rl = &RelayConfig{}
	} else {
		v := *rl
		rl = &v
	}
	dl := cfg.DLNA
	var old *DeprecatedTranscode
	if dl != nil && dl.DeprecatedTranscode != nil {
		v := *dl.DeprecatedTranscode
		old = &v
	}
	if rl.Mode == "" && old != nil {
		rl.Mode = old.Mode
	}
	if rl.MaxSeconds == 0 && old != nil {
		rl.MaxSeconds = old.MaxSeconds
	}
	if rl.SegmentSeconds == 0 && old != nil {
		rl.SegmentSeconds = old.SegmentSeconds
	}
	if rl.WindowSize == 0 && old != nil {
		rl.WindowSize = old.WindowSize
	}
	if rl.FFMpeg == "" && old != nil {
		rl.FFMpeg = old.FFMpeg
	}
	if rl.AllowPrivateUpstream == nil && old != nil {
		if old.AllowPrivateUpstream != nil {
			v := *old.AllowPrivateUpstream
			rl.AllowPrivateUpstream = &v
		}
	}
	if rl.Mode == "" {
		rl.Mode = "auto"
	}
	if rl.SegmentSeconds <= 0 {
		rl.SegmentSeconds = 6
	}
	if rl.WindowSize <= 0 {
		rl.WindowSize = 20
	}
	if rl.MaxSeconds <= 0 {
		rl.MaxSeconds = 86400
	}
	if rl.FFMpeg == "" {
		rl.FFMpeg = "/usr/bin/ffmpeg"
	}
	cfg.Relay = rl
	// 迁移完成：dlna 块不再持有旧转码键（写回时消失，新 schema 收敛）。
	if dl != nil {
		dl.DeprecatedTranscode = nil
	}

	// 认证文件的相对路径**相对配置文件**，而不是进程 cwd。
	// 否则 `xiaoai-mb -config /x/config.json -login xiaomi` 会把 token 写到当前目录，
	// 而且换个目录跑就会"找不到已登录的凭据"（实机踩过）。
	baseDir := "."
	if path != "" {
		baseDir = filepath.Dir(path)
	}
	cfg.BaseDir = baseDir
	cfg.ConfigPath = path
	if cfg.Xiaomi.TokenFile != "" && !filepath.IsAbs(cfg.Xiaomi.TokenFile) {
		cfg.Xiaomi.TokenFile = filepath.Join(baseDir, cfg.Xiaomi.TokenFile)
	}
	if cfg.Xiaomi.KeyFile != "" && !filepath.IsAbs(cfg.Xiaomi.KeyFile) {
		cfg.Xiaomi.KeyFile = filepath.Join(baseDir, cfg.Xiaomi.KeyFile)
	}
	if cfg.CookieFile != "" && !filepath.IsAbs(cfg.CookieFile) {
		cfg.CookieFile = filepath.Join(baseDir, cfg.CookieFile)
	}
	if cfg.CookieKeyFile != "" && !filepath.IsAbs(cfg.CookieKeyFile) {
		cfg.CookieKeyFile = filepath.Join(baseDir, cfg.CookieKeyFile)
	}
	// SSH 凭据固定放配置文件目录（不单独暴露成配置项）：
	// 换工作目录时跟着配置走，不会出现“配置还在、凭据找不到”。
	cfg.SSHCredFile = filepath.Join(baseDir, "ssh.json")
	cfg.SSHCredKeyFile = cfg.SSHCredFile + ".key"
	// 访问密码同理，独立加密文件（见 internal/webauth）。
	cfg.AuthFile = filepath.Join(baseDir, "auth.json")
	cfg.AuthKeyFile = cfg.AuthFile + ".key"

	return NormalizeSpeakers(cfg)
}

// CheckCloudReady 是**运行**前的检查（登录模式不走这里）：
// 云端音箱必须有可用的认证文件，否则直接报错让人去登录，
// 而不是像以前那样悄悄用密码重登、把账号撞进风控。
func CheckCloudReady(cfg Config) error {
	needCloud := false
	for _, sp := range cfg.Speakers {
		// 控制走云端，或状态走云端轮询（跨源）都需要小米凭据。
		if sp.Control == "cloud" || sp.StatusMode == "cloud" {
			needCloud = true
			break
		}
	}
	if !needCloud {
		return nil
	}
	// user / device_id 都可以从认证文件里读（QR 登录会自动生成 device_id），
	// 所以这里只检查"有没有登录过"这一件事。
	if _, err := os.Stat(cfg.Xiaomi.TokenFile); err != nil {
		return fmt.Errorf("小米账号未登录：先运行 xiaoai-mb -login xiaomi（认证文件 %s 不存在）", cfg.Xiaomi.TokenFile)
	}
	return nil
}
