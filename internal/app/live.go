package app

// 电视直播接入：功能面的第二内容源。
//
// 设计要点（方案已与用户确认）：
//   - Session.live 非空 = 这台音箱当前归直播管。这是**中心播放状态管理**的最小形态：
//     一个 Session 同一时刻只属于一个来源，新来源直接覆盖旧来源，
//     不维护「每模块各自暂停/恢复」的并行状态（用户明确要求简单稳定）；
//   - 接管 = 清除：起播直播 → player.Stop + 队列清空 + 心动停止。正在累计的
//     scrobble 笔由调度器下个 tick（v.Current==nil → finish）自然结算，
//     不会把直播时长记进网易云；
//   - 播放走 player.Play 单 URL 下发（player_play_url）。设备直连双栈源站
//     （2026-12-03 实测 bedroom/cloud 可播可停）；若以后源站回到 IPv6-only
//     或设备不认证书，再在服务端加 HLS 中继，接口形状不变；
//   - 起播确认不复用音乐的 startack 登记表（那条链路补发的是 startCurrent，
//     直播下队列是空的），改用 liveSync：能报 audio_id 的通道按 synthID 对账，
//     云端这类只给 status 的通道退化为「信 status」——能力边界与 startack.go
//     的 devProgressSeen 哲学一致：看不见 ≠ 没在播。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/live"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// liveRef 是一台音箱当前的直播运行态。nil = 不在直播模式。
//
// 自动换线的判据完全在增强壳（设备侧）：壳持有本频道的整组线路，根据真实播放
// 结果决定切源，失败时再向 /api/device/live-sources 拉一次最新线路；服务端只
// 镜像壳上报的 live_state / 当前线路 / 换线次数 / 已试线路，不再探测源站。
// 原厂壳没有这套协议（reported=false），只能手动选线，服务端不做自动动作。
type liveRef struct {
	ch        *live.Channel
	line      int
	url       string
	synthID   int64
	track     netease.Track // 下发用的合成曲目（暂停后恢复时原样重发）
	startedAt time.Time

	// 设备对账结果（liveSync 维护）
	playing    bool
	sawPlaying bool
	reported   bool // 设备壳上报了 live_state（增强壳多源协议）

	state        string // playing|switching|backoff|paused|stopped
	fault        bool
	faultReason  string // source_failed|all_lines_failed|halted|""
	lineSwitches int    // 本场直播自动换线累计次数（跨 ResumeLive 保留）
	devSwitches  int    // 设备本次壳会话上报的 switches 基线（算增量用）
	lastSwitchAt int64
	linesTried   []int
	lastSyncAt   time.Time
}

// liveSwitchSettle 是直播换线/重播前「停旧管线 → 再下发」之间的等待。
// 设备侧换 URL 时旧管线若还占着 ALSA，新管线会 open 失败（ENOMEM）并卡死；
// 0.4 秒足够 ubus 的停播指令落地并释放音频子流，对观感只是短暂静音。
const liveSwitchSettle = 400 * time.Millisecond

// liveTriedFromMask 把设备上报的尝试位图转成下标列表（给 UI tooltip 用）。
func liveTriedFromMask(mask, count int) []int {
	out := make([]int, 0, count)
	for i := 0; i < count && i < 31; i++ {
		if mask&(1<<i) != 0 {
			out = append(out, i)
		}
	}
	return out
}

func (s *Session) isLive() bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	return s.live != nil
}

// exitLive 清掉直播标记（设备侧动作由调用方负责：要么已被音乐下发顶掉，要么已 Stop）。
func (s *Session) exitLive(reason string) {
	s.liveMu.Lock()
	had := s.live != nil
	s.live = nil
	s.liveMu.Unlock()
	if had {
		log.Printf("[%s] 📺 退出直播（%s）", s.speaker.Name, reason)
	}
}

