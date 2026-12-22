package player

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/sshcred"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
)

// Player 是“设备侧执行面”的抽象。设备不在线/正在调试时用 noop，整套逻辑照样能跑。
//
// 约定（重要，别加回来）：**下发指令是一锤子买卖**。
// 传输层失败时不保证命令有没有被执行，因此任何实现都不得自动重发；
// 「验证确认未生效」的补发只允许出现在上层明确核对过设备真值之后
// （seek / 起播确认都不再做自动重发，见 internal/app）。
type Player interface {
	Play(ctx context.Context, url string, t netease.Track) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Next(ctx context.Context) error
	Prev(ctx context.Context) error
	Stop(ctx context.Context) error
	Seek(ctx context.Context, positionMs int) error
	Volume(ctx context.Context, value int) error
	Describe() string
}

// TransportMonitor 是长连接播放器的可选能力：传输层断开时向 Down 发一次信号
// （缓冲 1、非阻塞，重复断开不排队）。服务端据此立即安排一次探测/重连，
// 判定规则见 internal/app/poll.go 的 liveness。
type TransportMonitor interface {
	Down() <-chan struct{}
}

// WindowTrack 是推给设备的一首。
//
// SongID 是网易云原始 id。AIVS `payload` 分支的 `audio_id` 是**字符串**、支持 64 位，
// 所以不再需要自建小整数——`musics[]` 分支那个 `global_id` 的 int32 限制随之作废，
// `songToDev`/`devToSong` 映射表已删除。
//
// URL 仍指向本服务的稳定 locator（`/s/<songID>`）：设备每次起播才现取现跳，
// 从而绕开网易云直链 20 分钟就过期的问题。**这一层转发躲不掉**——小米自己
// 也是用 `cp_resource_locator` 做同样的事。
type WindowTrack struct {
	SongID   int64
	Duration int
	URL      string
	// Source 是上报给设备的 cp.name。空 = wangyiyun（网易云自有队列）。
	// DLNA 投屏填 "dlna"：设备的 payload_source() 据此上报 source=dlna，
	// 服务端 external.go 才能正确分流（2026-12-21 实机验证）。
	Source string
}

// WindowPlayer 是可选能力：把整窗推给 mediaplayer 的 player_play_music。
// 只有 player.use_window=true 且设备空闲时才启用。
type WindowPlayer interface {
	PlayWindow(ctx context.Context, items []WindowTrack, start int) error
}

// LiveSourcesPlayer 是可选的「多线路直播」能力：把整组线路下发给增强壳，
// 由设备自己看播放结果切源。原厂/旧壳不实现，服务端退回单 URL + 手动切线路。
type LiveSourcesPlayer interface {
	PlayLive(ctx context.Context, url string, sources []string, key string, t netease.Track) error
}

// OverlayPlayer 是可选能力：把一段 URL 当 TTS 式覆盖层（播报）播出。
//
// 设备的覆盖层分支（增强壳的 type==1/11、原厂厂商库的 mibrain 通道）会临时
// 借用主引擎播覆盖层音频，播完自动回到主内容的原位置与播放态（stash/restore，
// 2026-11-24 实机：225.9s 处被 13s TTS 打断，结束后原位置续播；暂停曲恢复后
// 仍是暂停态）。
//
// **只有 type=1/11 走 stash/restore 分支**，其余 type 都被当成「列表里的一条轨」，
// 播完跳下一首（type=4 实测跳歌）。详见 xiaoai-ha-agent/docs/VOICE-HA.md §5.1。
//
// durationMs 可选（>0 才下发）：设备侧仅作展示/估算，不影响覆盖层语义。
// noop 播放器**不实现**本接口——它不出声，服务端据此给出明确的"不支持"。
type OverlayPlayer interface {
	PlayOverlay(ctx context.Context, url string, durationMs int) error
}

// OverlayPayload 编 player_play_url 的覆盖层参数（ubusSSH 与 mina 共用）。
//
// type=1 + media=mibrain 是实测唯一的覆盖层组合（与原厂整点报时同款；type=11
// 行为相同但不点 LED3，要换随时可换）。auth 必须 false：URL 是外部地址
// （HA TTS 代理等），设备直接拉流，拼设备授权反而会 401。
func OverlayPayload(url string, durationMs int) map[string]any {
	p := map[string]any{"url": url, "type": 1, "media": "mibrain", "auth": false}
	if durationMs > 0 {
		p["duration"] = durationMs
	}
	return p
}

