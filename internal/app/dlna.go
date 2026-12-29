package app

// DLNA 投屏接入（M0 媒体管线 + M1 最小 DMR）。
//
// 一台音箱同一时刻只归一个来源：music / live / dlna 三者互斥。DLNA 与直播
// 一样让音乐调度整体旁路；不同点是流由服务端转码后给一个 LAN locator，
// 设备只播 6 秒一块的 audio-only HLS，再也不会被 321MB 单 MP4 撑爆内存。

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/dlna"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/relay"
)

// castRef 是一台音箱当前的投屏运行态。nil = 不在投屏模式。
type castRef struct {
	stream    *relay.Stream
	uri       string
	metadata  string
	title     string
	startedAt time.Time
	playing   bool
	paused    bool
	// offset 是 seek 重启时的起点（毫秒）；设备位置是 0-based，对外要加回 offset。
	offset int
}

func (s *Session) isDLNA() bool {
	s.castMu.Lock()
	defer s.castMu.Unlock()
	return s.cast != nil
}

// dlnaAdvertiseBase 是 SSDP LOCATION 与媒体 locator 的公共前缀。
// 用 LAN IP 而不是 public_base：投屏设备都在同一个 LAN，没必要绕公网 frp。
// dlnaAdvertiseBase 计算 /dm/ locator 与 SSDP LOCATION 的 base。
// 优先 dlna.advertise_ip（显式配置，免受开机时序影响）；空 = 自动探测 LAN IPv4。
// 探测失败退回 127.0.0.1 并打警告——这只影响 DLNA 投屏（locator 只发给同网段
// 控制点）；直播/网易云中继走 public_base（relayLocatorOf），不受此竞态影响
// （2026-12-26 事故：开机早于 DHCP 就绪 → 广播 127.0.0.1。显式配置 advertise_ip
// 可彻底消除）。
func dlnaAdvertiseBase(cfg config.Config) string {
	ip := ""
	if cfg.DLNA != nil {
		ip = strings.TrimSpace(cfg.DLNA.AdvertiseIP)
	}
	configured := ip != ""
	if ip == "" {
		ip = detectLANIPv4()
	}
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || port == "" {
		port = "8088"
	}
	if parsed := net.ParseIP(ip); parsed == nil || parsed.To4() == nil {
		if configured {
			log.Printf("[dlna] dlna.advertise_ip=%q 不是合法 IPv4，忽略", ip)
		} else {
			log.Printf("[dlna] 找不到可用 LAN IPv4，DMR locator 退回 127.0.0.1:%s（外部控制点将不可用；可在配置里固定 dlna.advertise_ip）", port)
		}
		ip = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(ip, port)
}

func detectLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var candidates []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.To4() == nil || !ip.IsPrivate() {
				continue
			}
			candidates = append(candidates, ip.To4())
		}
	}
	// 先找 192.168/10 的常规 LAN，别被 docker0 的 172.17.x 抢先。
	for _, prefix := range [][2]byte{{192, 168}, {10, 0}, {172, 16}} {
		for _, ip := range candidates {
			if ip[0] == prefix[0] && (prefix[1] == 0 || ip[1] == prefix[1] ||
				(prefix[0] == 172 && ip[1] >= 16 && ip[1] <= 31)) {
				return ip.String()
			}
		}
	}
	if len(candidates) > 0 {
		return candidates[0].String()
	}
	return ""
}

func newDLNAService(a *App) *dlna.Service {
	if !a.cfg.DLNAEnabled() {
		return nil
	}
	base := dlnaAdvertiseBase(a.cfg)
	// 转码管线用共享实例：DLNA 投屏与直播/网易云中继同一条 relay.Pipeline。
	return dlna.NewService(a.relayP, base, a)
}

// ---------- dlna.Backend ----------

func (a *App) sessionByID(id string) *Session {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	return a.sessions[id]
}

func (a *App) Devices() []dlna.Device {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	out := make([]dlna.Device, 0, len(a.order))
	mode := "auto"
	if a.cfg.DLNA != nil && a.cfg.DLNA.Mode != "" {
		mode = a.cfg.DLNA.Mode
	}
	for _, id := range a.order {
		s := a.sessions[id]
		if s == nil {
			continue
		}
		out = append(out, dlna.Device{
			ID: id, Name: s.speaker.Name,
			// speaker id 是 12 位 hex，正好塞进 UUID 最后一段（固定宽度，好比对）。
			UDN:  "uuid:00000000-0000-0000-0000-" + id,
			Mode: mode,
		})
	}
	return out
}