// StartLive 接管这台音箱并开始播 ch 的第 line 条线路。
func (s *Session) StartLive(ctx context.Context, ch *live.Channel, line int) error {
	if ch == nil {
		return fmt.Errorf("频道不存在")
	}
	if len(ch.Lines) == 0 {
		return fmt.Errorf("频道 %q 没有可用线路", ch.Name)
	}
	if line < 0 || line >= len(ch.Lines) {
		return fmt.Errorf("线路 %d 不存在（共 %d 条）", line+1, len(ch.Lines))
	}
	url := ch.Lines[line].URL
	// relay 模式：整组线路全部下发确定性中继 locator（owner = 频道 Key + 线路
	// 下标，换线互不顶掉），不放任何源站直连 URL——中继的意义就是不暴露源站、
	// 不依赖设备直连能力；设备换线前来取流时服务端才惰性起对应线路的转码
	//（壳有 15s 无进展容忍，等一路转码就绪绰绰有余）。locator 解析失败
	//（线路越界等）是配置错误，直接报错给调用方，不静默退回直连。
	relayOn := s.app.cfg.Live.LiveRelay() && s.app.relayP != nil
	if relayOn {
		rl, err := s.app.relayLive(ch, line)
		if err != nil {
			return err
		}
		url = rl
	}

	// —— 接管：清除音乐播放态（不做暂停保位那类跨模块状态维护）——
	s.exitDLNA("电视直播")
	s.StopHotmode("已切换到电视直播")
	s.clearPendingEdit()
	s.clearStartWait() // 音乐那条起播登记作废，别在直播里触发补发
	// 覆盖层闸门解除：设备侧直播起播同样 overlay_cancel（h_play_url 直播分支），
	// 两边保持一致。
	s.clearOverlay("切换到电视直播")
	if v := s.q.View(0); v.Current != nil && v.Playing {
		if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
			log.Printf("[%s] 切直播时停音乐失败（继续下发直播）：%v", s.speaker.Name, err)
		}
	}
	s.q.Reset()

	// 已经在放直播（换线 / 同频道重播）时，先停掉旧管线再下发新 URL。
	// 设备侧实测（LX05，2026-12-04）：旧管线还占着 ALSA 时直接换 URL，新的
	// ALSA open 会失败（alsa.c "ALSA device can not be opened, NOMEM"），
	// 之后播放器卡在 status=1 但不出声，只能等下一次全新 Play 才恢复。
	// 先 Stop 能把旧管线/音频子流释放掉；代价是换线时多约 0.4 秒静音。
	if s.isLive() {
		if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
			log.Printf("[%s] 换直播前停旧管线失败（继续尝试下发）：%v", s.speaker.Name, err)
		}
		select {
		case <-time.After(liveSwitchSettle):
		case <-ctx.Done():
			return fmt.Errorf("等待旧播放管线释放被取消：%w", ctx.Err())
		}
	}

	t := netease.Track{
		ID:       ch.SynthID(),
		Name:     ch.Name,
		Artists:  ch.Group,
		Album:    ch.Sub,
		Cover:    ch.Logo(),
		Duration: 0, // 直播没有「总时长」
	}
	sources := make([]string, 0, len(ch.Lines))
	for i := range ch.Lines {
		if relayOn {
			// 中继模式：整组线路都是确定性 locator。设备切到备用线路时先来
			// 取流，服务端那一刻才按最新订阅快照现解析源站 URL、惰性起转码。
			rl, err := s.app.relayLive(ch, i)
			if err != nil {
				return err
			}
			sources = append(sources, rl)
			continue
		}
		sources = append(sources, ch.Lines[i].URL)
	}
	if err := s.dev(func() error { return s.livePlay(ctx, url, sources, ch.Key, t) }); err != nil {
		return fmt.Errorf("下发直播失败：%w", err)
	}

	s.liveMu.Lock()
	s.live = &liveRef{
		ch: ch, line: line, url: url, synthID: t.ID, track: t,
		startedAt: time.Now(), playing: true, sawPlaying: false,
		state: "playing",
	}
	s.liveMu.Unlock()
	// 不走 expectStart：startack 的补发路径是 startCurrent（音乐语义），直播必须另走 liveSync
	log.Printf("[%s] 📺 直播开播：%s（%s / %s，线路 %d/%d）", s.speaker.Name, ch.Name, ch.Sub, ch.Group, line+1, len(ch.Lines))
	s.probeSoon("起播直播")
	return nil
}

// livePlay 优先走多线路接口（增强壳会本地切源）；原厂/旧壳退回单 URL。
func (s *Session) livePlay(ctx context.Context, url string, sources []string, key string, t netease.Track) error {
	if lp, ok := s.player.(player.LiveSourcesPlayer); ok {
		return lp.PlayLive(ctx, url, sources, key, t)
	}
	return s.player.Play(ctx, url, t)
}

// StopLive 停止直播并释放设备。返回 true 表示确实从直播态切出来（调用方据此
// 知道刚才在放直播）。音乐不会自动恢复——一切由用户显式操作。
func (s *Session) StopLive(ctx context.Context) bool {
	s.liveMu.Lock()
	was := s.live != nil
	s.liveMu.Unlock()
	if !was {
		return false
	}
	if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
		log.Printf("[%s] 停直播时 Stop 失败：%v", s.speaker.Name, err)
	}
	s.exitLive("用户停止")
	s.clearStartWait()
	s.probeSoon("停止直播")
	return true
}