// LoopSetter 是可选能力：设置设备侧循环模式。
//
// payload 建立的列表**播完即停**（不像 musics[] 的 `play_mode: LoopSequence` 会自己循环），
// 所以每次推窗后要显式设一次 `player_set_loop {type:1}`，才能与我们"窗口 + 绕回检测"
// 的既有模型保持一致（包括 queue.LoopNone 靠"绕回队首"判定播完那套）。
type LoopSetter interface {
	SetLoop(ctx context.Context) error
}

// WindowAppender 是可选能力：把曲目以增量方式追加到现有设备窗口，不打断正在播放的曲目。
// 仅定制 mediaplayer 壳支持（原厂播放器收到 APPEND 会跳到新加的第一首）。
type WindowAppender interface {
	AppendWindow(ctx context.Context, items []WindowTrack) error
	InsertFrontWindow(ctx context.Context, items []WindowTrack) error
}

// WindowPayload 把一窗曲目编成 AIVS 标准 payload（默认 REPLACE_ALL 替换列表）。
func WindowPayload(items []WindowTrack) string {
	return WindowPayloadWithBehavior(items, "REPLACE_ALL")
}

// WindowPayloadWithBehavior 把曲目编成 AIVS 标准 payload，并支持指定 play_behavior
// （REPLACE_ALL / APPEND / INSERT_FRONT）。
//
// 三个字段是实测出来的硬要求（详见 docs/MEDIA-ARCH.md §7.1.2）：
//   - `audio_type` 必须是**顶层字符串 "MUSIC"**：不给/给错会被当 TTS，设备就不做
//     音乐记账，`play_song_detail`/`track_list`/`audio_meta` 全空；
//   - `needs_loadmore` 必须 0：否则设备播完这批会去小米云端 loadmore，
//     把小米自己的内容续进我们的队列；
//   - `stream.url` 用我们自己的 locator，`authentication` 保持 false。
func WindowPayloadWithBehavior(items []WindowTrack, behavior string) string {
	if behavior == "" {
		behavior = "REPLACE_ALL"
	}
	list := make([]map[string]any, 0, len(items))
	for i, it := range items {
		cp := "wangyiyun"
		if it.Source != "" {
			cp = it.Source
		}
		list = append(list, map[string]any{
			"item_id": map[string]any{
				"audio_id": strconv.FormatInt(it.SongID, 10),
				"cp":       map[string]any{"name": cp},
			},
			"offset": i,
			"stream": map[string]any{
				"url":            it.URL,
				"authentication": false,
				"duration_in_ms": it.Duration,
				"offset_in_ms":   0,
				"redirect":       false,
			},
		})
	}
	// 注意外面必须再包一层 {"payload": ...}：parse_audio_player 先找 payload 字段，
	// 找不到就 "failed by no payload field" 直接返回（实测踩过）。
	return mustJSON(map[string]any{
		"payload": map[string]any{
			"play_behavior":  behavior,
			"audio_type":     "MUSIC",
			"needs_loadmore": 0,
			"audio_items":    list,
		},
	})
}

// DeviceStatus 是 mediaplayer 的 player_get_play_status 回复。实机形态：
//
//	{"code":0,"info":"{ status, volume, loop_type, media_type,
//	                    play_song_detail:{audio_id, position, duration, global_id},
//	                    track_list:[…] }"}
//
// 关键：真正的细节在 **`play_song_detail` 里另起一层**，不是平铺在 info 顶层。
// 而且 `musics[]` 方式下发的条目 `audio_id` 恒为 "0"，**身份只能靠 `global_id` 认**。
type DeviceStatus struct {
	Status    int    // 1=播放中（实测），0=停止，2=暂停
	Volume    int    // 0-100
	LoopType  int    // 循环模式（内部枚举，2=列表循环）
	MediaType int    // audiotype，13=音乐
	AudioID   string // play_url 方式下是我们传的 id；musics 方式恒为 "0"
	GlobalID  int64  // musics[] 里的 global_id —— 唯一可靠的曲目身份
	Position  int    // 毫秒
	Duration  int    // 毫秒
	// window_pull 是增强壳的能力位：true 表示设备会主动拉 /api/device/window，
	// 服务端不该再替它做窗口续推。字段不存在时 WindowPullSet=false，按 false（推送）处理。
	WindowPull    bool
	WindowPullSet bool
	// 增强壳上报的内容来源与覆盖层信息
	Source    string // "music" | "app" | "live" | "tts" | "alarm" | "url" | "dlna" | "bt" | "idle"
	AudioType string // "MUSIC" | "TTS" ...
	Overlay   bool   // true 表示 TTS/报时等覆盖层正在播放
	Loadmore  string // "cloud" | "server" | "none"
	// 增强壳直播多线路自管状态（旧壳/原厂不报，LiveState 为空）
	LiveState        string // playing | switching | backoff | paused | stopped
	LiveLine         int    // 当前线路下标（0 起）
	LiveLines        int    // 会话线路总数
	LiveLineSwitches int    // 设备侧自动换线累计次数
	LiveTriedMask    int    // 本轮已失败线路位图
	Raw              map[string]any
}