func (a *App) Play(speakerID, uri, metadata, mode string) error {
	s := a.sessionByID(speakerID)
	if s == nil {
		return fmt.Errorf("音箱 %s 不存在", speakerID)
	}
	return s.StartDLNA(context.Background(), uri, metadata, mode)
}

func (a *App) Stop(speakerID string) error {
	s := a.sessionByID(speakerID)
	if s == nil {
		return fmt.Errorf("音箱 %s 不存在", speakerID)
	}
	return s.StopDLNA(context.Background())
}

func (a *App) Pause(speakerID string) error {
	s := a.sessionByID(speakerID)
	if s == nil || !s.isDLNA() {
		return fmt.Errorf("音箱 %s 当前没有投屏", speakerID)
	}
	return s.setDLNAPaused(context.Background(), true)
}

func (a *App) Resume(speakerID string) error {
	s := a.sessionByID(speakerID)
	if s == nil || !s.isDLNA() {
		return fmt.Errorf("音箱 %s 当前没有投屏", speakerID)
	}
	return s.setDLNAPaused(context.Background(), false)
}

func (a *App) Seek(speakerID, target string) error {
	s := a.sessionByID(speakerID)
	if s == nil || !s.isDLNA() {
		return fmt.Errorf("音箱 %s 当前没有投屏", speakerID)
	}
	ms, err := parseDLNATarget(target)
	if err != nil {
		return err
	}
	if ms < 0 { // 百分比：按设备回报的时长换算
		pct := -ms
		st := s.dlnaStatus()
		if st.Duration <= 0 {
			return fmt.Errorf("不知道内容时长，无法按百分比跳转")
		}
		ms = int(st.Duration.Milliseconds() * int64(pct) / 100)
	}
	// 与投屏起播/上一次 seek 串行化：重启进行中不再进管线启动（否则两个
	// Start 互杀流，先者返回 fault → 控制点轮询循环冻结）。等锁期间冻结
	// 仍钉在上一个目标，B站对 Seek 秒级阻塞有容忍（实测 27s）。
	s.dlnaStartMu.Lock()
	defer s.dlnaStartMu.Unlock()
	if !s.isDLNA() {
		// 等锁期间投屏可能已被停止。
		return fmt.Errorf("音箱 %s 当前没有投屏", speakerID)
	}
	// 显示冻结在目标位置：不管走 instant 还是整管线重启，控制点进度条从
	// 松手起就停在目标位，不再被「诚实的旧位置轮询」拉回去闪一下。
	s.setSeekFreeze(ms)
	// 有界流且目标已转出：instant seek（不重启管线、不碰 CDN、~1-2s 生效）。
	if s.seekDLNAInstant(ms) {
		return nil
	}
	return s.startDLNAAtLocked(context.Background(), "", "", "", ms)
}

func (a *App) SetVolume(speakerID string, value int) error {
	s := a.sessionByID(speakerID)
	if s == nil {
		return fmt.Errorf("音箱 %s 不存在", speakerID)
	}
	return s.SetVolume(context.Background(), value)
}

func (a *App) Volume(speakerID string) int {
	s := a.sessionByID(speakerID)
	if s == nil {
		return 0
	}
	v, _ := s.VolumeState()
	return v
}

func (a *App) SetMute(speakerID string, on bool) error {
	s := a.sessionByID(speakerID)
	if s == nil {
		return fmt.Errorf("音箱 %s 不存在", speakerID)
	}
	return s.SetMute(context.Background(), on)
}

func (a *App) Muted(speakerID string) bool {
	s := a.sessionByID(speakerID)
	if s == nil {
		return false
	}
	_, muted := s.VolumeState()
	return muted
}

func (a *App) Status(speakerID string) dlna.Status {
	s := a.sessionByID(speakerID)
	if s == nil {
		return dlna.Status{State: "NO_MEDIA_PRESENT"}
	}
	return s.dlnaStatus()
}

// hRelayMedia 是设备取中继分片的入口（/dm/ 与 /sr/ 共用管线）。
// /dm/ 保留 DLNA 时代的 LAN-only 检查；/sr/ 由流 id（12 字节随机 hex）把关，
// 设备侧无法伪造不存在的 id，且locator 只发给了被下发的设备。
func (a *App) hRelayMedia(w http.ResponseWriter, r *http.Request) {
	if a.relayP == nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/dm/") && !dlna.LanOnly(w, r) {
		return
	}
	a.relayP.ServeFile(w, r, r.PathValue("id"), r.PathValue("file"))
}