// PauseLive 暂停直播画面。恢复时**不续播旧位置**，而是重新下发播放地址让设备
// 回到直播最新进度（无界媒体没有"暂停点"这回事，见 ResumeLive）。
func (s *Session) PauseLive(ctx context.Context) error {
	s.liveMu.Lock()
	ref := s.live
	s.liveMu.Unlock()
	if ref == nil {
		return fmt.Errorf("当前不在直播")
	}
	if err := s.dev(func() error { return s.player.Pause(ctx) }); err != nil {
		return err
	}
	s.liveMu.Lock()
	if s.live == ref {
		ref.playing = false
		ref.state = "paused"
		ref.fault = true
		ref.faultReason = "halted"
	}
	s.liveMu.Unlock()
	s.probeSoon("暂停直播")
	return nil
}

// ResumeLive 从最新内容恢复直播：重新下发播放地址让设备回到直播最新进度
// （无界媒体没有"暂停点"这回事），而不是 player.Resume —— 后者可能从暂停时的
// 缓冲位置继续，看起来"落后于直播"。
//
// 地址不下发源站原始 URL（签名线路带 client_ip 与时间戳，长时间暂停后多半已
// 失效），而是与 StartLive 同一套：中继模式发确定性 locator（设备取流时服务端
// 才按最新订阅快照现解析源站 URL）；直连模式回查 Key 拿当前线路的最新地址，
// 回查不到（订阅刚刷新、频道改名换 Key）才退回旧快照地址并记日志。
func (s *Session) ResumeLive(ctx context.Context) error {
	s.liveMu.Lock()
	ref := s.live
	var key string
	var line int
	var fallback string
	var t netease.Track
	if ref != nil {
		key, line, fallback, t = ref.ch.Key, ref.line, ref.url, ref.track
	}
	s.liveMu.Unlock()
	if ref == nil {
		return fmt.Errorf("当前不在直播")
	}
	url := fallback
	sources := []string{fallback}
	ch, ok := s.app.liveChannelByKey(key)
	if ok && len(ch.Lines) > 0 {
		if line < 0 || line >= len(ch.Lines) {
			line = 0
		}
		if s.app.cfg.Live.LiveRelay() && s.app.relayP != nil {
			url, _ = s.app.relayLive(ch, line)
			sources = sources[:0]
			for i := range ch.Lines {
				rl, err := s.app.relayLive(ch, i)
				if err != nil {
					return err
				}
				sources = append(sources, rl)
			}
		} else {
			url = ch.Lines[line].URL
			sources = sources[:0]
			for _, l := range ch.Lines {
				sources = append(sources, l.URL)
			}
		}
	} else {
		log.Printf("[%s] ⚠️ 恢复直播回查频道失败，退回旧地址（可能已过期）", s.speaker.Name)
	}
	s.liveMu.Lock()
	key = ref.ch.Key
	s.liveMu.Unlock()
	if err := s.dev(func() error { return s.livePlay(ctx, url, sources, key, t) }); err != nil {
		return err
	}
	s.liveMu.Lock()
	if s.live == ref {
		ref.playing = true
		ref.url = url
		ref.line = line
		if ok {
			ref.ch = ch
		}
		ref.state = "playing"
		ref.fault = false
		ref.faultReason = ""
		ref.linesTried = nil
		ref.reported = false // 新壳会话会重新上报；原厂壳保持旧路径
		ref.devSwitches = 0
		ref.lastSyncAt = time.Now()
	}
	s.liveMu.Unlock()
	s.probeSoon("恢复直播")
	return nil
}