func (s DeviceStatus) Playing() bool { return s.Status == 1 }

// TrackID 返回可用于回查队列的曲目 id。
// musics 方式的 audio_id 是常量 "0"，只有 global_id 有意义；play_url 方式反之
// （global_id 是 0x7FFFFFFF 哨兵）。
func (s DeviceStatus) TrackID() int64 {
	switch {
	case s.GlobalID > 0 && s.GlobalID != 0x7FFFFFFF:
		return s.GlobalID
	case s.AudioID != "" && s.AudioID != "0":
		return util.ParseInt64(s.AudioID)
	}
	return 0
}

// StatusProbe 是可选能力：能向设备问“现在播到哪了”。
// 不实现的 Player（比如 noop）退回纯服务端计时。
type StatusProbe interface {
	Status(ctx context.Context) (DeviceStatus, error)
}

// ---------- noop ----------

type noopPlayer struct{}

// NewNoop 返回一个只打日志、不碰设备的播放器。
func NewNoop() Player { return noopPlayer{} }

// IsNoop 报告播放器是否只是占位（不碰设备、不会发出任何声音）。
//
// 只有配置里显式写 control=noop 才会得到它（factory 不再自动降级）。
// 这种播放器下服务端的播放位置只是本地插值，**不能当成真实播放**统计——
// 否则会把「实际没响」的曲目当成听过写回网易云（2026-12-02 早上因此误报 75 条）。
func IsNoop(p Player) bool {
	_, ok := p.(noopPlayer)
	return ok
}

func (noopPlayer) Play(ctx context.Context, url string, t netease.Track) error {
	log.Printf("[noop] play  %-40s %s", t.Label(), url)
	return nil
}
func (noopPlayer) Pause(ctx context.Context) error  { log.Printf("[noop] pause"); return nil }
func (noopPlayer) Resume(ctx context.Context) error { log.Printf("[noop] resume"); return nil }
func (noopPlayer) Next(ctx context.Context) error   { log.Printf("[noop] next"); return nil }
func (noopPlayer) Prev(ctx context.Context) error   { log.Printf("[noop] prev"); return nil }
func (noopPlayer) Stop(ctx context.Context) error   { log.Printf("[noop] stop"); return nil }
func (noopPlayer) Seek(ctx context.Context, ms int) error {
	log.Printf("[noop] seek %dms", ms)
	return nil
}
func (noopPlayer) Volume(ctx context.Context, v int) error {
	log.Printf("[noop] volume %d", v)
	return nil
}
func (noopPlayer) Describe() string { return "noop（只打日志，不碰设备）" }

// ---------- ubus over ssh ----------

// 编译期能力断言：ubusSSHPlayer 支持窗口 / 增量窗 / 循环 / 直播多源 / 覆盖层。
var (
	_ WindowPlayer      = (*ubusSSHPlayer)(nil)
	_ WindowAppender    = (*ubusSSHPlayer)(nil)
	_ LoopSetter        = (*ubusSSHPlayer)(nil)
	_ LiveSourcesPlayer = (*ubusSSHPlayer)(nil)
	_ OverlayPlayer     = (*ubusSSHPlayer)(nil)
)

type ubusSSHPlayer struct {
	host    string // 原始 root@host:port，只用于日志
	addr    string // 实际拨号地址 host:port
	user    string
	auth    []ssh.AuthMethod
	timeout int
	media   string
	playTyp int
	// opMu 串行化所有远端操作：ubus 调用很轻，但媒体操作要按顺序落到设备上；
	// 连接本身是常驻的，串行不再是为了规避握手（那是老实现的限制）。
	opMu sync.Mutex

	// 常驻连接。connMu 只保护 client 指针；拨号/关闭都在锁内，避免并发重拨。
	connMu sync.Mutex
	client *ssh.Client
	down   chan struct{} // 断开信号（缓冲 1）
	done   chan struct{} // Close 时关闭，停止 keepalive
	closed bool
}

