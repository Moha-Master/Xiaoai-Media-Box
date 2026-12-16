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
	"strconv"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/live"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// liveRef 是一台音箱当前的直播运行态。nil = 不在直播模式。
//
// 健康机（probeState）的迁移：
//
//	probing   刚起播/刚换线，还没探测
//	healthy   最近一次探测判 live
//	suspect   探测连续判坏 1 次（一次抖动不换线）
//	switching 已发起换线，等新线路的探测
//	halted    探测判 live 但设备 status != 1 → 判定用户主动停 → 停止探测与一切自动动作
//
// 为什么换线触发只看服务端探测、绝不看设备 status：LX05 真机实测（7 轮故障注入）
// 直播态设备只报 {"status":1}、断流后 81 秒不回落、起播当秒就报 1；而 status!=1
// 也可能是用户主动停（面板/语音/崩溃都落 0，无通道可区分）。拿 status!=1 当触发
// 会在用户关掉电视后自作主张重放——产品红线。详见 internal/live/probe.go。
type liveRef struct {
	ch        *live.Channel
	line      int
	url       string
	synthID   int64
	track     netease.Track // 下发用的合成曲目（暂停后恢复时原样重发）
	startedAt time.Time

	// 设备对账结果（liveSync 维护）。直播态真机只报 status，没有 audio_id/进度
	// 可对账（LX05 实测），所以这里只留两个事实：
	//   playing    —— 最近一帧设备真值说它在播（起播时乐观置 true，避免把
	//                 「刚下发还没开始」误判成停播）；
	//   sawPlaying —— 本场直播里**曾经**报过在播。halting 必须依赖它：
	//                 起播失败时 status 也是 0，那种情况要换线（switch 是本意），
	//                 只有「先报过在播、后来又不播」才是用户主动停，不能重放。
	playing    bool
	sawPlaying bool

	// —— 健康机 / 自动换线（写点：liveProbeTick 的探测 goroutine、liveSync；
	//    读点：livePayload / SSE。全部在 liveMu 之内，持锁期间不做网络）——
	probeState    string       // probing|healthy|suspect|switching|halted
	fault         bool         // 故障标记（换线过 / 全部失败 / 已暂停 / halted 时为真）
	faultReason   string       // source_dead|zombie|unreachable|all_lines_failed|halted|""
	lineSwitches  int          // 自动换线次数
	lastSwitchAt  int64        // 最近一次自动换线的 unix 秒；0=从未
	linesTried    []int        // 本轮故障里已经换过、失败过的线路下标（环形选线时跳过）
	badStreak     int          // 对当前线路连续判坏的次数（连续 2 次才换线）
	probeInFlight bool         // 同一 session 同时只允许一个在途探测
	probeDue      time.Time    // 下次探测时间
	backoffUntil  time.Time    // 全部线路失败后的退避截止；期间不再探测
	backoffStep   int          // 退避阶梯档位（30s→1min→2min→5min 封顶）
	lastProbeAt   time.Time    // 最近一次探测完成时间（probe_checked_at）
	lastSeq       live.SeqMemo // 上次探测的序号备忘（zombie 判定用；Seq=-1=尚无）
}

// live 探测状态机的取值（liveRef.probeState）。
const (
	liveProbeProbing   = "probing"
	liveProbeHealthy   = "healthy"
	liveProbeSuspect   = "suspect"
	liveProbeSwitching = "switching"
	liveProbeHalted    = "halted"
)

// liveBackoffSteps 是「全部线路都试过失败」后的退避阶梯，封顶 5 分钟。
// 退避期间不再探测：实测聚合器故障会自报"30 秒内暂停向官方请求"的暂时性限流，
// 探得太勤等于和限流互相加码。
var liveBackoffSteps = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

// liveSwitchSettle 是直播换线/重播前「停旧管线 → 再下发」之间的等待。
// 设备侧换 URL 时旧管线若还占着 ALSA，新管线会 open 失败（ENOMEM）并卡死；
// 0.4 秒足够 ubus 的停播指令落地并释放音频子流，对观感只是短暂静音。
const liveSwitchSettle = 400 * time.Millisecond