// liveSync 是直播模式的「设备真值对账」，由调度器在拿到新一帧设备状态时调用。
//
// 增强壳会上报 live_state / live_line / live_lines / live_line_switches /
// live_tried_mask：设备侧自己判活切源，服务端只镜像这些事实给 UI / HA。
// 原厂/旧壳不报 live_state，只能沿用旧事实（是否在播），不做自动动作。
func (s *Session) liveSync(st player.DeviceStatus) {
	now := time.Now()
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	ref := s.live
	if ref == nil {
		return
	}
	ref.lastSyncAt = now
	ref.playing = st.Playing()
	if st.LiveState != "" && st.LiveState == "playing" && st.Status == 3 {
		ref.playing = true // 增强壳过渡态（起播/换线缓冲）也算在播，避免 UI 闪暂停
	}
	if ref.playing {
		ref.sawPlaying = true
	}
	if st.LiveState == "" {
		// 原厂/旧壳：没有显式 stop_reason，用「曾播过又停」保守标记 halted
		if ref.sawPlaying && !ref.playing {
			ref.state = "stopped"
			ref.fault = true
			ref.faultReason = "halted"
		} else if ref.state == "" {
			ref.state = "playing"
		}
		return
	}

	ref.reported = true
	prevState := ref.state
	ref.state = st.LiveState
	if st.LiveLines > 0 && len(ref.ch.Lines) > 0 {
		if st.LiveLineSwitches > ref.devSwitches {
			ref.lineSwitches += st.LiveLineSwitches - ref.devSwitches
			ref.lastSwitchAt = now.Unix()
		}
		ref.devSwitches = st.LiveLineSwitches
		maxLines := st.LiveLines
		if maxLines > len(ref.ch.Lines) {
			maxLines = len(ref.ch.Lines)
		}
		if st.LiveLine >= 0 && st.LiveLine < maxLines && st.LiveLine != ref.line {
			log.Printf("[%s] 📺 设备自动换线：%s 第 %d/%d 条 → 第 %d 条",
				s.speaker.Name, ref.ch.Name, ref.line+1, len(ref.ch.Lines), st.LiveLine+1)
			ref.line = st.LiveLine
		}
		ref.linesTried = liveTriedFromMask(st.LiveTriedMask, maxLines)
	}
	if ch, ok := s.app.liveChannelByKey(ref.ch.Key); ok && ref.line >= 0 && ref.line < len(ch.Lines) {
		ref.url = ch.Lines[ref.line].URL
	}
	switch ref.state {
	case "playing":
		ref.fault = false
		ref.faultReason = ""
	case "switching":
		ref.fault = true
		ref.faultReason = "source_failed"
	case "backoff":
		ref.fault = true
		ref.faultReason = "all_lines_failed"
	case "paused":
		ref.fault = true
		ref.faultReason = "halted"
	case "stopped":
		ref.fault = true
		ref.faultReason = "halted"
		if prevState != "stopped" {
			log.Printf("[%s] 📺 直播自动动作停止：设备上报已停止（用户主动停止）", s.speaker.Name)
		}
	}
}

// liveChannelByKey 用频道 Key 从**当前**订阅快照回查 Channel。
// 换线/探测/恢复一律经它取 URL：快照里存的线路地址会过期（签名带 client_ip
// 与时间戳），只有订阅刷新时的最新地址才是可信的。
func (a *App) liveChannelByKey(key string) (*live.Channel, bool) {
	if a.liveSvc == nil {
		return nil, false
	}
	return a.liveSvc.Snapshot().Channel(key)
}

// livePayload 给 /api/state 与 SSE 用。第二返回值 false = 不在直播。
func (s *Session) livePayload() (map[string]any, bool) {
	display := s.app.liveDisplayMode()
	s.liveMu.Lock()
	ref := s.live
	var out map[string]any
	if ref != nil {
		tried := make([]int, 0, len(ref.linesTried))
		tried = append(tried, ref.linesTried...)
		out = map[string]any{
			"key":            ref.ch.Key,
			"name":           ref.ch.Name,
			"group":          ref.ch.Group,
			"sub":            ref.ch.Sub,
			"logo":           ref.ch.Logo(),
			"line":           ref.line,
			"lines":          len(ref.ch.Lines),
			"started_at":     ref.startedAt.Unix(),
			"playing":        ref.playing,
			"fault":          ref.fault,
			"fault_reason":   ref.faultReason,
			"line_switches":  ref.lineSwitches,
			"last_switch_at": ref.lastSwitchAt,
			"state":          ref.state,
			"lines_tried":    tried,
			"display":        display,
		}
	}
	ch := (*live.Channel)(nil)
	if ref != nil {
		ch = ref.ch
	}
	s.liveMu.Unlock()
	if ch == nil {
		return nil, false
	}
	var prog map[string]any
	if pv := s.app.liveProgramView(ch); pv != nil {
		prog = pv
		out["program"] = pv
	}
	// 播放器要的三行元数据由服务端派生（口径见 config.LiveConfig.Display）：
	// WebUI 与 HA 集成吃同一份，避免两边各写一套后跑偏。
	out["media"] = liveMediaView(ch, prog, display)
	// 换台按钮据此启停（分组内只有一个频道时没有"下一个"）。
	if idx, total := s.app.liveGroupPos(ch); total > 0 {
		out["group_index"] = idx
		out["group_total"] = total
	}
	// 设备不可达时不能宣称"正在播"：live 块必须与顶层 unreachable 自洽，否则
	// 只读 live 块的消费者会看到 mode=live + playing=true 的矛盾快照（HA/WebUI
	// 在顶层兜底了，但 payload 自身也要一致）。与 freezeView 对队列的处理同构：
	// playing 归 false，"未知"交给顶层 unreachable 表达。
	if s.unreachable.Load() {
		out["playing"] = false
	}
	return out, true
}