// sshKeepAlive 是应用层心跳间隔。SSH 本身不保证半开连接会被发现（拔电/WiFi 掉线
// 不会有 FIN），而内核 TCP keepalive 的探测次数不可控（默认 9 次，最坏 2 分钟级）。
const sshKeepAlive = 15 * time.Second

// sshOpTimeout 是单次远端命令的硬上限（见 runOutInput 的注释）。
const sshOpTimeout = 10 * time.Second

// NewUbusSSH 返回通过 SSH 调设备 ubus 的播放器。
//
// 认证走 golang.org/x/crypto/ssh（内存里的私钥/密码），不再 fork 一个 `ssh` 进程：
// 密码认证因此可用，私钥也不必以明文文件形式落盘。
//
// 连接是**常驻**的：每条操作只开一个 channel，不再重新握手（实测一次握手
// 0.3~0.4s，连点下一首/拖音量时还会把设备 sshd 撞到 connection reset）。
func NewUbusSSH(sp config.SpeakerConfig, cred sshcred.Entry) (Player, error) {
	user, addr := sshcred.SplitHost(sp.SSHHost, sp.SSHUser)
	methods, err := sshcred.AuthMethods(cred)
	if err != nil {
		return nil, fmt.Errorf("%s 的 SSH 凭据不可用：%w", sp.Name, err)
	}
	p := &ubusSSHPlayer{
		host:    sp.SSHHost,
		addr:    addr,
		user:    user,
		auth:    methods,
		timeout: sp.UbusTimeout,
		media:   sp.Media,
		playTyp: sp.PlayType,
		down:    make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	go p.keepaliveLoop()
	return p, nil
}

func (p *ubusSSHPlayer) Describe() string {
	return fmt.Sprintf("ubus-ssh → %s（media=%s，常驻连接）", p.host, p.media)
}

// Down 实现 player.TransportMonitor：连接断开时通知服务端安排一次探测/重连。
func (p *ubusSSHPlayer) Down() <-chan struct{} { return p.down }

// Close 停止心跳并断开常驻连接（Session 停止 / 热重载时调用）。
func (p *ubusSSHPlayer) Close() error {
	p.connMu.Lock()
	if p.closed {
		p.connMu.Unlock()
		return nil
	}
	p.closed = true
	c := p.client
	p.client = nil
	p.connMu.Unlock()
	close(p.done)
	if c != nil {
		_ = c.Close()
	}
	return nil
}

// ensureClient 返回可用连接，必要时拨号。调用方持有 opMu 或不与操作并发。
func (p *ubusSSHPlayer) ensureClient(ctx context.Context) (*ssh.Client, error) {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	if p.closed {
		return nil, Wrap(ErrTransport, fmt.Errorf("ssh %s：播放器已关闭", p.host))
	}
	if p.client != nil {
		return p.client, nil
	}
	timeout := 8 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 && d < timeout {
			timeout = d
		}
	}
	client, err := sshcred.DialPersist(ctx, p.addr, p.user, p.auth, timeout)
	if err != nil {
		return nil, classifySSHErr(fmt.Errorf("ssh %s：%w", p.host, err))
	}
	p.client = client
	return client, nil
}

// invalidate 关掉当前连接并通知服务端。只在「连接曾经存在」时发信号，
// 避免关机/热重载时误报一次离线。
func (p *ubusSSHPlayer) invalidate() {
	p.connMu.Lock()
	c := p.client
	p.client = nil
	closed := p.closed
	p.connMu.Unlock()
	if c == nil {
		return
	}
	_ = c.Close()
	if !closed {
		select {
		case p.down <- struct{}{}:
		default:
		}
	}
}

// keepaliveLoop 是半开连接的唯一发现手段。
//
// 用 SSH 全局请求而不是 `exec true`：后者每 15s 在设备上 fork 一个进程。
// wantReply=true 时服务端必须回 REQUEST_SUCCESS/FAILURE（Dropbear 不支持该请求
// 也会回 failure），所以拿到任何回复都代表链路活着；错误或超时就作废连接。
func (p *ubusSSHPlayer) keepaliveLoop() {
	t := time.NewTicker(sshKeepAlive)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-t.C:
		}
		p.connMu.Lock()
		c := p.client
		p.connMu.Unlock()
		if c == nil {
			continue // 还没连上（或已断开待重拨），交给探测路径
		}
		// SendRequest 没有 ctx：用 goroutine + 超时兜底，超时就作废连接（Close 会
		// 让阻塞的调用立刻返回），避免心跳 goroutine 永久卡住。
		res := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			res <- err
		}()
		select {
		case err := <-res:
			if err != nil {
				log.Printf("[ssh] %s 心跳失败：%v", p.host, err)
				p.invalidate()
			}
		case <-time.After(10 * time.Second):
			log.Printf("[ssh] %s 心跳超时 → 作废连接", p.host)
			p.invalidate()
		case <-p.done:
			return
		}
	}
}