// ---------- Session 侧播放控制 ----------

// StartDLNA 接管音箱并开始转码 + 下发。uri 为空表示 seek 后复用当前内容。
func (s *Session) StartDLNA(ctx context.Context, uri, metadata, mode string) error {
	return s.startDLNAAt(ctx, uri, metadata, mode, 0)
}

// setSeekFreeze 把 DLNA 显示位置冻结在 posMs，直到设备报出更新的一帧。
// 调用点：Seek 入口（instant / 重启两条路共用）、startDLNAAt 入口。
func (s *Session) setSeekFreeze(posMs int) {
	s.seekFreezePos.Store(int64(posMs))
	s.seekFreezeAt.Store(time.Now().UnixNano())
}

func (s *Session) clearSeekFreeze() { s.seekFreezeAt.Store(0) }

// seekFreezeMaxAge 是冻结的超时保险丝：归属校验怎么都不过时强制解除
// （比最长合法重启还长：管线 30s 首片超时 + 设备接棒几秒），防显示卡死。
const seekFreezeMaxAge = 45 * time.Second

// dlnaAudioID 返回投屏流下发给设备的 audio_id（8e15+流标识），用于校验设备
// 回报的帧是否属于当前内容：seek 重启后旧流的残留帧（分片 404 停顿、引擎收尾）
// 不得解除显示冻结。0 = 无法判定（流 id 异常）。
// 8e15+：网易云真实 id <1e14、直播 SynthID 9e15+，不会撞车。壳侧对 16 位
// SongID（<2^53，double 无精度损失）按 %lld 转字符串，与此格式一致。
func dlnaAudioID(stream *relay.Stream) int64 {
	if stream == nil || len(stream.ID) < 12 {
		return 0
	}
	sid, err := strconv.ParseUint(stream.ID[:12], 16, 64)
	if err != nil {
		return 0
	}
	return int64(8_000_000_000_000_000 + sid)
}

// dlnaTrackDur 计算下发给设备的 WindowTrack.Duration（毫秒）：
// 元数据时长优先，其次配置的安全网。startDLNAAt 与 instant seek 共用，
// 两条路径必须给设备同样的值。
func (s *Session) dlnaTrackDur(metadata string) int {
	dur := 0
	if cfg := s.app.cfg.DLNA; cfg != nil && cfg.MaxSeconds > 0 {
		dur = cfg.MaxSeconds * 1000
	}
	if metaDur := dlnaTitleDuration(metadata); metaDur > 0 {
		dur = int(metaDur / time.Millisecond)
	}
	return dur
}

// seekDLNAInstant 有界流的分段级即时 seek：转码管线一直在后台往本地写分片，
// 这里只把设备重新指向 "?from=<分片>" 的 playlist 视图，显示 offset 设为
// 目标分片之前的累计时长。不重启 ffmpeg、不重连上游 CDN——拖动 ~1-2s 生效，
// 也不产生 SOAP fault（fault 会让 B站 App 的轮询循环冻结，实测）。
// 目标超出已转范围 / 无界流 / 下发失败时返回 false，调用方回退整管线重启。
func (s *Session) seekDLNAInstant(targetMs int) bool {
	if s.app.dlnaSvc == nil {
		return false
	}
	s.castMu.Lock()
	ref := s.cast
	s.castMu.Unlock()
	// 直连模式（ref.stream==nil）没有分片视图，回退整条重发。
	if ref == nil || ref.stream == nil || ref.stream.Mode != relay.ModeBounded {
		return false
	}
	t0 := time.Now()
	seg, offMs, ok := ref.stream.LocateSegment(time.Duration(targetMs) * time.Millisecond)
	if !ok {
		return false
	}
	newURL := fmt.Sprintf("%s?from=%d", ref.stream.Locator, seg)
	dur := s.dlnaTrackDur(ref.metadata)
	id := dlnaAudioID(ref.stream)
	track := netease.Track{ID: id, Name: ref.title, Artists: "DLNA 投屏", Album: "投屏", Duration: dur}
	wt := player.WindowTrack{SongID: id, Duration: dur, URL: newURL, Source: "dlna"}

	ctx := context.Background()
	var playErr error
	if wp, okp := s.player.(player.WindowPlayer); okp {
		playErr = s.dev(func() error { return wp.PlayWindow(ctx, []player.WindowTrack{wt}, 0) })
	} else {
		playErr = s.dev(func() error { return s.player.Play(ctx, newURL, track) })
	}
	if playErr != nil {
		log.Printf("[%s] DLNA instant seek 下发失败，回退整管线重启：%v", s.speaker.Name, playErr)
		return false
	}
	// 冻结对齐到分片起点：设备从 offMs 起播、位置 0-based，新帧接棒时
	// （offMs + 0）与冻结值无缝衔接，不会回跳几秒。
	s.setSeekFreeze(offMs)
	s.castMu.Lock()
	s.cast = &castRef{stream: ref.stream, uri: ref.uri, metadata: ref.metadata, title: ref.title,
		startedAt: ref.startedAt, playing: true, paused: false, offset: offMs}
	s.castMu.Unlock()
	s.setExternal(&ExternalState{Active: true, Source: "dlna", Label: externalLabel("dlna"),
		AudioID: strconv.FormatInt(id, 10), AudioType: "MUSIC", Playing: true,
		Status: 1, SeenAt: time.Now()})
	log.Printf("[%s] ⏩ DLNA instant seek：%v → 分片 %d（offset %v，下发 %v）", s.speaker.Name,
		(time.Duration(targetMs) * time.Millisecond).Truncate(time.Second), seg,
		time.Duration(offMs)*time.Millisecond, time.Since(t0).Round(time.Millisecond))
	return true
}