// resetProbeLocked 把健康机拨回「刚起播」状态。不清 lineSwitches/lastSwitchAt：
// ResumeLive 复用同一个 ref，自动换线的记账要延续（StartLive 造新 ref，天然归零）。
func (r *liveRef) resetProbeLocked() {
	r.probeState = liveProbeProbing
	r.fault = false
	r.faultReason = ""
	r.badStreak = 0
	r.linesTried = nil
	r.probeInFlight = false
	r.probeDue = time.Now()
	r.backoffUntil = time.Time{}
	r.backoffStep = 0
	r.lastProbeAt = time.Time{}
	r.lastSeq = live.SeqMemo{Seq: -1}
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

	// —— 接管：清除音乐播放态（不做暂停保位那类跨模块状态维护）——
	s.StopHotmode("已切换到电视直播")
	s.clearPendingEdit()
	s.clearStartWait() // 音乐那条起播登记作废，别在直播里触发补发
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
		s.liveMu.Lock()
		if s.live != nil {
			// 换线期间别让探测插进来动旧 ref。
			s.live.probeDue = time.Now().Add(2 * time.Second)
		}
		s.liveMu.Unlock()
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
	if err := s.dev(func() error { return s.player.Play(ctx, url, t) }); err != nil {
		return fmt.Errorf("下发直播失败：%w", err)
	}

	s.liveMu.Lock()
	s.live = &liveRef{
		ch: ch, line: line, url: url, synthID: t.ID, track: t,
		startedAt: time.Now(), playing: true, sawPlaying: false,
		lastSeq: live.SeqMemo{Seq: -1},
	}
	s.live.resetProbeLocked()
	s.liveMu.Unlock()
	// 不走 expectStart：startack 的补发路径是 startCurrent（音乐语义），直播必须另走 liveSync
	log.Printf("[%s] 📺 直播开播：%s（%s / %s，线路 %d/%d）", s.speaker.Name, ch.Name, ch.Sub, ch.Group, line+1, len(ch.Lines))
	s.probeSoon("起播直播")
	return nil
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
		// 我们自己按的暂停：停掉探测与一切自动动作。否则暂停期间源探测照跑，
		// 而恢复判据（设备在播）又恒不成立，会把「暂停」误当成故障。
		s.haltLiveLocked("已暂停（暂停期间不做源探测）")
	}
	s.liveMu.Unlock()
	s.probeSoon("暂停直播")
	return nil
}

// ResumeLive 从最新内容恢复直播：重新下发播放地址让设备回到直播最新进度
// （无界媒体没有"暂停点"这回事），而不是 player.Resume —— 后者可能从暂停时的
// 缓冲位置继续，看起来"落后于直播"。
//
// 地址不用 live.url 快照：签名线路的 URL 带 client_ip 与时间戳，长时间暂停后
// 旧地址多半已失效。用 Key 回查最新 Channel 拿当前线路的新地址；回查不到
// （订阅刚刷新、频道改名换 Key）才退回旧快照地址并记日志。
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
	if ch, ok := s.app.liveChannelByKey(key); ok && line >= 0 && line < len(ch.Lines) {
		url = ch.Lines[line].URL
	} else {
		log.Printf("[%s] ⚠️ 恢复直播回查频道失败，退回旧地址（可能已过期）", s.speaker.Name)
	}
	if err := s.dev(func() error { return s.player.Play(ctx, url, t) }); err != nil {
		return err
	}
	s.liveMu.Lock()
	if s.live == ref {
		ref.playing = true
		ref.url = url
		// 清 halted（用户显式动作）；健康机拨回 probing，探测重新开始
		ref.resetProbeLocked()
	}
	s.liveMu.Unlock()
	s.probeSoon("恢复直播")
	return nil
}

// liveSync 是直播模式的「设备真值对账」，由调度器在拿到新一帧设备状态时调用。
//
// 直播态真机只回 {"status":1,...}（LX05 七轮故障注入实测：无 audio_id/position/
// duration），没有任何对账依据可言，所以这里只记录「设备最近一帧说它在播」。
// 该事实仅用于 halted 判定：探测判 live 但设备已不在播 → 用户主动停，自动动作
// 全停。status != 1 绝不参与换线触发——面板键/语音/崩溃都落 0，区分不了
// 「用户停」和「故障」，误判会让服务在用户关掉电视后自作主张重放。
func (s *Session) liveSync(st player.DeviceStatus) {
	s.liveMu.Lock()
	if ref := s.live; ref != nil {
		ref.playing = st.Playing()
		if ref.playing {
			ref.sawPlaying = true
		}
	}
	s.liveMu.Unlock()
}