// liveDisplayMode 取直播信息展示口径（原子快照，改配置即生效）。
func (a *App) liveDisplayMode() string {
	if k := a.liveKnobs.Load(); k != nil && k.display != "" {
		return k.display
	}
	return config.LiveDisplayChannel
}

// liveMediaView 把频道与当前节目映射成播放器的三行元数据。
// program 口径下没有节目单就回退到频道口径——宁可显示频道，也不要空标题。
func liveMediaView(ch *live.Channel, prog map[string]any, display string) map[string]any {
	title, artist, album := ch.Name, ch.Group, ch.Sub
	if display == config.LiveDisplayProgram {
		if now, ok := prog["now"].(map[string]any); ok {
			if t, _ := now["title"].(string); t != "" {
				title, artist, album = t, ch.Name, ch.Group
			}
		}
	}
	return map[string]any{"title": title, "artist": artist, "album": album}
}

// liveGroupPos 返回频道在其分组里的下标与分组总频道数。
func (a *App) liveGroupPos(ch *live.Channel) (idx, total int) {
	if ch == nil || a.liveSvc == nil {
		return 0, 0
	}
	pl := a.liveSvc.Snapshot()
	if pl == nil {
		return 0, 0
	}
	for _, g := range pl.Groups {
		for i, c := range g.Channels {
			if c.Key == ch.Key {
				return i, len(g.Channels)
			}
		}
	}
	return 0, 0
}

// LiveStep 在当前频道所属分组内换台：delta=+1 下一个、-1 上一个（环形）。
// 组内只有一个频道时什么也不做（返回 nil，调用方当成成功的空操作）。
// 频道已不在快照里（订阅刷新/频道改名）时不猜，报错让用户重新起播。
func (s *Session) LiveStep(ctx context.Context, delta int) error {
	s.liveMu.Lock()
	ref := s.live
	var key string
	if ref != nil {
		key = ref.ch.Key
	}
	s.liveMu.Unlock()
	if ref == nil {
		return fmt.Errorf("当前不在直播")
	}
	if s.app.liveSvc == nil {
		return fmt.Errorf("直播订阅尚未就绪")
	}
	pl := s.app.liveSvc.Snapshot()
	if pl == nil {
		return fmt.Errorf("直播订阅尚未就绪")
	}
	var group *live.Group
	for _, g := range pl.Groups {
		for _, c := range g.Channels {
			if c.Key == key {
				group = g
				break
			}
		}
		if group != nil {
			break
		}
	}
	if group == nil {
		return fmt.Errorf("当前频道已不在订阅快照里（订阅刷新或频道改名），请重新起播")
	}
	n := len(group.Channels)
	if n <= 1 || delta == 0 {
		return nil
	}
	cur := 0
	for i, c := range group.Channels {
		if c.Key == key {
			cur = i
			break
		}
	}
	next := ((cur+delta)%n + n) % n
	ch := group.Channels[next]
	log.Printf("[%s] 📺 直播换台：%s → %s（%s / %s，分组内 %d/%d）",
		s.speaker.Name, group.Channels[cur].Name, ch.Name, ch.Sub, ch.Group, next+1, n)
	return s.StartLive(ctx, ch, 0)
}

// ---------- HTTP ----------

func (a *App) registerLive(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/live/channels", a.hLiveChannels)
	mux.HandleFunc("POST /api/live/play", a.hLivePlay)
	mux.HandleFunc("POST /api/live/stop", a.hLiveStop)
	mux.HandleFunc("POST /api/live/line", a.hLiveLine)
	mux.HandleFunc("POST /api/live/refresh", a.hLiveRefresh)
	mux.HandleFunc("GET /api/live/epg", a.hLiveEpg)
	mux.HandleFunc("GET /api/device/live-sources", a.hDeviceLiveSources)
}