func (s *Session) startDLNAAt(ctx context.Context, uri, metadata, mode string, offsetMs int) error {
	s.dlnaStartMu.Lock()
	defer s.dlnaStartMu.Unlock()
	return s.startDLNAAtLocked(ctx, uri, metadata, mode, offsetMs)
}

// startDLNAAtLocked 是 startDLNAAt 的无锁版，调用方必须已持有 dlnaStartMu
// （App.Seek 持锁直调）。串行化的目的：防止前一个重启未提交时第二个 Seek
// 再进管线启动——两个 Start 互杀流，先者报错 → SOAP fault → 控制点轮询循环
// 永久冻结。
func (s *Session) startDLNAAtLocked(ctx context.Context, uri, metadata, mode string, offsetMs int) error {
	if a := s.app; a.dlnaSvc == nil {
		return fmt.Errorf("DLNA 未启用")
	}
	// seek 复用当前投屏的 URI / metadata。
	if uri == "" {
		s.castMu.Lock()
		ref := s.cast
		s.castMu.Unlock()
		if ref == nil {
			return fmt.Errorf("没有可续播的投屏内容")
		}
		uri, metadata = ref.uri, ref.metadata
	}
	// 冻结在目标位置直到设备报新帧；起播失败要解除（显示回到设备真值），
	// 用 defer + committed 标志统一兜住所有错误路径。castBusy 期间旧流的
	// 残留帧不得解除冻结（见 dlnaStatus）；失败时与冻结一起解除。
	s.castBusy.Store(true)
	s.setSeekFreeze(offsetMs)
	committed := false
	defer func() {
		s.castBusy.Store(false)
		if !committed {
			s.clearSeekFreeze()
		}
	}()
	// 直连模式：跳过转码管线，设备直接吃原始 URL（性能充裕的设备用）。
	if !s.app.cfg.DLNARelay() {
		err := s.startDLNADirect(ctx, uri, metadata, offsetMs)
		if err == nil {
			committed = true
		}
		return err
	}
	stream, err := s.app.dlnaSvc.Pipeline().Start(ctx, s.speaker.ID, uri, mode, offsetMs)
	if err != nil {
		return err
	}

	// 接管：清掉音乐/直播状态，重叠的旧投屏流一并停掉。
	s.StopHotmode("DLNA 投屏")
	s.clearPendingEdit()
	s.clearStartWait()
	s.exitLive("DLNA 投屏")
	// 覆盖层闸门解除：投屏起播走 player_play_music → 设备侧 start_current
	// 会 overlay_cancel，两边保持一致。
	s.clearOverlay("DLNA 投屏")
	if v := s.q.View(0); v.Current != nil && v.Playing {
		if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
			log.Printf("[%s] 切投屏时停音乐失败（继续下发）：%v", s.speaker.Name, err)
		}
	}
	s.q.Reset()
	s.castMu.Lock()
	old := s.cast
	s.castMu.Unlock()
	if old != nil && old.stream != nil {
		old.stream.Stop()
	}

	title := dlnaTitle(metadata, uri)
	dur := s.dlnaTrackDur(metadata)
	id := dlnaAudioID(stream)
	track := netease.Track{ID: id, Name: title, Artists: "DLNA 投屏", Album: "投屏", Duration: dur}
	wt := player.WindowTrack{SongID: id, Duration: dur, URL: stream.Locator, Source: "dlna"}

	var playErr error
	if wp, ok := s.player.(player.WindowPlayer); ok {
		playErr = s.dev(func() error { return wp.PlayWindow(ctx, []player.WindowTrack{wt}, 0) })
	} else {
		// 原厂/云通道没有 payload 能力：退化成单 URL（设备会报 source=url）。
		log.Printf("[%s] 播放器不支持整窗 payload，DLNA 来源将显示为 url", s.speaker.Name)
		playErr = s.dev(func() error { return s.player.Play(ctx, stream.Locator, track) })
	}
	if playErr != nil {
		stream.Stop()
		return playErr
	}

	ref := &castRef{stream: stream, uri: uri, metadata: metadata, title: title,
		startedAt: time.Now(), playing: true, offset: offsetMs}
	s.castMu.Lock()
	s.cast = ref
	s.castMu.Unlock()
	s.setExternal(&ExternalState{Active: true, Source: "dlna", Label: externalLabel("dlna"),
		AudioID: strconv.FormatInt(id, 10), AudioType: "MUSIC", Playing: true,
		Status: 1, SeenAt: time.Now()})
	log.Printf("[%s] 📡 DLNA 起播（中继）：%s（%s）", s.speaker.Name, title, stream.Mode)
	committed = true
	return nil
}