// classifySSHErr 把握手/认证错误分成「凭据问题」和「传输问题」。
func classifySSHErr(err error) error {
	if err == nil {
		return nil
	}
	// x/crypto 没有导出认证错误类型，只认它固定的文案。
	if strings.Contains(err.Error(), "unable to authenticate") ||
		strings.Contains(err.Error(), "no supported methods remain") {
		return Wrap(ErrAuth, err)
	}
	return Wrap(ErrTransport, err)
}

// runOutInput 在常驻连接上开一个 channel 执行远端命令。
//
// 超时/中断会作废整条连接（ssh.Channel 没有 deadline），下一次操作自动重拨。
// 命令失败**不重发**：见 Player 接口上的约定。
func (p *ubusSSHPlayer) runOutInput(ctx context.Context, remote string, stdin []byte) ([]byte, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()

	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := client.NewSession()
	if err != nil {
		p.invalidate()
		return nil, Wrap(ErrTransport, fmt.Errorf("ssh %s 建立会话失败：%w", p.host, err))
	}
	defer sess.Close()
	if stdin != nil {
		sess.Stdin = bytes.NewReader(stdin)
	}

	// 单次远端命令的硬上限：ubus 调用是毫秒级，窗口推送也在 1~2s 内；10s 还没回
	// 基本就是设备卡死。**不要**拿 ctx 的 deadline 当这个上限——handler 的 ctx 普遍
	// 给 15~30s，那样"卡死"会被误判成"调用方取消"（不算设备不可达）。
	timeout := sshOpTimeout
	type runRes struct {
		out []byte
		err error
	}
	ch := make(chan runRes, 1)
	go func() {
		out, err := sess.CombinedOutput(remote)
		ch <- runRes{out, err}
	}()
	select {
	case r := <-ch:
		if r.err == nil {
			return r.out, nil
		}
		// ExitError = 命令真的执行了、只是退出码非 0。ubus CLI 把 ubus 状态码
		// 直接当退出码返回：7=TIMEOUT、10=CONNECTION_FAILED 说明 mediaplayer/ubusd
		// 没响应（设备可达但服务卡死），要按"不可达"计数；其余（参数错、方法不存在、
		// 业务拒绝）都只是命令失败。
		var exitErr *ssh.ExitError
		if errors.As(r.err, &exitErr) {
			class := ErrCommand
			switch exitErr.ExitStatus() {
			case 7, 10: // UBUS_STATUS_TIMEOUT / UBUS_STATUS_CONNECTION_FAILED
				class = ErrTransport
			}
			return r.out, Wrap(class, fmt.Errorf("ssh %s 执行失败: %v: %s",
				p.host, r.err, strings.TrimSpace(string(r.out))))
		}
		p.invalidate()
		return r.out, Wrap(ErrTransport, fmt.Errorf("ssh %s 执行中断：%w", p.host, r.err))
	case <-time.After(timeout):
		if ctx.Err() != nil {
			// 调用方自己的 ctx 到点/断开：不是设备的问题（可能是浏览器断开），
			// 不计入可达性，也不作废连接。
			return nil, Wrap(ErrCommand, fmt.Errorf("ssh %s 操作被取消：%v", p.host, ctx.Err()))
		}
		p.invalidate()
		return nil, Wrap(ErrTransport, fmt.Errorf("ssh %s 操作超时（%s）", p.host, timeout))
	case <-ctx.Done():
		return nil, Wrap(ErrCommand, fmt.Errorf("ssh %s 操作被取消：%w", p.host, ctx.Err()))
	}
}

func (p *ubusSSHPlayer) runOut(ctx context.Context, remote string) ([]byte, error) {
	return p.runOutInput(ctx, remote, nil)
}

func (p *ubusSSHPlayer) run(ctx context.Context, remote string) error {
	_, err := p.runOut(ctx, remote)
	return err
}

// ubus 的 JSON 参数统一用单引号包裹（remote shell 会剥掉），内容里不含单引号。
func (p *ubusSSHPlayer) ubusCall(method string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return p.run(ctx, fmt.Sprintf("ubus -t %d call mediaplayer %s '%s'", p.timeout, method, raw))
}