// relayLive 返回频道的第 line 条线路的中继 locator（确定性）。
//
// locator 不再绑定某一路具体转码：owner = 频道 Key + "#" + 线路下标，路径固定为
// /sr/<owner 编码>/index.m3u8。设备每次来取流时由 relayServe 按当前订阅快照
// 现解析该线路的源站 URL、惰性起转码——订阅刷新/签名轮换后旧 locator 依然有效，
// 设备缓存里存的 locator 永远是最新入口（2026-12-27 直播事故的修法）。
// 返回的 error 只表示线路下标越界。
func (a *App) relayLive(ch *live.Channel, line int) (string, error) {
	if line < 0 || line >= len(ch.Lines) {
		return "", fmt.Errorf("线路 %d 不存在", line+1)
	}
	return a.relayLocatorOf(liveRelayOwner(ch.Key, line)), nil
}

// relayLocatorOf 拼 owner 的确定性中继 locator（/sr/ 前缀，base = public_base）。
func (a *App) relayLocatorOf(owner string) string {
	return strings.TrimRight(a.cfg.PublicBase, "/") + "/sr/" + url.PathEscape(owner) + "/index.m3u8"
}

// relayOwnerFromPath 校验 /sr/<id>/… 还原出的 owner。
// ServeMux 的 PathValue 已按段解码（locator 里的 %23 → "#"），这里只做形状
// 校验：非空、不是路径点、不含路径分隔符。
func relayOwnerFromPath(id string) (string, bool) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return "", false
	}
	return id, true
}

// liveRelayOwner 是直播线路在中继管线里的 owner 标识。
func liveRelayOwner(key string, line int) string { return key + "#" + strconv.Itoa(line) }

// hDeviceLiveSources 是增强壳在触发自动换线时拉取最新线路列表的端点。
// 鉴权走 gate 的 Bearer（壳复用 report_token；不接受 ?token= 老固件兼容路径）。
// 返回当前订阅快照里该频道的最新线路地址（订阅刷新/签名轮换后设备也能拿到新地址）。
func (a *App) hDeviceLiveSources(w http.ResponseWriter, r *http.Request) {
	s, err := a.pickSession(r, "")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	key := r.URL.Query().Get("key")
	if key == "" {
		writeErr(w, 400, fmt.Errorf("需要 key（频道标识）"))
		return
	}
	s.liveMu.Lock()
	activeKey := ""
	if s.live != nil {
		activeKey = s.live.ch.Key
	}
	s.liveMu.Unlock()
	if activeKey == "" || activeKey != key {
		writeErr(w, 409, fmt.Errorf("当前没有开播这个频道"))
		return
	}
	ch, ok := a.liveChannelByKey(key)
	if !ok {
		writeErr(w, 404, fmt.Errorf("找不到该频道（订阅可能刚刷新过）"))
		return
	}
	relayOn := a.cfg.Live.LiveRelay() && a.relayP != nil
	lines := make([]string, 0, len(ch.Lines))
	for i := range ch.Lines {
		if relayOn {
			// locator 是确定性的（只可能因线路越界失败，那属于配置错误，
			// 直接 500 让壳走缓存重试），不再是「起流转码失败退直连」。
			rl, err := a.relayLive(ch, i)
			if err != nil {
				writeErr(w, 500, err)
				return
			}
			lines = append(lines, rl)
			continue
		}
		lines = append(lines, ch.Lines[i].URL)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "key": key, "lines": lines})
}

// liveNotReady 是「没配置订阅 / 还没拉取成功」的统一应答。
func (a *App) liveNotReady(w http.ResponseWriter) bool {
	if a.liveSvc == nil {
		writeErr(w, 409, fmt.Errorf("还没有配置电视直播订阅。请在「设置 → 电视直播」中添加"))
		return true
	}
	if a.liveSvc.Snapshot() == nil {
		msg := a.liveSvc.Status().Err
		if msg == "" {
			msg = "订阅还在拉取中，请稍后刷新"
		}
		writeErr(w, 503, fmt.Errorf("电视直播订阅拉取失败：%s", msg))
		return true
	}
	return false
}

func programJSON(p *live.Program) map[string]any {
	if p == nil {
		return nil
	}
	return map[string]any{
		"title":    p.Title,
		"start_ms": p.Start.UnixMilli(),
		"stop_ms":  p.Stop.UnixMilli(),
	}
}