// startDLNADirect 是 relay=false 的直连路径：不做任何转码，设备直接吃控制点
// 给的原始 URL。给性能充裕的设备/智能屏用——服务端零转码负担，设备自己消化
// 全量码率（LX05 这类紧内存设备必须保持中继，原始流会在解封装阶段 OOM）。
//
// 与中继路径的差异：
//   - 没有 Stream/castRef.stream（castRef.stream=nil），instant seek 与
//     截断续转自动失效：seek 走整条重发（重新 SetAVTransportURI 语义）；
//   - audio_id 用 8e15+<offset 前 12 位十进制>合成：稳定、不与真实流冲突，
//     归属校验（dlnaStatus 的冻结解除）照常工作；
//   - 上游 URL 的 SSRF 校验跳过——URL 来自控制点，最终消费方是设备而非
//     服务端，服务端不替设备做网络策略。
func (s *Session) startDLNADirect(ctx context.Context, uri, metadata string, offsetMs int) error {
	// 接管：清掉音乐/直播状态（与中继路径同序）。
	s.StopHotmode("DLNA 投屏")
	s.clearPendingEdit()
	s.clearStartWait()
	s.exitLive("DLNA 投屏")
	s.clearOverlay("DLNA 投屏")
	if v := s.q.View(0); v.Current != nil && v.Playing {
		if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
			log.Printf("[%s] 切投屏时停音乐失败（继续下发）：%v", s.speaker.Name, err)
		}
	}
	s.q.Reset()
	s.castMu.Lock()
	old := s.cast
	s.castMu.Unlock()
	if old != nil && old.stream != nil {
		old.stream.Stop()
	}

	title := dlnaTitle(metadata, uri)
	dur := s.dlnaTrackDur(metadata)
	// 合成 audio_id：8e15 段 + offset 毫秒值（同一内容稳定，重启后归属校验可对上）
	id := int64(8_000_000_000_000_000 + offsetMs%1_000_000_000)
	track := netease.Track{ID: id, Name: title, Artists: "DLNA 投屏", Album: "投屏", Duration: dur}
	wt := player.WindowTrack{SongID: id, Duration: dur, URL: uri, Source: "dlna"}

	if offsetMs > 0 {
		if err := s.dev(func() error { return s.player.Seek(ctx, offsetMs) }); err != nil {
			log.Printf("[%s] DLNA 直连 seek 失败（从头播）：%v", s.speaker.Name, err)
		}
	}
	var playErr error
	if wp, ok := s.player.(player.WindowPlayer); ok {
		playErr = s.dev(func() error { return wp.PlayWindow(ctx, []player.WindowTrack{wt}, 0) })
	} else {
		playErr = s.dev(func() error { return s.player.Play(ctx, uri, track) })
	}
	if playErr != nil {
		return playErr
	}

	ref := &castRef{stream: nil, uri: uri, metadata: metadata, title: title,
		startedAt: time.Now(), playing: true, offset: offsetMs}
	s.castMu.Lock()
	s.cast = ref
	s.castMu.Unlock()
	s.setExternal(&ExternalState{Active: true, Source: "dlna", Label: externalLabel("dlna"),
		AudioID: strconv.FormatInt(id, 10), AudioType: "MUSIC", Playing: true,
		Status: 1, SeenAt: time.Now()})
	log.Printf("[%s] 📡 DLNA 起播（直连）：%s", s.speaker.Name, title)
	return nil
}