// haltLiveLocked 进入 halted：停止探测与一切自动动作（调用方须持 liveMu）。
func (s *Session) haltLiveLocked(why string) {
	ref := s.live
	if ref == nil || ref.probeState == liveProbeHalted {
		return
	}
	ref.probeState = liveProbeHalted
	ref.fault = true
	ref.faultReason = "halted"
	ref.probeInFlight = false
	log.Printf("[%s] 📺 直播自动动作停止：%s", s.speaker.Name, why)
}

// ---------- 源探测与自动换线 ----------

// liveFaultReason 把探测结论映射成对外的 fault_reason。
func liveFaultReason(v live.Verdict) string {
	switch v {
	case live.VerdictDead:
		return "source_dead"
	case live.VerdictZombie:
		return "zombie"
	case live.VerdictUnreach:
		return "unreachable"
	}
	return ""
}

// liveProbeInterval 取探测间隔（live 配置块热生效：读原子快照而不是 a.cfg）。
func (a *App) liveProbeInterval() time.Duration {
	if k := a.liveKnobs.Load(); k != nil && k.probe > 0 {
		return k.probe
	}
	return time.Duration(config.DefaultLiveProbeSeconds) * time.Second
}

// liveAutoSwitch 取自动换线开关（热生效，同上）。
func (a *App) liveAutoSwitch() bool {
	if k := a.liveKnobs.Load(); k != nil {
		return k.autoSwitch
	}
	return true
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

// pickLiveLine 环形选下一条线路：从 from+1 起遍历，跳过本轮 tried 过的与当前
// 正在失败的线路。全部试过 → ok=false（调用方清空 tried 回到第 1 条并进入退避）。
func pickLiveLine(n, from int, tried []int) (int, bool) {
	if n <= 0 {
		return -1, false
	}
	if from < 0 || from >= n {
		from = 0
	}
	skip := make(map[int]bool, len(tried)+1)
	skip[from] = true // 当前线路就是坏的那个，绝不能再选中它自己
	for _, v := range tried {
		if v >= 0 && v < n {
			skip[v] = true
		}
	}
	for k := 1; k <= n; k++ {
		c := (from + k) % n
		if !skip[c] {
			return c, true
		}
	}
	return -1, false
}

// liveProbeTick 由调度器每 500ms 调一次：到期且没有在途探测时，起一个 goroutine
// 去探测源站。网络 I/O 全在锁外——探测结果经 liveApplyProbe 写回。
func (s *Session) liveProbeTick() {
	s.liveMu.Lock()
	ref := s.live
	if ref == nil || ref.probeInFlight || ref.probeState == liveProbeHalted {
		s.liveMu.Unlock()
		return
	}
	now := time.Now()
	if now.Before(ref.backoffUntil) || now.Before(ref.probeDue) {
		s.liveMu.Unlock()
		return
	}
	key := ref.ch.Key
	line := ref.line
	prev := ref.lastSeq
	ref.probeInFlight = true
	s.liveMu.Unlock()

	go s.liveProbeRun(key, line, prev)
}

// liveProbeRun 锁外执行：回查 Channel → 探测当前线路 → 写回结果。
// 全程不持 liveMu（探测是网络 I/O，不得阻塞 500ms 调度器）。
func (s *Session) liveProbeRun(key string, line int, prev live.SeqMemo) {
	ch, ok := s.app.liveChannelByKey(key)
	if !ok {
		s.liveMu.Lock()
		// 订阅刚刷新 / 频道改名换 Key：旧频道已无从探测，halted 交给用户处置
		if ref := s.live; ref != nil && ref.ch.Key == key {
			s.haltLiveLocked("频道已不在订阅快照里（订阅刷新或频道改名），请重新起播")
		} else if ref := s.live; ref != nil {
			ref.probeInFlight = false
		}
		s.liveMu.Unlock()
		return
	}
	if line < 0 || line >= len(ch.Lines) {
		if len(ch.Lines) == 0 {
			s.liveMu.Lock()
			if ref := s.live; ref != nil && ref.ch.Key == key {
				s.haltLiveLocked("频道快照里没有线路")
			} else if ref := s.live; ref != nil {
				ref.probeInFlight = false
			}
			s.liveMu.Unlock()
			return
		}
		line = 0
	}
	url := ch.Lines[line].URL

	ctx, cancel := context.WithTimeout(context.Background(), probeCtxTimeout)
	defer cancel()
	res, memo := liveProber.Probe(ctx, url, prev)
	s.liveApplyProbe(key, line, ch, res, memo)
}

// liveProber 是无状态探测器（http.Client 并发安全），全局共用一份以复用连接。
var liveProber = live.NewProber()

// probeCtxTimeout 包住单次探测的兜底超时（探测器自身超时 8s，这里再加余量）。
const probeCtxTimeout = 12 * time.Second

// liveApplyProbe 把探测结论写回健康机。锁内只做状态迁移；换线动作（StartLive，
// 要走设备通道）在锁外执行。
func (s *Session) liveApplyProbe(key string, line int, ch *live.Channel, res live.ProbeResult, memo live.SeqMemo) {
	now := time.Now()
	s.liveMu.Lock()
	ref := s.live
	if ref == nil || ref.ch.Key != key {
		s.liveMu.Unlock()
		return // 期间已退出直播或换了频道：这帧结果作废
	}
	ref.probeInFlight = false
	ref.lastProbeAt = now
	ref.probeDue = now.Add(s.app.liveProbeInterval())

	// 设备「先报过在播、现在又不播」有两种可能：用户主动停（面板键/语音/关电视），
	// 或者断流把播放器打停了（订阅源重启、CDN 短暂 403 等）。
	// **只有源探测健康时才敢归因成用户停手**；源也坏的时候继续走下面的判坏→换线→
	// 重播逻辑，否则「源短暂故障 → 设备停 → 源恢复」会永久卡在 halted（2026-12-04
	// 实测：IPTV 订阅源重启把设备打停，10 分钟后才发现，退避根本没机会跑）。
	// 代价是极小概率「用户关电视时源正好也坏」会重播一次；这是为了自动恢复做的取舍。
	// 注意必须用 sawPlaying：起播失败时 status 也是 0，那种情况正是要换线的时候。
	if ref.sawPlaying && !ref.playing {
		if res.Verdict == live.VerdictLive {
			s.haltLiveLocked(fmt.Sprintf("设备曾报在播、现在已停（status!=1），判定用户主动停止（%s）", res.Reason))
			s.liveMu.Unlock()
			return
		}
		log.Printf("[%s] 📺 设备已停但源也判坏（%s），按断流处理，继续换线/重播",
			s.speaker.Name, res.Reason)
	}

	if res.Verdict == live.VerdictLive {
		ref.lastSeq = memo
		ref.badStreak = 0
		ref.backoffStep = 0
		ref.backoffUntil = time.Time{}
		ref.probeState = liveProbeHealthy
		// 源已恢复：故障标记必须跟着作废，否则红标会永久挂在正常播放的频道上
		// （同「失败结论跟着当前曲作废」那条约定）。lineSwitches 作为历史保留。
		ref.fault = false
		ref.faultReason = ""
		ref.linesTried = nil
		s.liveMu.Unlock()
		return
	}

	// 判坏：dead / zombie / unreach
	ref.badStreak++
	reason := liveFaultReason(res.Verdict)
	log.Printf("[%s] 📺 直播源探测判坏（第 %d 次）：%s 线路 %d/%d verdict=%s（%s）",
		s.speaker.Name, ref.badStreak, ch.Name, line+1, len(ch.Lines), res.Verdict, res.Reason)
	// 只记录故障；换线要等对同一线路连续 2 次判坏（一次抖动不切），且总开关
	// 关闭时只探测+记录、永不换线。
	if ref.badStreak < 2 || !s.app.liveAutoSwitch() {
		ref.probeState = liveProbeSuspect
		ref.fault = true
		ref.faultReason = reason
		s.liveMu.Unlock()
		return
	}

	from := ref.line
	tried := append([]int(nil), ref.linesTried...)
	ref.probeState = liveProbeSwitching
	ref.fault = true
	ref.faultReason = reason
	s.liveMu.Unlock()

	s.liveSwitchLine(key, from, tried, ch, reason)
}

// liveSwitchLine 执行一次自动换线（调用方不持 liveMu）。决策需要的计数在成功后
// 搬进 StartLive 造出的新 liveRef。
func (s *Session) liveSwitchLine(key string, from int, tried []int, ch *live.Channel, reason string) {
	n := len(ch.Lines)
	to, ok := pickLiveLine(n, from, tried)
	fullRound := !ok
	if fullRound {
		to = 0 // 全部失败：清空 tried 回到第 1 条继续
	}
	log.Printf("[%s] 📺 直播自动换线：%s 第 %d/%d 条 → 第 %d 条（%s）",
		s.speaker.Name, ch.Name, from+1, n, to+1, reason)

	// lineSwitches / backoffStep 等计数活在新旧两个 liveRef 上：StartLive 会造新 ref，
	// 必须先把旧值带过来，否则计数每换一次线就归零一次。
	s.liveMu.Lock()
	prevSwitches, prevStep := 0, 0
	if old := s.live; old != nil && old.ch.Key == key {
		prevSwitches, prevStep = old.lineSwitches, old.backoffStep
	}
	s.liveMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.StartLive(ctx, ch, to); err != nil {
		log.Printf("[%s] 📺 自动换线失败（第 %d → 第 %d 条）：%v", s.speaker.Name, from+1, to+1, err)
		s.liveMu.Lock()
		if ref := s.live; ref != nil && ref.ch.Key == key {
			// 不 halted：下一轮探测继续试。恢复 suspect 并补回 tried 记账。
			ref.probeState = liveProbeSuspect
			ref.fault = true
			ref.faultReason = reason
			ref.linesTried = append(tried, from)
			ref.probeDue = time.Now().Add(s.app.liveProbeInterval())
		}
		s.liveMu.Unlock()
		return
	}

	switchAt := time.Now().Unix()
	s.liveMu.Lock()
	ref := s.live
	if ref != nil && ref.ch.Key == key {
		ref.probeState = liveProbeSwitching // probing 的重置发生在 StartLive，这里保留换线语义
		ref.fault = true
		ref.faultReason = reason
		ref.lineSwitches = prevSwitches + 1
		ref.lastSwitchAt = switchAt
		ref.backoffStep = prevStep // StartLive 重置过，先带回来；fullRound 再 +1
		if fullRound {
			// 环形一圈全部失败：退避阶梯 +1（封顶），期间不再探测
			ref.linesTried = nil
			ref.backoffStep++
			if ref.backoffStep > len(liveBackoffSteps) {
				ref.backoffStep = len(liveBackoffSteps)
			}
			wait := liveBackoffSteps[ref.backoffStep-1]
			ref.backoffUntil = time.Now().Add(wait)
			ref.probeDue = ref.backoffUntil
			ref.faultReason = "all_lines_failed"
			log.Printf("[%s] 📺 %s 全部 %d 条线路都失败，回到第 1 条，退避 %s 后继续",
				s.speaker.Name, ch.Name, n, wait)
		} else {
			ref.linesTried = append(tried, from)
		}
	}
	s.liveMu.Unlock()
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
		var checkedAt int64
		if !ref.lastProbeAt.IsZero() {
			checkedAt = ref.lastProbeAt.Unix()
		}
		out = map[string]any{
			"key":              ref.ch.Key,
			"name":             ref.ch.Name,
			"group":            ref.ch.Group,
			"sub":              ref.ch.Sub,
			"logo":             ref.ch.Logo(),
			"line":             ref.line,
			"lines":            len(ref.ch.Lines),
			"started_at":       ref.startedAt.Unix(),
			"playing":          ref.playing,
			"fault":            ref.fault,
			"fault_reason":     ref.faultReason,
			"line_switches":    ref.lineSwitches,
			"last_switch_at":   ref.lastSwitchAt,
			"probe_state":      ref.probeState,
			"probe_checked_at": checkedAt,
			"lines_tried":      tried,
			"display":          display,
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
	// 探测间隔与自动换线开关改完即生效（原子快照，运行期不写 a.cfg）。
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