// liveProgramView 是频道的 now/next 节目（无 EPG 时返回 nil，前端隐藏节目进度）。
func (a *App) liveProgramView(ch *live.Channel) map[string]any {
	if a.liveSvc == nil {
		return nil
	}
	now, next, ok := a.liveSvc.NowNext(ch, time.Now())
	if !ok {
		return nil
	}
	out := map[string]any{}
	if now != nil {
		out["now"] = programJSON(now)
	}
	if next != nil {
		out["next"] = programJSON(next)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// hLiveChannels 返回分组 → 频道（含线路数、台标、now/next 节目）+ 当前在播。
func (a *App) hLiveChannels(w http.ResponseWriter, r *http.Request) {
	s, err := a.pickSession(r, "")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if a.liveSvc == nil {
		writeJSON(w, 200, map[string]any{"ok": true, "groups": []any{},
			"meta": map[string]any{"loaded": false, "err": "还没有配置电视直播订阅"}})
		return
	}
	pl := a.liveSvc.Snapshot()
	st := a.liveSvc.Status()
	if pl == nil {
		// 服务刚起来、首次刷新还在路上：返回空列表 + 原因，让前端按「未就绪」展示，
		// 而不是 503（首屏会闪一个错误 toast）。
		if st.Err == "" {
			st.Err = "订阅还在拉取中，请稍后刷新"
		}
		writeJSON(w, 200, map[string]any{"ok": true, "groups": []any{}, "meta": st})
		return
	}
	groups := make([]map[string]any, 0, len(pl.Groups))
	for _, g := range pl.Groups {
		chans := make([]map[string]any, 0, len(g.Channels))
		for _, c := range g.Channels {
			item := map[string]any{
				"key":   c.Key,
				"name":  c.Name,
				"group": c.Group,
				"sub":   c.Sub,
				"logo":  c.Logo(),
				"lines": len(c.Lines),
			}
			if prog := a.liveProgramView(c); prog != nil {
				item["program"] = prog
			}
			chans = append(chans, item)
		}
		groups = append(groups, map[string]any{"name": g.Name, "channels": chans})
	}
	resp := map[string]any{"ok": true, "groups": groups, "meta": st}
	if lv, ok := s.livePayload(); ok {
		resp["playing"] = lv
	}
	writeJSON(w, 200, resp)
}

type livePlayReq struct {
	Speaker string `json:"speaker"`
	Key     string `json:"key"`
	Line    *int   `json:"line"` // 缺省 = 沿用当前线路（换线时）/ 第一条（起播时）
}

func decodeLiveReq(r *http.Request) (livePlayReq, error) {
	var req livePlayReq
	if r.Body != nil {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return req, fmt.Errorf("请求体不是合法 JSON：%w", err)
			}
		}
	}
	if v := r.URL.Query().Get("key"); v != "" && req.Key == "" {
		req.Key = v
	}
	if v := r.URL.Query().Get("line"); v != "" && req.Line == nil {
		if n, err := strconv.Atoi(v); err == nil {
			req.Line = &n
		}
	}
	return req, nil
}