// resumeTruncatedCast 由转码管线回调：有界流被上游提前截断（B站 CDN 会掐
// 长连接，ffmpeg 把截断当 EOF 干净退出），playlist 覆盖远小于探测时长。
// 自动断点续转：复用当前投屏的 URI/metadata，从「offset + 覆盖 - 2s」重启
// 转码管线并重新下发设备——设备拿到新 locator 接着播，间隙约几秒。
// 只认「还是当前投屏」的流；用户已停/已换内容时不复活僵尸流。
func (a *App) resumeTruncatedCast(speaker, streamID string, offsetMs, coverageMs int) {
	s := a.sessionByID(speaker)
	if s == nil {
		return
	}
	s.castMu.Lock()
	ref := s.cast
	s.castMu.Unlock()
	if ref == nil || ref.stream == nil || ref.stream.ID != streamID {
		return
	}
	if coverageMs < 60_000 {
		// 一段都转不了多少就被掐：续转只会风暴式重启，放弃并留日志。
		log.Printf("[%s] DLNA 截断续转：本段仅覆盖 %dms，放弃自动续转", s.speaker.Name, coverageMs)
		return
	}
	// 续点 = 用户当前观看位置（显示 offset + 设备最近上报位置），而不是转码
	// 前沿：instant seek 后用户可能离前沿很远，从前沿续会把用户已看的内容
	// 跳过去。设备停在旧缓存的尽头，从这里续转正好无缝接上；多转的重叠
	// 部分可接受。设备从没报过位置时退回 offset 起点。
	st, _, _ := s.deviceFreshAt()
	next := ref.offset + st.Position - 2_000 // 回退 2s，避免分片边界留缝
	if next < 0 {
		next = 0
	}
	log.Printf("[%s] DLNA 截断自动续转：从用户位置 %dms 重启（本段覆盖 %dms）",
		s.speaker.Name, next, coverageMs)
	if err := s.startDLNAAt(context.Background(), "", "", "", next); err != nil {
		log.Printf("[%s] DLNA 截断续转失败：%v", s.speaker.Name, err)
	}
}

// exitDLNA 清掉投屏标记与转码管线，但不下发设备 Stop——调用方马上要用新内容覆盖。
func (s *Session) exitDLNA(reason string) {
	s.castMu.Lock()
	had := s.cast != nil
	s.cast = nil
	s.castMu.Unlock()
	if !had {
		return
	}
	if s.app.dlnaSvc != nil {
		s.app.dlnaSvc.Pipeline().StopOwner(s.speaker.ID)
	}
	s.clearExternal()
	log.Printf("[%s] 📴 退出投屏（%s）", s.speaker.Name, reason)
}

func (s *Session) StopDLNA(ctx context.Context) error {
	// 与起播/seek 重启串行：否则未提交的重启会在停止后把投屏「复活」
	// （僵尸播放）。等锁最多一个重启时长。
	s.dlnaStartMu.Lock()
	defer s.dlnaStartMu.Unlock()
	s.clearSeekFreeze()
	s.castMu.Lock()
	ref := s.cast
	s.cast = nil
	s.castMu.Unlock()
	if ref == nil {
		return nil
	}
	if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
		log.Printf("[%s] 停投屏时 Stop 失败：%v", s.speaker.Name, err)
	}
	if ref.stream != nil {
		ref.stream.Stop()
	}
	s.clearExternal()
	log.Printf("[%s] ⏹ DLNA 已停止", s.speaker.Name)
	return nil
}

func (s *Session) setDLNAPaused(ctx context.Context, paused bool) error {
	s.castMu.Lock()
	ref := s.cast
	if ref != nil {
		ref.paused = paused
		ref.playing = !paused
	}
	s.castMu.Unlock()
	if ref == nil {
		return fmt.Errorf("当前没有投屏")
	}
	var err error
	if paused {
		err = s.dev(func() error { return s.player.Pause(ctx) })
	} else {
		err = s.dev(func() error { return s.player.Resume(ctx) })
	}
	s.updateDLNAExternal()
	return err
}