func (p *ubusSSHPlayer) operation(action string) error {
	return p.ubusCall("player_play_operation", map[string]any{
		"action": action,
		"media":  p.media,
	})
}

func (p *ubusSSHPlayer) Play(ctx context.Context, url string, t netease.Track) error {
	return p.ubusCall("player_play_url", map[string]any{
		"url":      url,
		"type":     p.playTyp,
		"media":    p.media,
		"id":       strconv.FormatInt(t.ID, 10),
		"duration": t.Duration,
		"auth":     false,
	})
}

// PlayLive 把整组线路（live_sources JSON 数组）和频道 Key 一并下发；
// 增强壳据此本地切源、失败时再按 Key 拉最新线路。原厂壳忽略这两个额外字段，
// 只播 url（表现为仅手动选线）。
func (p *ubusSSHPlayer) PlayLive(ctx context.Context, url string, sources []string, key string, t netease.Track) error {
	srcJSON, err := json.Marshal(sources)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{
		"url":          url,
		"type":         p.playTyp,
		"media":        p.media,
		"id":           strconv.FormatInt(t.ID, 10),
		"duration":     t.Duration,
		"auth":         false,
		"live_sources": string(srcJSON),
		"live_key":     key,
	})
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if len(raw) < 6000 {
		return p.run(callCtx, fmt.Sprintf("ubus -t %d call mediaplayer player_play_url '%s'", p.timeout, raw))
	}
	remote := fmt.Sprintf(
		`f=$(mktemp) || exit 1; trap 'rm -f "$f"' EXIT INT TERM; cat > "$f" && ubus -t %d call mediaplayer player_play_url "$(cat "$f")"`,
		p.timeout)
	_, err = p.runOutInput(callCtx, remote, raw)
	return err
}

// PlayOverlay 实现 player.OverlayPlayer：TTS/通知音式覆盖层播报。
// 设备播完自动回主内容原位置（见 OverlayPlayer 注释），服务端不重发、不补发。
func (p *ubusSSHPlayer) PlayOverlay(ctx context.Context, url string, durationMs int) error {
	return p.ubusCall("player_play_url", OverlayPayload(url, durationMs))
}

// WindowStartAudioID 返回整窗下发的 startaudioid：窗口第 start 首的 audio_id。
//
// 为什么不能省：`REPLACE_ALL` 时设备会优先保留旧当前曲在新列表里的位置
// （原厂同款语义），新列表如果仍包含正在播的那首歌，设备就不重起引擎、继续播旧曲；
// 随后上报回读会把服务端队列也对齐回旧曲（表现为「换歌单后不从新列表开头播」）。
// 显式指定起始曲就能让设备从窗口第一首开始。start 越界或列表为空时回退到第 0 首。
func WindowStartAudioID(items []WindowTrack, start int) string {
	if len(items) == 0 {
		return ""
	}
	if start < 0 || start >= len(items) {
		start = 0
	}
	return strconv.FormatInt(items[start].SongID, 10)
}