func (a *App) hLivePlay(w http.ResponseWriter, r *http.Request) {
	req, err := decodeLiveReq(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s, err := a.pickSession(r, req.Speaker)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if a.liveNotReady(w) {
		return
	}
	if req.Key == "" {
		writeErr(w, 400, fmt.Errorf("需要 key（频道标识）"))
		return
	}
	ch, ok := a.liveSvc.Snapshot().Channel(req.Key)
	if !ok {
		writeErr(w, 404, fmt.Errorf("找不到该频道（订阅可能刚刷新过），请刷新页面"))
		return
	}
	line := 0
	if req.Line != nil {
		line = *req.Line
	} else if lv, isActive := s.livePayload(); isActive {
		// 同频道重按（比如信号未就绪后重试）：沿用当前线路
		if v, isNum := lv["key"].(string); isNum && v == ch.Key {
			if n, ok := lv["line"].(int); ok {
				line = n
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res := s.intents.submit(ctx, &intent{kind: intentLivePlay, liveKey: ch.Key, liveLine: &line})
	a.writeIntent(w, res)
}

// hLiveLine 同频道换线路：重新下发对应地址，不改变频道身份。
func (a *App) hLiveLine(w http.ResponseWriter, r *http.Request) {
	req, err := decodeLiveReq(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s, err := a.pickSession(r, req.Speaker)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if a.liveNotReady(w) {
		return
	}
	if req.Line == nil {
		writeErr(w, 400, fmt.Errorf("需要 line（线路下标，从 0 起）"))
		return
	}
	s.liveMu.Lock()
	key := ""
	if s.live != nil {
		key = s.live.ch.Key
	}
	s.liveMu.Unlock()
	if req.Key != "" {
		key = req.Key
	}
	if key == "" {
		writeErr(w, 409, fmt.Errorf("当前没有开播的频道"))
		return
	}
	ch, ok := a.liveSvc.Snapshot().Channel(key)
	if !ok {
		writeErr(w, 404, fmt.Errorf("找不到该频道（订阅可能刚刷新过）"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res := s.intents.submit(ctx, &intent{kind: intentLivePlay, liveKey: ch.Key, liveLine: req.Line})
	a.writeIntent(w, res)
}

func (a *App) hLiveStop(w http.ResponseWriter, r *http.Request) {
	s, err := a.pickSession(r, "")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	stopped := s.StopLive(ctx)
	writeJSON(w, 200, map[string]any{"ok": true, "stopped": stopped})
}

func (a *App) hLiveRefresh(w http.ResponseWriter, r *http.Request) {
	if a.liveSvc == nil {
		writeErr(w, 409, fmt.Errorf("还没有配置电视直播订阅"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	err := a.liveSvc.Refresh(ctx)
	st := a.liveSvc.Status()
	writeJSON(w, 200, map[string]any{"ok": true, "meta": st, "warning": errText(err)})
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// hLiveEpg 全天节目单接口：?key=K[&day=YYYY-MM-DD]。
// 首版全屏播放页消费它；时间接口留全（回看/预约等以后在这长）。
func (a *App) hLiveEpg(w http.ResponseWriter, r *http.Request) {
	if a.liveNotReady(w) {
		return
	}
	key := r.URL.Query().Get("key")
	ch, ok := a.liveSvc.Snapshot().Channel(key)
	if !ok {
		writeErr(w, 404, fmt.Errorf("找不到该频道"))
		return
	}
	from := time.Now()
	if day := r.URL.Query().Get("day"); day != "" {
		t, err := time.ParseInLocation("2006-01-02", day, time.Local)
		if err != nil {
			writeErr(w, 400, fmt.Errorf("day 应为 YYYY-MM-DD"))
			return
		}
		from = t
	}
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, from.Location())
	progs := a.liveSvc.Programs(ch, start, start.Add(24*time.Hour))
	out := make([]map[string]any, 0, len(progs))
	for i := range progs {
		out = append(out, programJSON(&progs[i]))
	}
	writeJSON(w, 200, map[string]any{"ok": true, "key": key, "day": start.Format("2006-01-02"), "programs": out})
}

// ---------- 配置热更新 ----------

func liveSubsOf(lv *config.LiveConfig) []live.Subscription {
	if lv == nil {
		return nil
	}
	out := make([]live.Subscription, 0, len(lv.Subscriptions))
	for _, s := range lv.Subscriptions {
		out = append(out, live.Subscription{Name: s.Name, URL: s.URL})
	}
	return out
}

// applyLiveConfig 在管理页保存后热生效直播订阅：只动 live.Service 的订阅列表，
// 不碰 Session/播放器拓扑，所以不需要重启（这是全配置里唯一的例外，见 admin.go 注释）。
func (a *App) applyLiveConfig(lv *config.LiveConfig) {
	// 展示口径改完即生效（原子快照，运行期不写 a.cfg）。
	a.liveKnobs.Store(newLiveKnobs(lv))
	subs := liveSubsOf(lv)
	if len(subs) == 0 {
		// 清空订阅：不销毁 Service（保留旧快照供在播频道继续查节目），
		// 新起播入口会被 liveNotReady 拦住。
		if a.liveSvc != nil {
			a.liveSvc.Reload(nil)
		}
		log.Printf("📺 电视直播订阅已清空")
		return
	}
	if a.liveSvc == nil {
		a.liveSvc = live.NewService(subs)
		interval := time.Minute
		if lv != nil && lv.RefreshMinutes > 0 {
			interval = time.Duration(lv.RefreshMinutes) * time.Minute
		}
		if a.bootCtx != nil {
			a.liveSvc.Run(a.bootCtx, interval)
		}
		log.Printf("📺 电视直播订阅已启用（%d 条）", len(subs))
		return
	}
	a.liveSvc.Reload(subs)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := a.liveSvc.Refresh(ctx); err != nil {
			log.Printf("📺 直播订阅热更新刷新：%v", err)
		} else {
			st := a.liveSvc.Status()
			log.Printf("📺 直播订阅已热更新：%d 个分组 / %d 个频道", st.Groups, st.Channels)
		}
	}()
}