// dlnaSync 在直播旁路那一支里替代 syncWithDevice：只更新投屏自己的状态，
// 绝不碰音乐队列，也不让 syncExternal 把服务端自己发起的内容当外部抢占。
func (s *Session) dlnaSync(st player.DeviceStatus) {
	s.castMu.Lock()
	ref := s.cast
	if ref != nil {
		ref.playing = st.Playing()
	}
	s.castMu.Unlock()
	if ref == nil {
		return
	}
	s.updateDLNAExternal()
	// 设备明确回到 idle（不是缓冲中的 status=3）：按用户停止处理，回收转码。
	if st.Status == 0 && st.Source == "idle" && time.Since(ref.startedAt) > 5*time.Second {
		go func() { _ = s.StopDLNA(context.Background()) }()
	}
}

func (s *Session) updateDLNAExternal() {
	s.castMu.Lock()
	ref := s.cast
	p := ref != nil && ref.playing
	s.castMu.Unlock()
	if ref == nil {
		return
	}
	s.extMu.Lock()
	if s.ext != nil && s.ext.Source == "dlna" {
		s.ext.Playing = p
		if p {
			s.ext.Status = 1
		} else {
			s.ext.Status = 2
		}
	}
	s.extMu.Unlock()
}

func (s *Session) dlnaStatus() dlna.Status {
	s.castMu.Lock()
	ref := s.cast
	s.castMu.Unlock()
	if ref == nil {
		return dlna.Status{State: "NO_MEDIA_PRESENT"}
	}
	state := "PLAYING"
	if ref.paused {
		state = "PAUSED_PLAYBACK"
	} else if !ref.playing {
		state = "TRANSITIONING"
	}
	pos, dur := time.Duration(0), time.Duration(0)
	if st, at, ok := s.deviceFreshAt(); ok {
		dur = time.Duration(st.Duration) * time.Millisecond
		frozen := false
		if fa := s.seekFreezeAt.Load(); fa > 0 {
			// 冻结解除的三重条件：① 没有投屏起播/seek 重启在进行（castBusy）；
			// ② 设备帧比冻结时刻新；③ 帧的 audio_id 与当前投屏流一致。
			// ③ 是关键——重启期间旧流的残留帧（分片 404 停顿、引擎收尾）同样
			// 「比冻结时刻新」，拿它们解除冻结会让显示弹回旧位置，B站看到位置
			// 归零以为续播失败、再补发进度 Seek，形成 seek 风暴（实测 30s 内 3
			// 次重启、控制点 UI 卡异常态一分多钟）。设备不报 audio_id（空串或
			// "0"，老固件）时跳过条件③；instant seek 的同流残留帧由位置上限
			// 兜住；另有 45s 超时保险丝，防归属永远对不上时显示卡死。
			release := !s.castBusy.Load() && at.UnixNano() >= fa
			if release {
				cid := dlnaAudioID(ref.stream)
				overdue := time.Since(time.Unix(0, fa)) > seekFreezeMaxAge
				if cid != 0 && st.AudioID != "" && st.AudioID != "0" && !overdue {
					release = st.AudioID == strconv.FormatInt(cid, 10)
				}
				// 位置上限：instant seek 换视图时流与 audio_id 都不变，归属
				// 校验区分不了新旧帧——旧引擎的残留帧显示为「旧位置 + 新
				// offset」，恒 ≥ 冻结值；超出冻结值 60s 必是残留帧，继续hold。
				// 新帧最多高出几秒（视图 0-based，引擎刚起播）。
				if release && !overdue {
					disp := time.Duration(st.Position+ref.offset) * time.Millisecond
					if disp > time.Duration(s.seekFreezePos.Load())*time.Millisecond+60*time.Second {
						release = false
					}
				}
			}
			if release {
				s.seekFreezeAt.Store(0) // 设备已确认新帧（或超时保险丝），解除冻结
			} else {
				// 冻结：显示钉在跳转目标，不推进。控制点进度条从用户松手起
				// 就停在目标位；设备新帧一到无缝切回真值——没有「拉回旧位
				// 置」的闪烁，也没有设备接棒时的回跳。
				// 状态**不**覆盖成 TRANSITIONING：实测（2026-12-21）B站看到
				// TRANSITIONING 会停读 RelTime、切去轮询 GetTransportInfo 等
				// 状态翻转，进度条停在旧值不放；保持 PLAYING + 冻结目标位
				// （UPnP 渲染器 seek 期间的常见做法）反而让进度条在 Seek 后
				// ~1s 就跳到目标位、先于声音到位。
				frozen = true
				pos = time.Duration(s.seekFreezePos.Load()) * time.Millisecond
			}
		}
		if !frozen {
			pos = time.Duration(st.Position+ref.offset) * time.Millisecond
			// 设备状态是心跳式的（播放中 ~20s 一报），控制点可能每秒轮询
			// GetPositionInfo；播放且未暂停时在服务端补上本地流逝时间，
			// 否则 RelTime 会按心跳粒度一跳一跳地走。
			if ref.playing && !ref.paused && !at.IsZero() {
				pos += time.Since(at)
			}
		}
	}
	if dur <= 0 {
		// 设备对 HLS 的 engine_get_length_ms() 恒为 0（实测投本地 180s 文件也报 0），
		// 不能直接拿 0 回 GetPositionInfo：B站等控制点拿 TrackDuration=0 当分母，
		// 进度条会一直空着。兜底链：DIDL 元数据 duration → ffprobe 异步探测时长
		// （起播后几秒才可用，控制点每秒轮询会自然捡到）。
		// 不再拿 max_seconds 当显示兜底——那是转码保险丝不是时长，把它报成
		// duration 会给出错误分母（30:00 事故）。直播流探测不出时长，保持 0。
		if d := dlnaTitleDuration(ref.metadata); d > 0 {
			dur = d
		} else if ref.stream != nil {
			if d := ref.stream.ProbedDuration(); d > 0 {
				dur = d
			}
		}
	}
	vol, muted := s.VolumeState()
	return dlna.Status{URI: ref.uri, Metadata: ref.metadata, Playing: ref.playing, State: state,
		Position: pos, Duration: dur, Volume: vol, Muted: muted, HasMedia: true}
}