// PlayWindow 推整窗，走 AIVS payload 分支（`docs/MEDIA-ARCH.md` §7.1.2）。
//
// 为什么不是 musics[]：那个分支的 `global_id` 只有 int32 宽，网易云新歌 id 会被钳成
// 2147483647，多首撞车后队列就跟不住；而 payload 的 `audio_id` 是字符串，64 位无压力，
// 还能顺带上报 `cp`，回读到的 `track_list` 也是真实 id。
//
// 窗口是**旋转过**的（当前曲排第一），仍要显式带 `startaudioid`——见 WindowStartAudioID。
func (p *ubusSSHPlayer) PlayWindow(ctx context.Context, items []WindowTrack, start int) error {
	raw, err := json.Marshal(map[string]any{
		"music":        WindowPayload(items),
		"media":        p.media,
		"startaudioid": WindowStartAudioID(items, start),
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// 小窗口直接走命令行；大窗口（50 首约 10KB）会被设备 sshd 断连。
	// 阈值取 6KB，给命令前缀和转义留余量。
	if len(raw) < 6000 {
		return p.run(ctx, fmt.Sprintf("ubus -t %d call mediaplayer player_play_music '%s'", p.timeout, raw))
	}
	remote := fmt.Sprintf(
		`f=$(mktemp) || exit 1; trap 'rm -f "$f"' EXIT INT TERM; cat > "$f" && ubus -t %d call mediaplayer player_play_music "$(cat "$f")"`,
		p.timeout)
	_, err = p.runOutInput(ctx, remote, raw)
	return err
}

// SetLoop 让设备循环当前这一窗（type=1）。必须每次推窗后重设：
// payload 列表默认播完即停，不设的话 queue.LoopNone/queue.LoopList 的语义都会变。
func (p *ubusSSHPlayer) SetLoop(ctx context.Context) error {
	return p.run(ctx, fmt.Sprintf(
		"ubus -t %d call mediaplayer player_set_loop '{\"type\":1,\"media\":\"%s\"}'",
		p.timeout, p.media))
}

// AppendWindow 增量追加曲目到设备窗口末尾（play_behavior: APPEND）。
// 仅定制 mediaplayer 壳生效；原厂播放器收到 APPEND 会跳转打断。
func (p *ubusSSHPlayer) AppendWindow(ctx context.Context, items []WindowTrack) error {
	return p.pushDelta(ctx, items, "APPEND")
}

// InsertFrontWindow 插入曲目到当前曲之后（play_behavior: INSERT_FRONT，添加到下一首播放）。
func (p *ubusSSHPlayer) InsertFrontWindow(ctx context.Context, items []WindowTrack) error {
	return p.pushDelta(ctx, items, "INSERT_FRONT")
}

func (p *ubusSSHPlayer) pushDelta(ctx context.Context, items []WindowTrack, behavior string) error {
	if len(items) == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]any{
		"music": WindowPayloadWithBehavior(items, behavior),
		"media": p.media,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if len(raw) < 6000 {
		return p.run(ctx, fmt.Sprintf("ubus -t %d call mediaplayer player_play_music '%s'", p.timeout, raw))
	}
	remote := fmt.Sprintf(
		`f=$(mktemp) || exit 1; trap 'rm -f "$f"' EXIT INT TERM; cat > "$f" && ubus -t %d call mediaplayer player_play_music "$(cat "$f")"`,
		p.timeout)
	_, err = p.runOutInput(ctx, remote, raw)
	return err
}

func (p *ubusSSHPlayer) Pause(ctx context.Context) error  { return p.operation("pause") }
func (p *ubusSSHPlayer) Resume(ctx context.Context) error { return p.operation("play") }
func (p *ubusSSHPlayer) Next(ctx context.Context) error   { return p.operation("next") }
func (p *ubusSSHPlayer) Prev(ctx context.Context) error   { return p.operation("prev") }
func (p *ubusSSHPlayer) Stop(ctx context.Context) error   { return p.operation("stop") }

// ubusCallChecked 和 ubusCall 一样，但会检查回复体里的 code（0 = 成功）。
//
// 有些方法（比如 player_set_positon）在设备正在切歌时会返回 code 126，
// 而 ssh 本身是成功的——不检查就会误以为拖进度成功。
func (p *ubusSSHPlayer) ubusCallChecked(ctx context.Context, method string, payload map[string]any) error {
	out, err := p.runOut(ctx, fmt.Sprintf("ubus -t %d call mediaplayer %s '%s'", p.timeout, method, mustJSON(payload)))
	if err != nil {
		return err
	}
	i := strings.IndexByte(string(out), '{')
	if i < 0 {
		return nil
	}
	var r struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(out[i:], &r); err == nil && r.Code != 0 {
		return Wrap(ErrCommand, fmt.Errorf("ubus %s code=%d", method, r.Code))
	}
	return nil
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// Seek 拖进度：player_set_positon，position 单位毫秒（实机验证：60000 → 61.9s）。
func (p *ubusSSHPlayer) Seek(ctx context.Context, positionMs int) error {
	return p.ubusCallChecked(ctx, "player_set_positon", map[string]any{
		"position": positionMs,
		"media":    p.media,
	})
}

// Volume 走 mphelper：libmico-common 里就是这么调的，比直接 player_set_volume 少踩参数坑。
func (p *ubusSSHPlayer) Volume(ctx context.Context, value int) error {
	return p.run(ctx, fmt.Sprintf("/usr/bin/mphelper volume_set %d", value))
}

// Status 问设备“现在播到哪了”。这是把服务端估算换成设备真相的唯一入口，
// 也是发现“用户在机身按了下一首”的唯一手段（纯 pull，设备零改动）。
func (p *ubusSSHPlayer) Status(ctx context.Context) (DeviceStatus, error) {
	out, err := p.runOut(ctx, fmt.Sprintf("ubus -t %d call mediaplayer player_get_play_status", p.timeout))
	if err != nil {
		return DeviceStatus{}, err
	}
	return ParseStatus(out)
}

// extractJSON 从可能夹着 banner / 提示符的输出里截出 JSON 对象。
func extractJSON(raw []byte) ([]byte, error) {
	i := bytes.IndexByte(raw, '{')
	j := bytes.LastIndexByte(raw, '}')
	if i < 0 || j <= i {
		return nil, fmt.Errorf("输出里没有 JSON：%s", util.Snippet(raw))
	}
	return raw[i : j+1], nil
}

func asInt64(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int64:
		return t
	case int:
		return int64(t)
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n
		}
	case string:
		var n int64
		fmt.Sscanf(t, "%d", &n)
		return n
	}
	return 0
}

// parseBoolish 兼容设备侧 capability 位的三种常见形态：true / 1 / "1"。
func parseBoolish(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	case json.Number:
		n, err := t.Int64()
		return err == nil && n != 0
	case string:
		return t == "true" || t == "1"
	}
	return false
}