func (s *Session) dlnaPayload() (map[string]any, bool) {
	s.castMu.Lock()
	ref := s.cast
	s.castMu.Unlock()
	if ref == nil {
		return nil, false
	}
	st := s.dlnaStatus()
	return map[string]any{
		"active":      true,
		"source":      "dlna",
		"title":       ref.title,
		"uri_host":    dlnaURIHost(ref.uri), // 完整签名 URL 绝不下发到 WebUI
		"started_at":  ref.startedAt.Unix(),
		"playing":     ref.playing,
		"paused":      ref.paused,
		"position_ms": int(st.Position / time.Millisecond),
		"duration_ms": int(st.Duration / time.Millisecond),
	}, true
}

func dlnaURIHost(uri string) string {
	if i := strings.Index(uri, "://"); i >= 0 {
		rest := uri[i+3:]
		if j := strings.IndexAny(rest, "/?@"); j >= 0 {
			return rest[:j]
		}
		return rest
	}
	return ""
}

// dlnaTitle / dlnaTitleDuration 在 dlna 包里已有解析，这里转发避免重复实现。
func dlnaTitle(meta, uri string) string           { return dlna.ParseTitle(meta, uri) }
func dlnaTitleDuration(meta string) time.Duration { return dlna.ParseDuration(meta) }

// parseDLNATarget 接受 DLNA 的 REL_TIME（H:MM:SS）与百分比，返回毫秒。
func parseDLNATarget(target string) (int, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return 0, fmt.Errorf("Seek Target 为空")
	}
	if strings.HasSuffix(t, "%") {
		pct, err := strconv.Atoi(strings.TrimSuffix(t, "%"))
		if err != nil || pct < 0 || pct > 100 {
			return 0, fmt.Errorf("Seek 百分比不合法：%q", t)
		}
		return -pct, nil // 负数百分比，startDLNAAt 里换算
	}
	var h, m, sec int
	if n, err := fmt.Sscanf(t, "%d:%d:%d", &h, &m, &sec); err == nil && n == 3 {
		return (h*3600 + m*60 + sec) * 1000, nil
	}
	if n, err := fmt.Sscanf(t, "%d:%d", &m, &sec); err == nil && n == 2 {
		return (m*60 + sec) * 1000, nil
	}
	if sec, err := strconv.Atoi(t); err == nil && sec >= 0 {
		return sec * 1000, nil
	}
	return 0, fmt.Errorf("Seek Target=%q 无法解析", t)
}