// ParseStatus 兼容两种回复：{"code":0,"info":"{…}"}（实机形态，mphelper 已验证）
// 和直接平铺的那种（万一固件换了）。
//
// 实机踩到的坑：`ssh root@… "ubus call …"` 的 stdout 前面带着**登录 banner**
// （ROM Type / Ver 那一坨），直接 Unmarshal 必失败。所以先截取第一个 `{` 到最后一个 `}`。
//
// 解析失败一律归到 ErrNoData：能拿到输出说明链路是通的，只是没有可用的状态数据
// （设备刚重启/mediaplayer 还没就绪）。把它算成"离线"会误伤正常待机的设备。
func ParseStatus(raw []byte) (DeviceStatus, error) {
	body, err := extractJSON(raw)
	if err != nil {
		return DeviceStatus{}, Wrap(ErrNoData, err)
	}
	var top map[string]any
	if err := json.Unmarshal(body, &top); err != nil {
		return DeviceStatus{}, Wrap(ErrNoData, fmt.Errorf("状态不是合法 JSON：%w: %s", err, util.Snippet(body)))
	}
	m := top
	if info, ok := top["info"]; ok {
		switch v := info.(type) {
		case string:
			var inner map[string]any
			if err := json.Unmarshal([]byte(v), &inner); err == nil {
				m = inner
			}
		case map[string]any:
			m = v
		}
	}
	st := DeviceStatus{
		Status:           util.AsInt(m["status"]),
		Volume:           util.AsInt(m["volume"]),
		LoopType:         util.AsInt(m["loop_type"]),
		MediaType:        util.AsInt(m["media_type"]),
		AudioID:          util.AsString(m["audio_id"]),
		GlobalID:         asInt64(m["global_id"]),
		Position:         util.AsInt(m["position"]),
		Duration:         util.AsInt(m["duration"]),
		Source:           util.AsString(m["source"]),
		AudioType:        util.AsString(m["audio_type"]),
		Overlay:          parseBoolish(m["overlay"]),
		Loadmore:         util.AsString(m["loadmore"]),
		Raw:              m,
		LiveState:        util.AsString(m["live_state"]),
		LiveLine:         util.AsInt(m["live_line"]),
		LiveLines:        util.AsInt(m["live_lines"]),
		LiveLineSwitches: util.AsInt(m["live_line_switches"]),
		LiveTriedMask:    util.AsInt(m["live_tried_mask"]),
	}
	if v, ok := m["window_pull"]; ok {
		st.WindowPullSet = true
		st.WindowPull = parseBoolish(v)
	}
	// 实机把 audio_id/position/duration/global_id 收在 play_song_detail 子对象里
	if d, ok := m["play_song_detail"].(map[string]any); ok {
		st.AudioID = util.AsString(d["audio_id"])
		st.GlobalID = asInt64(d["global_id"])
		st.Position = util.AsInt(d["position"])
		st.Duration = util.AsInt(d["duration"])
		if v, ok := d["window_pull"]; ok {
			st.WindowPullSet = true
			st.WindowPull = parseBoolish(v)
		}
		if s, ok := d["source"]; ok && st.Source == "" {
			st.Source = util.AsString(s)
		}
		if t, ok := d["audio_type"]; ok && st.AudioType == "" {
			st.AudioType = util.AsString(t)
		}
		if o, ok := d["overlay"]; ok && !st.Overlay {
			st.Overlay = parseBoolish(o)
		}
		if l, ok := d["loadmore"]; ok && st.Loadmore == "" {
			st.Loadmore = util.AsString(l)
		}
	}
	if _, ok := m["status"]; !ok {
		// 空回复（没在播）时设备可能只给 code
		if _, has := m["code"]; has && len(m) == 1 {
			return st, nil
		}
	}
	return st, nil
}
