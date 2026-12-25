package app

import (
	"context"
	"fmt"
	"io"
	"log"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/xiaomi"
)

// Session 是一台音箱的完整运行态：独立队列、播放器、探针、音量与推进器。
// App 只保留全局共享的东西（netease/cookie、直链缓存、红心/歌词缓存、SSE hub）。
type Session struct {
	app     *App
	speaker config.SpeakerConfig
	player  player.Player
	q       *queue.Queue

	// 设备状态回读
	probe           player.StatusProbe
	probeCloser     io.Closer // 跨源探测独立建的播放器（SSH）要单独关
	probeEvery      time.Duration
	probeTimeout    time.Duration // 单次探测超时（固定值，不随稳态间隔膨胀）
	device          deviceTracker
	deviceErrLogged string
	endedID         atomic.Int64
	// lastOwnID：最近一次**被自有队列认领过**的设备 audio_id（见 syncWithDevice /
	// syncExternal）。它是「外部内容」判据的反向证据：原厂机 `/api/stop` 之后
	// `player_play_operation stop` 只回 code 0，状态可以长期停在 2、`play_song_detail`
	// 整段残留（2026-12-08 bedroom 实测，位置冻结不动），而服务端已经把权威队列清空——
	// 此时那枚 id 会同时满足「陌生 id + status≠0」，被误报成「未知内容」抢占。
	// 记住它就不再把自己的残留当成别人。
	lastOwnID   atomic.Int64
	expectID    int64
	expectUntil time.Time
	lastDevGen  uint64 // 已经同步过的设备数据代次

	// 主动探测：操作后 / 预计播完时立刻拉一次
	probeMu      sync.Mutex
	probePending atomic.Bool
	endProbeID   int64
	endProbeAt   time.Time

	// 设备可达性。poll 与 push 共用同一套结论：
	//   - push：静默超过阈值；
	//   - poll / 长连接：连续 probeFailThreshold 次"拿不到状态"的探测失败。
	// unreachable 期间整个播放器冻结：进度停在 frozenPosMs，对外一律报"未知"。
	pushTim    pushTiming   // 由配置推出来的推送节奏与静默阈值
	lastPushAt atomic.Int64 // 上次拿到设备数据的 Unix 秒（拉取 / 推送都记）
	// seek 冻结：跳转后把 DLNA 显示位置钉在目标值，直到设备报出比冻结时刻
	// 更新的一帧（设备引擎重启要几秒，远拖整管线重启要几十秒，期间旧位置
	// 不可信）。见 dlnaStatus / setSeekFreeze。
	seekFreezeAt  atomic.Int64 // 冻结时刻（Unix 纳秒）；0 = 未冻结
	seekFreezePos atomic.Int64 // 冻结的显示位置（毫秒）
	// castBusy：有投屏起播 / seek 重启正在进行（startDLNAAtLocked 未返回）。
	// 期间旧流的残留帧不得解除 seek 冻结（见 dlnaStatus 的三重条件）。
	castBusy atomic.Bool
	// dlnaStartMu 串行化投屏起播、seek 重启与停止：防止前一个重启未提交时
	// 第二个 Seek 再进管线启动——两个 Start 会互杀流，先者报错 → SOAP fault
	// → 控制点轮询循环永久冻结（B站实测行为）。
	dlnaStartMu sync.Mutex
	unreachable atomic.Bool
	frozenPosMs atomic.Int64
	// 连续探测失败计数（传输类 + 命令类；空状态/鉴权除外）。healthMu 与 poll.mu
	// 分开，锁序固定 healthMu → poll.mu（noteProbeResult 里先释放 healthMu 再 markUnstable）。
	healthMu   sync.Mutex
	failStreak int
	liveReason string

	// 起播对账的能力位（见 startack.go）：这台设备的状态回读**至少报过一次进度**
	// （position>0 或 duration>0）。一次都没见过，就说明这条通道给不了判据
	// （原厂机 + 云端通道的 player_get_play_status 常见如此），起播确认自动退让，
	// 绝不拿"我们看不见的东西"去判用户失败。
	devProgressSeen atomic.Bool
	ackSkipped      atomic.Bool
	// devEmpty：设备引擎里**已经没有内容**的最新证据（空闲帧：无曲目 + 已停）。
	// 暂停态正常时设备会继续报 audio_id（status=2 残留），报 0 就是引擎被清空了
	// （mediaplayer 被 OOM 杀掉重启、整机重启）。暂停期间发生时服务端毫无察觉，
	// 等用户点 resume 走普通 Resume 只会是对空引擎的空操作——必须改走重推。
	// 拿到任何非 0 曲目、成功起播/推窗、stop 时清除。
	devEmpty atomic.Bool
	// 设备主动拉取能力位（window_pull）。读不到该字段时保持 false → 服务端推窗；
	// true 时服务端不再做“窗口续推”，只在用户动作下发整窗，之后由设备来拉。
	devWindowPull atomic.Bool

	// seek 的异步复核：探针不可用（push）时没法同步回读，改成
	// "下发即返回 + 下一帧真值上校验 + 最多重试一次"，见 verifyPendingSeek。
	seekMu   sync.Mutex
	pendSeek *pendingSeek

	// 回读节奏（稳定态 / 不稳定态，见 poll.go）
	pol      pollPolicy
	poll     pollState
	wakePoll chan struct{}

	// SSE 推送用的上一次变化签名
	lastSig   string
	lastLyric string

	// 生命周期控制
	ctx    context.Context
	cancel context.CancelFunc

	// 整窗模式（窗口边界字段挪到 hotMu 那组里，见下面）
	windowMode bool

	// 无限心动（续杯）状态，见 hotmode.go
	// hotMu 同时护住下面这组窗口字段（winFrom/pushedTo/winAdvanced/winLen/winIDs/stopReason），
	// 落盘要一次读全它们，见 state.go。
	hotMu         sync.Mutex
	hotOn         bool
	hotPID        string
	hotGen        int
	hotFails      int
	hotPushed     int
	hotStopReason string
	hotBusy       bool
	hotLastTry    time.Time
	winFrom       int     // 当前窗口在队列里的起始下标（检测“绕回窗口开头”用）
	pushedTo      int     // 当前窗口最后一首在队列里的下标（无限心动在这里续杯）
	winAdvanced   bool    // 本窗是否已经离开过第一首
	winLen        int     // 上次推窗的曲目数（restock 判定：推窗后队列有没有长出来）
	winIDs        []int64 // 最近给出去的那一批曲目 id（**含顺序**），设备拉取按它定位

	// pullMu 串行化单台音箱的窗口拉取：同一 after 并发到达时只会算出一批，
	// 否则两次请求都会把不同批次追加进 winIDs，幂等契约就破了。
	// 注意它只护“一次拉取的计算过程”，winIDs 本身仍由 hotMu 护住。
	pullMu sync.Mutex

	// 播放队列持久化，见 state.go
	// stMu 护住下面三个字段：写点在调度器（落盘），读点在 HTTP/SSE（persistInfo）。
	stMu       sync.Mutex
	stSig      string    // 上次落盘内容的签名，用来判断“值不值得再写一次”
	stSavedAt  time.Time // 上次真正写盘的时间
	stHadQueue bool      // 是否曾经有过队列（避免给闲置音箱造空快照文件）
	lastRepush time.Time

	// 队列编辑（删除/重排）后的待同步标记。
	// 暂停时改队列不能立刻推窗（推窗会出声），所以记下位置，等 resume 时
	// 一次性重推窗口并跳回原进度，见 queue_edit.go。
	qEditMu  sync.Mutex
	pendEdit bool
	pendPos  int

	// 惰性窗口：编辑只改权威队列，不立刻推设备。
	//   - 推送模式：当前曲临近播完时换窗（新窗从下一首开始，当前曲不会被重播）；
	//   - 轮询模式：等设备自己换歌后再重推（回读太慢，不冒险截当前曲尾巴）。
	// 换窗基准一律取“此刻的当前曲”，见 applyDirtyWindow。
	winMu    sync.Mutex
	winDirty bool

	// 播放日志（写回网易云最近播放/听歌排行），见 scrobble.go
	tracker playTracker

	// 起播确认（见 startack.go）：ackMu 护住 pendStart / startFault。
	// 写点在下发（HTTP handler / 调度器）与设备真值（syncWithDevice），读点在
	// 状态快照与 SSE（另一条 goroutine），所以必须上锁。
	ackMu      sync.Mutex
	pendStart  *pendingStart
	startFault *startFault

	// 音量
	// volApplyMu 串行化「真正下发给设备」的音量操作：ssh 播放器每次操作新建
	// 一条连接，并发拖动滑块会让设备 sshd 直接 reset（实测 12 并发挂 7 个）。
	// 它只包住 player.Volume 调用，不参与状态读写，避免和 volMu 形成锁序问题。
	// 获取顺序固定为 volApplyMu → volMu。
	volApplyMu sync.Mutex
	volMu      sync.Mutex
	volume     int
	muted      bool
	mutePrev   int

	// 音量 / 进度的批次合并（见 coalesce.go 与 control_coalesce.go）。
	// HTTP 侧的高频拖动先入这里，按时间窗口聚拢后只下发最新目标。
	// 直接调 SetVolume / Seek 的路径（DLNA 控制、内部恢复进度、测试）保持同步。
	coalesceOnce sync.Once
	volDeltaMu   sync.Mutex
	volQ         coalescer[int]
	seekQ        coalescer[int]

	// 设备命令的顺序性：seek 的「下发 + 回读确认」必须整段串行（只锁单次
	// player 调用无法防止两次 seek 的确认步骤互相看到对方的位置）；next/prev
	// 也要串行，否则连点时队列移动会交错。锁序：transportMu → seekApplyMu → 播放器。
	transportMu sync.Mutex
	seekApplyMu sync.Mutex

	// 设备命令网关（docs/COMMAND-GATEWAY.md）：play/next/prev/jump/直播起播
	// 先在这里按 60ms 窗口合并，再由 worker 执行一次重路径。execMu 把批次与
	// pause/resume/stop/seek 等轻命令串起来；intentApplied 是已执行批次的最大
	// 意图序号，随状态下发供前端做乐观显示的对账。
	execMu        sync.Mutex
	intentApplied atomic.Uint64
	intents       intentQueue

	// 电视直播（见 live.go）。liveMu 护住 live：写点在 HTTP handler 与调度器
	// （liveSync），读点在状态快照/SSE。live != nil = 这台音箱当前归直播管，
	// 音乐调度（推进/心动/歌词/scrobble/设备对账）整体让位。
	liveMu sync.Mutex
	live   *liveRef

	// DLNA 投屏（见 dlna.go）。cast != nil = 这台音箱当前归投屏管，
	// 与 live 一样让音乐调度整体旁路；castMu 护住它的读改写。
	castMu sync.Mutex
	cast   *castRef

	// 外部内容 / 未知内容（见 external.go）
	// extMu 护住 ext：写点在 syncExternal（调度器），读点在状态快照/SSE。
	extMu sync.Mutex
	ext   *ExternalState

	// TTS 覆盖层闸门（见 overlay.go）：覆盖层期间音乐推进/写回/对账整体
	// 冻结，队列真值不改一个字。overlayMu 护住下面五个字段：写点在
	// PlayTTS（HTTP goroutine）与 consumeDeviceFrame（调度器），读点在
	// 调度器/视图/状态签名。
	overlayMu    sync.Mutex
	overlayOn    bool
	overlaySince time.Time
	overlayUntil time.Time
	overlayPos   int64 // 覆盖层开始时的队列位置（对外视图冻结用）

	// 闹钟音量：独立于播放音量，走云端 MiNA 的 alarm.* ubus 方法
	alarm      xiaomi.AlarmVolumeController
	alarmMu    sync.Mutex
	alarmVol   int
	alarmKnown bool
	alarmAt    time.Time
	alarmErr   string
	// 连续读取失败次数（受 alarmMu 保护），只决定读取节奏，不碰状态权威。
	alarmFailStreak int
}

func newSession(a *App, sp config.SpeakerConfig) (*Session, error) {
	p, err := newPlayer(sp, a.cfg.Xiaomi, a.sshCreds)
	if err != nil {
		return nil, err
	}
	loop, _ := queue.ParseLoop(a.cfg.Loop)
	s := &Session{
		app:     a,
		speaker: sp,
		player:  p,
		q:       queue.NewQueue(loop),
		volume:  30,
	}
	s.intents.s = s
	s.q.SetShuffle(queue.WantsShuffle(a.cfg.Loop))
	s.pushTim = pushTimingFromConfig(sp)
	// 单次探测超时固定：老实现用 probeEvery+4s（稳态 60s → 64s），一次挂起的探测
	// 会把"连续 3 次失败判离线"拖成几分钟。ssh 常驻后一次状态查询只要几十毫秒。
	s.probeTimeout = 8 * time.Second
	if sp.StatusMode == "cloud" {
		s.probeTimeout = 12 * time.Second
	} else {
		s.probeTimeout = 6 * time.Second
	}
	if sp.StatusMode == "push" {
		// 推送模式：不设 probe（永不发起拉取），新鲜度用静默阈值表达，见 deviceFresh
		s.probeEvery = s.pushTim.offline
	} else if sp.StatusMode != "" && sp.StatusMode != "none" && sp.StatusPoll >= 0 {
		probe, closer, err := newProbe(a, sp, p)
		if err != nil {
			return nil, err
		}
		if probe != nil {
			s.initPoll()
			s.probe = probe
			s.probeCloser = closer
			if sp.StatusPoll > 0 {
				s.probeEvery = time.Duration(sp.StatusPoll) * time.Second
			} else {
				s.probeEvery = 5 * time.Second // 0 按 5 秒；要关掉写 -1
			}
		}
	}
	if _, ok := p.(player.WindowPlayer); ok && (sp.UseWindow == nil || *sp.UseWindow) {
		s.windowMode = true
	}
	s.pushedTo = -1
	s.winFrom = -1
	// 闹钟音量始终走云端（remote/ubus），与 control=ssh/cloud 无关：
	// 这样不依赖 SSH，原厂机和定制机行为一致。
	if sp.DeviceID != "" && a.cloud != nil {
		s.alarm = xiaomi.NewAlarm(a.cloud, sp.DeviceID)
	}
	var reportPlay func(netease.PlayReport)
	if a.scrobbleCh != nil {
		reportPlay = a.enqueueScrobble
	}
	s.tracker = newPlayTracker(a.cfg, reportPlay)
	// noop 播放器不碰设备，也就没有真实播放：位置只是服务端本地插值，
	// 拿它统计会给网易云刷出「播了 29 秒」的假记录（2026-12-02 早上 bedroom
	// 因旧版自动降级成 noop，一小时内误写 75 条）。直接关掉上报。
	if player.IsNoop(p) {
		s.tracker.enabled = false
		log.Printf("[%s] noop 播放器：不写回网易云播放记录（没有真实播放）", sp.Name)
	}
	// 上次的队列/进度/心动/音量从这里回来（此时还没有任何 goroutine，改状态是安全的）
	s.loadState()
	return s, nil
}

// start 启动 Session 的后台调度、探针与闹钟轮询任务。
func (s *Session) start(parent context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	s.ctx, s.cancel = context.WithCancel(parent)
	go s.runPoll(s.ctx)
	go s.runScheduler(s.ctx)
	go s.runAlarmPoll(s.ctx)
	// 长连接（SSH）断开时立即安排一次探测/重拨；没有这个接口的播放器（cloud/noop）
	// 走"探测失败计数"那条路。
	if tm, ok := s.player.(player.TransportMonitor); ok {
		go s.watchTransport(tm.Down())
	}
}

// stop 优雅关闭 Session（取消 context，触发队列快照落盘与播放记录结算）。
func (s *Session) stop() {
	s.exitDLNA("音箱停止")
	if s.cancel != nil {
		s.cancel()
	}
	// 常驻连接必须显式关闭：热重载/热删音箱时否则会漏掉心跳 goroutine 和 fd。
	if c, ok := s.player.(interface{ Close() error }); ok {
		_ = c.Close()
	}
	if s.probeCloser != nil {
		_ = s.probeCloser.Close()
	}
}

// updateTrackerConfig 动态更新写回上报开关与门槛。
func (s *Session) updateTrackerConfig(cfg config.Config) {
	if player.IsNoop(s.player) {
		s.tracker.enabled = false
		return
	}
	minSec := cfg.ScrobbleMinSeconds
	if minSec <= 0 {
		minSec = config.DefaultScrobbleMinSeconds
	}
	s.tracker.minMs = minSec * 1000
	s.tracker.quality = cfg.Quality
	s.tracker.enabled = cfg.ScrobbleEnabled() && s.tracker.report != nil
	if !s.tracker.enabled && s.tracker.cur != nil {
		s.tracker.cur = nil // 关闭时清空当前播放片刻，避免打开后误报旧片刻
	}
}

// speakerNeedsSessionRecreate 比较新老配置，判断音箱是否需要重建底层播放器与通道。
func speakerNeedsSessionRecreate(oldSp, newSp config.SpeakerConfig) bool {
	if !strings.EqualFold(oldSp.Control, newSp.Control) {
		return true
	}
	if !strings.EqualFold(oldSp.Runtime, newSp.Runtime) {
		return true
	}
	if !strings.EqualFold(oldSp.StatusMode, newSp.StatusMode) {
		return true
	}
	if oldSp.SSHHost != newSp.SSHHost || oldSp.SSHUser != newSp.SSHUser {
		return true
	}
	if oldSp.DeviceID != newSp.DeviceID {
		return true
	}
	if oldSp.Media != newSp.Media {
		return true
	}
	if (oldSp.UseWindow == nil) != (newSp.UseWindow == nil) ||
		(oldSp.UseWindow != nil && newSp.UseWindow != nil && *oldSp.UseWindow != *newSp.UseWindow) {
		return true
	}
	if oldSp.StatusPoll != newSp.StatusPoll || oldSp.PollBurst != newSp.PollBurst || oldSp.PollRounds != newSp.PollRounds {
		return true
	}
	if oldSp.ReportInterval != newSp.ReportInterval || oldSp.ReportHBPlay != newSp.ReportHBPlay ||
		oldSp.ReportHBIdle != newSp.ReportHBIdle || oldSp.ReportSeekToleranceMs != newSp.ReportSeekToleranceMs {
		return true
	}
	return false
}

// ---------- 播放控制 ----------

// startCurrent 解析当前曲并把 URL 推给设备。解析失败的曲目直接跳过。
func (s *Session) startCurrent(ctx context.Context) error {
	// 任何音乐起播都覆盖直播与外部内容：清掉 live 与 ext 标记，随后的 Play 会顶掉设备上的播放流。
	// （用户约定：不做「多内容各存一份状态」，直接覆盖，简单且稳。）
	s.exitDLNA("音乐起播")
	s.exitLive("音乐起播")
	s.clearExternal()
	// 覆盖层闸门一并解除：设备侧 start_current 同样会 overlay_cancel（丢弃
	// stash、不恢复），两边保持一致；万一设备没丢（同曲重推不打断），下一帧
	// overlay=1 也会把闸门重新置上。
	s.clearOverlay("音乐起播")
	s.clearPendingEdit()
	s.devEmpty.Store(false) // 重新下发：设备引擎即将有内容
	if s.windowMode {
		if wp, ok := s.player.(player.WindowPlayer); ok {
			return s.pushWindow(ctx, wp)
		}
	}
	for i := 0; i < 8; i++ {
		t, idx, ok := s.q.Current()
		if !ok {
			return fmt.Errorf("队列为空")
		}
		if _, err := s.app.resolve(t.ID); err != nil {
			log.Printf("[%s] 跳过 [%d/%d] %s：%v", s.speaker.Name, idx+1, s.q.Len(), t.Label(), err)
			if _, _, ok := s.q.Move(1, false); !ok {
				return err
			}
			continue
		}
		if err := s.dev(func() error { return s.player.Play(ctx, s.app.deviceURL(t.ID), t) }); err != nil {
			return err
		}
		s.q.MarkPlaying()
		s.endedID.Store(0)
		s.expectID = t.ID
		s.expectUntil = time.Now().Add(6 * time.Second)
		s.expectStart(t.ID, t.Label())
		log.Printf("[%s] ▶ [%d/%d] %s", s.speaker.Name, idx+1, s.q.Len(), t.Label())
		s.probeSoon("下发单曲")
		return nil
	}
	return fmt.Errorf("连续 8 首都无法播放，停止")
}

func (s *Session) next(ctx context.Context) error {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	s.clearPendingEdit()
	// 切歌会顶掉覆盖层（设备侧 start_current → overlay_cancel），闸门同步解除。
	s.clearOverlay("切歌")
	if s.windowMode {
		if s.windowDirtyState() {
			// 设备窗口是编辑前的旧列表：不能走设备 next（会掉进旧窗口的下一首），
			// 按权威队列推进后重推新窗。
			if _, _, ok := s.q.Move(1, false); !ok {
				return s.stopAtEnd()
			}
			return s.startCurrent(ctx)
		}
		if s.q.Shuffle() || s.q.Loop() != queue.LoopList {
			// 随机 / 单曲 / 不循环：设备窗口里的“下一首”不一定就是队列的下一首，
			// 本地移动后重推整窗最可靠。
			if _, _, ok := s.q.Move(1, false); !ok {
				return s.stopAtEnd()
			}
			return s.startCurrent(ctx)
		}
		if err := s.dev(func() error { return s.player.Next(ctx) }); err != nil {
			return err
		}
		if _, _, ok := s.q.Move(1, false); !ok {
			return s.stopAtEnd()
		}
		s.q.MarkPlaying()
		s.probeSoon("下一首")
		return nil
	}
	if _, _, ok := s.q.Move(1, false); !ok {
		return s.stopAtEnd()
	}
	return s.startCurrent(ctx)
}

func (s *Session) prev(ctx context.Context) error {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	s.clearPendingEdit()
	// 同 next：切歌顶掉覆盖层。
	s.clearOverlay("切歌")
	if s.windowMode {
		if s.windowDirtyState() {
			// 同 next：窗口是旧的，先按权威队列移动再重推。
			s.q.Move(-1, false)
			return s.startCurrent(ctx)
		}
		if s.q.Shuffle() || s.q.Loop() != queue.LoopList {
			s.q.Move(-1, false)
			return s.startCurrent(ctx)
		}
		if err := s.dev(func() error { return s.player.Prev(ctx) }); err != nil {
			return err
		}
		s.q.Move(-1, false)
		s.q.MarkPlaying()
		s.probeSoon("上一首")
		return nil
	}
	s.q.Move(-1, false)
	return s.startCurrent(ctx)
}

// stopAtEnd 处理“不循环时队列走到头”：停下播放器但保留队列。
func (s *Session) stopAtEnd() error {
	log.Printf("[%s] ⏹ 队列已到末尾（不循环），停止播放", s.speaker.Name)
	if s.player != nil {
		if err := s.dev(func() error { return s.player.Stop(context.Background()) }); err != nil {
			log.Printf("[%s] 停止播放器失败：%v", s.speaker.Name, err)
		}
	}
	s.q.MarkPaused()
	s.probeSoon("队列到末尾")
	return nil
}

// pushWindow 把一整段队列推给设备（player_play_music 的 musics 形式）。
//
// 随机模式下窗口本身就是洗牌后的顺序——设备按窗口顺序播，
// 服务端的队列下标靠回读的 global_id 对齐（syncWithDevice），所以不用改设备侧。
func (s *Session) pushWindow(ctx context.Context, wp player.WindowPlayer) error {
	tracks := s.q.Snapshot()
	if len(tracks) == 0 {
		return fmt.Errorf("队列为空")
	}
	idx := s.q.Index()
	size := s.app.cfg.Window
	if size <= 0 || size > len(tracks) {
		size = len(tracks)
	}
	order := make([]int, 0, size)
	switch {
	case s.q.Loop() == queue.LoopSingle:
		// 单曲循环：窗口只放当前这一首，设备 LoopSequence 自然就是原地重放，
		// 服务端回读的 global_id 也永远对得上。
		order = append(order, idx)
	case s.q.Shuffle():
		order = append(order, idx)
		pool := make([]int, 0, len(tracks)-1)
		for i := range tracks {
			if i != idx {
				pool = append(pool, i)
			}
		}
		rand.Shuffle(len(pool), func(a, b int) { pool[a], pool[b] = pool[b], pool[a] })
		order = append(order, pool...)
		if len(order) > size {
			order = order[:size]
		}
	default:
		for i := 0; i < size; i++ {
			n := idx + i
			if s.q.Loop() == queue.LoopNone {
				if n >= len(tracks) {
					break // 不循环：窗口到队尾就截断，让设备自然停
				}
			} else {
				n = queue.Wrap(n, len(tracks))
			}
			order = append(order, n)
		}
	}
	orderTracks := make([]netease.Track, 0, len(order))
	for _, n := range order {
		orderTracks = append(orderTracks, tracks[n])
	}
	win := s.makeWindowTracks(orderTracks)
	if err := s.dev(func() error { return wp.PlayWindow(ctx, win, 0) }); err != nil {
		return err
	}
	s.devEmpty.Store(false)
	// 设备已经拿到权威队列的这一窗，脏标记作废（失败时保留，等下一个时机重试）。
	s.clearWindowDirty()
	// payload 建立的列表默认播完即停，每次推窗后都要重设"循环这一窗"，
	// 否则 queue.LoopNone 的"绕回队首"探测、queue.LoopList 的持续播放都不再成立。
	if ls, ok := s.player.(player.LoopSetter); ok {
		if err := s.dev(func() error { return ls.SetLoop(ctx) }); err != nil {
			log.Printf("[%s] 设置循环模式失败（播完这一窗可能会停）：%v", s.speaker.Name, err)
		}
	}
	s.q.MarkPlaying()
	s.endedID.Store(0)
	s.expectID = tracks[idx].ID
	s.expectUntil = time.Now().Add(8 * time.Second)
	s.expectStart(tracks[idx].ID, tracks[idx].Label())
	// 窗口里最后一首的队列下标：无限心动要在“这首刚起播”时重推续杯。
	// 用 order 的末元素而不是 idx+len-1，循环模式下窗口可能绕回队首。
	ids := make([]int64, 0, len(win))
	for _, it := range win {
		ids = append(ids, it.SongID)
	}
	s.hotMu.Lock()
	s.pushedTo = order[len(order)-1]
	s.winFrom = idx
	s.winAdvanced = false
	s.winLen = len(win)
	// 唯一记账点：所有整窗下发（startCurrent / repush / 心动 extendWindow / 队列编辑重推）
	// 都走 pushWindow，设备拉取就按这份有序 id 序列定位，别在各处手写。
	s.winIDs = append([]int64(nil), ids...)
	s.hotMu.Unlock()
	log.Printf("[%s] ▶▶ 整窗下发 %d 首，从 [%d/%d] %s 开始%s",
		s.speaker.Name, len(win), idx+1, len(tracks), tracks[idx].Label(),
		map[bool]string{true: "（随机）", false: ""}[s.q.Shuffle()])
	s.probeSoon("整窗下发")
	return nil
}

func (s *Session) isCustom() bool {
	// 「增强」描述的是设备固件能力（我们刷入的 mediaplayer 壳），不是控制通道。
	// 旧的 control=custom 会在 Normalize 里升级成 runtime=enhanced + control=ssh。
	return strings.EqualFold(s.speaker.Runtime, "enhanced")
}

// makeWindowTracks 把一组 netease.Track 转成下发给设备窗口的 WindowTrack。
// 解析并填入真实的 ClipMs 试听时长，确保设备拿到的时长与实际文件一致。
func (s *Session) makeWindowTracks(tracks []netease.Track) []player.WindowTrack {
	if len(tracks) == 0 {
		return nil
	}
	winIDs := make([]int64, 0, len(tracks))
	for _, t := range tracks {
		winIDs = append(winIDs, t.ID)
	}
	infos := s.app.resolveMany(winIDs)
	win := make([]player.WindowTrack, 0, len(tracks))
	for _, t := range tracks {
		dur := t.Duration
		if info, ok := infos[t.ID]; ok {
			s.q.SetPlayable(t.ID, info.StartMs, info.EndMs)
			switch {
			case info.ClipMs > 0:
				dur = info.ClipMs
			case t.IsTrial():
				dur = t.ClipMs()
			}
		}
		win = append(win, player.WindowTrack{SongID: t.ID, Duration: dur, URL: s.app.deviceURL(t.ID)})
	}
	return win
}

// ---------- 视图 / 进度 / 音量 / 入队 ----------

// view 是队列视图 + 红心状态：红心只有 App 知道（外部 API），queue.Queue 不管。
//
// 对外视图在这里叠加「设备不可达」：冻结位置 + 播放态归零 + Unreachable 标记。
// 内部逻辑（推进、落盘、心动、歌词）一律用 s.q.View，不走这个函数，
// 所以冻结只影响显示，不会污染权威状态。
func (s *Session) view(window int) queue.QueueView {
	v := s.q.View(window)
	if v.Current != nil {
		// 收藏状态不做轮询：只有在“当前这首歌”变了的时候按需拉一次列表
		s.app.EnsureLiked(v.Current.ID)
		v.Liked = s.app.Liked(v.Current.ID)
	}
	s.freezeView(&v)
	return v
}

// fullView 是完整队列视图（WebUI / HA 浏览用）。
func (s *Session) fullView() queue.QueueFullView {
	v := s.q.FullView()
	if v.Current != nil {
		s.app.EnsureLiked(v.Current.ID)
		v.Liked = s.app.Liked(v.Current.ID)
	}
	s.freezeView(&v.QueueView)
	return v
}

// freezeView 把不可达状态盖到对外视图上：位置停在冻结值、playing 归零、
// 打上 Unreachable，让 WebUI / HA 显示「未知」。
// 覆盖层（TTS/播报）期间音乐实际被借走：位置钉在覆盖层开始那一刻，不让
// 本地插值继续走——否则恢复后设备把位置锚回 stash 值，进度条会回跳，
// 看起来像跳歌。队列真值不受影响（playing 等字段原样）。
func (s *Session) freezeView(v *queue.QueueView) {
	if off, pos := s.unreachableView(); off {
		v.Unreachable = true
		v.Playing = false
		v.PositionMs = pos
		return
	}
	if pos, ok := s.overlayFreezePos(); ok {
		v.PositionMs = pos
	}
}

// Seek 拖动进度条。入参是**原曲轴**（歌词/前端显示同轴）。
// 设备侧是 player_set_positon（毫秒，实机验证有效），下发前换算成片段轴。
func (s *Session) Seek(ctx context.Context, positionMs int) error {
	pend, _ := s.pendingEdit()
	t, _, ok := s.q.Current()
	if !ok {
		return fmt.Errorf("队列为空")
	}
	if positionMs < 0 {
		positionMs = 0
	}
	// 钳进可播区间 [start, end-1000]：试听曲拖到片段外的位置只会白等
	start, end := t.TrialStartMs, t.PlayableEndMs()
	if positionMs < start {
		positionMs = start
	}
	if end > 1000 && positionMs > end-1000 {
		positionMs = end - 1000
	}
	if pend {
		// 暂停时改过队列、又拖了进度：窗口仍是旧的，恢复时仍要重推，
		// 但位置要用这次拖到的目标（不能因为一次 seek 就把待同步标记丢掉）。
		s.setPendingEdit(positionMs)
	} else {
		s.clearPendingEdit()
	}
	if err := s.seekVerified(ctx, positionMs); err != nil {
		return err
	}
	return nil
}

// pendingSeek 是「seek 已下发、等下一帧真值来确认」的登记。
//
// 为什么需要它：设备刚收到新窗口时会**静默忽略** player_set_positon（ubus 照样回
// code 0，位置没动）。推送模式没有探针，只能把目标记下来，等 daemon 下一帧上报时
// 看一眼——**只核对，不补发**（下发指令失败就报错，由用户决定是否重试）。
type pendingSeek struct {
	targetMs int   // 期望位置（原曲轴）
	songID   int64 // 登记时的当前曲，换歌了就不必再校验
	at       time.Time
}

// seekVerified 下发一次 seek，并按通道能力做**一次**核对。
//
// 设备刚收到新窗口时（例如入队后重推）会静默忽略 set_positon：ubus 照样回 code 0，
// 但位置没动。这里不再自动重试（一锤子买卖）：有探针就同步回读一次，没到位直接
// 返回错误让用户重试；推送模式登记 pendingSeek，由下一帧真值核对并锚回真实位置。
//
// 轴约定：入参 positionMs 是**原曲轴**；对设备下发时 −TrialStartMs 换算成片段轴，
// 回读比对后再 +TrialStartMs 换算回原曲轴存队列。
func (s *Session) seekVerified(ctx context.Context, positionMs int) error {
	// 整段（下发 + 回读确认）串行：只锁单次 player 调用时，两次并发 seek 的
	// 确认步骤会互相看到对方的位置，导致误判/无谓重试。
	s.seekApplyMu.Lock()
	defer s.seekApplyMu.Unlock()
	start := 0
	if t, _, ok := s.q.Current(); ok {
		start = t.TrialStartMs
	}
	devMs := positionMs - start
	if devMs < 0 {
		devMs = 0
	}
	if err := s.dev(func() error { return s.player.Seek(ctx, devMs) }); err != nil {
		return err
	}
	if s.probe == nil {
		// 保持当前播放态：暂停态 seek 不该被翻成播放（noop/关回读时没有任何
		// 机制能把这个错误状态纠回来，真实设备靠探针回读自愈）
		s.q.SyncPosition(positionMs, s.q.View(0).Playing)
		if s.pushMode() {
			// 推送模式：登记一次"下一帧真值核对"（不补发）
			id, _, _ := s.q.Current()
			s.seekMu.Lock()
			s.pendSeek = &pendingSeek{targetMs: positionMs, songID: id.ID, at: time.Now()}
			s.seekMu.Unlock()
		}
		return nil
	}
	st, err := s.probe.Status(ctx)
	if err != nil {
		s.noteProbeResult(err)
		return fmt.Errorf("seek 后回读设备状态失败：%w", err)
	}
	if st.Position < devMs-2000 {
		return fmt.Errorf("设备没有采纳这次跳转（目标 %dms，设备报 %dms）", devMs, st.Position)
	}
	s.device.put(st)
	s.q.SyncPosition(st.Position+start, st.Playing())
	return nil
}

// verifyPendingSeek 在收到设备真值时核对登记的 seek。origPos 是原曲轴。
//
// 容差是 2s + 一个采样周期：设备 seek 成功后位置只会**更靠前**（继续播），
// 但 daemon 报回来的是上一拍的采样值，天然滞后最多一个采样间隔。
// 这里只做核对：没被采纳就把队列锚回真值并记一条日志，**不补发**（补发属于
// "操作失败自动重试"，会和用户的下一次操作打架，见 Player 接口上的约定）。
func (s *Session) verifyPendingSeek(ctx context.Context, songID int64, origPos int) {
	s.seekMu.Lock()
	ps := s.pendSeek
	s.seekMu.Unlock()
	if ps == nil {
		return
	}
	sample := s.pushTiming().sample
	tol := 2000 + int(sample/time.Millisecond)
	switch {
	case ps.songID != songID:
		s.clearPendingSeek(ps) // 都换歌了，校验目标已经不存在
		return
	case origPos >= ps.targetMs-tol:
		s.clearPendingSeek(ps) // 生效了
		return
	case time.Since(ps.at) > 3*sample:
		log.Printf("[%s] ⚠️ seek 到 %dms 未被设备采纳（一个核对窗口内没等到位置），已按设备真值锚回",
			s.speaker.Name, ps.targetMs)
		s.clearPendingSeek(ps)
		return
	}
	// 还在核对窗口内：等下一帧真值（syncWithDevice 已经把队列锚到设备位置）。
}

func (s *Session) clearPendingSeek(ps *pendingSeek) {
	s.seekMu.Lock()
	if s.pendSeek == ps {
		s.pendSeek = nil
	}
	s.seekMu.Unlock()
}

// wrapPosWindow 是「设备绕回窗口开头」判定允许的位置上限（片段轴，毫秒）。
//
// 这个阈值本质是在问“这首歌是不是刚开始”，而我们看到的永远是采样瞬间的值：
// 拉取模式下靠 burst（5s×3）把误差压到几秒；推送模式下最坏要等一个采样间隔才
// 收到那一帧，所以必须把窗口放宽到「采样间隔 + 2s」，否则绕回会被看成
// “设备端换歌”而继续循环，`repeat=none` 的语义就丢了（实测 5s 采样时 3000ms
// 的固定窗口约有四成概率判不出来）。
func (s *Session) wrapPosWindow() int {
	const base = 3000
	if !s.pushMode() {
		return base
	}
	if w := int(s.pushTiming().sample/time.Millisecond) + 2000; w > base {
		return w
	}
	return base
}

// VolumeState 返回逻辑音量与静音状态。
func (s *Session) VolumeState() (int, bool) {
	s.volMu.Lock()
	defer s.volMu.Unlock()
	return s.volume, s.muted
}

// AlarmVolumeState 返回缓存的闹钟音量（0-100）以及是否已知。
func (s *Session) AlarmVolumeState() (int, bool) {
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	return s.alarmVol, s.alarmKnown
}

// GetAlarmVolume 现查一次（云端 ubus），并更新缓存。
func (s *Session) GetAlarmVolume(ctx context.Context) (int, error) {
	if s.alarm == nil {
		return 0, fmt.Errorf("这台音箱没有配置云端 device_id，无法读取闹钟音量")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	v, err := s.alarm.AlarmVolume(ctx)

	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	if err != nil {
		s.alarmErr = err.Error()
		s.alarmFailStreak++
		return s.alarmVol, err
	}
	s.alarmVol, s.alarmKnown, s.alarmAt, s.alarmErr = v, true, time.Now(), ""
	s.alarmFailStreak = 0
	return v, nil
}

// SetAlarmVolume 设置闹钟音量（0-100）。闹钟音量与播放音量互不影响。
func (s *Session) SetAlarmVolume(ctx context.Context, v int) error {
	if s.alarm == nil {
		return fmt.Errorf("这台音箱没有配置云端 device_id，无法设置闹钟音量")
	}
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.alarm.SetAlarmVolume(ctx, v); err != nil {
		return err
	}
	s.alarmMu.Lock()
	s.alarmVol, s.alarmKnown, s.alarmAt, s.alarmErr = v, true, time.Now(), ""
	s.alarmFailStreak = 0 // 写成功即证明链路可用，读取节奏立即回到 60s
	s.alarmMu.Unlock()
	log.Printf("[%s] ⏰ 闹钟音量 → %d", s.speaker.Name, v)
	return nil
}

// alarmPollDelay 是闹钟音量读取的退避阶梯：连续失败 60s → 120s → 240s → 封顶 300s。
// 只决定读取节奏，不参与任何状态判定（读失败仍保留上次缓存值）。
func alarmPollDelay(failStreak int) time.Duration {
	switch {
	case failStreak <= 0:
		return 60 * time.Second
	case failStreak == 1:
		return 120 * time.Second
	case failStreak == 2:
		return 240 * time.Second
	default:
		return 300 * time.Second
	}
}

// alarmFailCount 返回当前连续失败次数（受 alarmMu 保护）。
func (s *Session) alarmFailCount() int {
	s.alarmMu.Lock()
	defer s.alarmMu.Unlock()
	return s.alarmFailStreak
}

// runAlarmPoll 回读闹钟音量（手机 App 也可能改它）。正常 60s 一次；连续失败
// 按退避阶梯拉长间隔，避免设备离线/云端异常时每分钟刷一条失败日志。
func (s *Session) runAlarmPoll(ctx context.Context) {
	if s.alarm == nil {
		return
	}
	for {
		s.refreshAlarmVolume(ctx)
		t := time.NewTimer(alarmPollDelay(s.alarmFailCount()))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (s *Session) refreshAlarmVolume(ctx context.Context) {
	before := s.alarmFailCount()
	_, err := s.GetAlarmVolume(ctx)
	after := s.alarmFailCount()
	switch {
	case err != nil && before == 0:
		// 只打首次失败；持续失败静默退避（实测离线时能连刷半小时+）。
		log.Printf("[%s] 读取闹钟音量失败：%v（后续失败静默退避，间隔 %s）",
			s.speaker.Name, err, alarmPollDelay(after))
	case err == nil && before > 0:
		log.Printf("[%s] ⏰ 闹钟音量读取已恢复（间隔回到 %s）",
			s.speaker.Name, alarmPollDelay(after))
	}
}

// SetVolume 是音量总入口：设到 0 不改变逻辑音量，只是静音。
func (s *Session) SetVolume(ctx context.Context, v int) error {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	// 串行化设备下发：并发请求逐个执行；拿到执行权后再判断一次目标值，
	// 同一个值（或重复的静音）直接合并掉，不重复建 SSH 连接。
	s.volApplyMu.Lock()
	defer s.volApplyMu.Unlock()
	s.volMu.Lock()
	cur, muted := s.volume, s.muted
	s.volMu.Unlock()
	if v == 0 && muted {
		return nil
	}
	if v > 0 && !muted && v == cur {
		return nil
	}
	if err := s.dev(func() error { return s.player.Volume(ctx, v) }); err != nil {
		return err
	}
	s.volMu.Lock()
	if v == 0 {
		if !s.muted {
			s.mutePrev = s.volume
		}
		s.muted = true
	} else {
		s.volume = v
		s.muted = false
	}
	s.volMu.Unlock()
	s.probeSoon("音量变化")
	return nil
}

// SetMute 用“设备音量置 0 + 记住原值”实现静音。
//
// 设备 ubus 没有独立的 mute 方法（只有 player_set_volume），米家的静音开关
// 本质也是音量 0。HA 侧用 is_volume_muted 表达，音量条保持不变。
func (s *Session) SetMute(ctx context.Context, on bool) error {
	// 与 SetVolume 共用一把下发锁：拖音量与点静音并发时，同样不能开两条 SSH。
	s.volApplyMu.Lock()
	defer s.volApplyMu.Unlock()
	s.volMu.Lock()
	if on == s.muted {
		s.volMu.Unlock()
		return nil
	}
	target := 0
	if !on {
		target = s.mutePrev
		if target <= 0 {
			target = 30
		}
	} else {
		s.mutePrev = s.volume
	}
	s.volMu.Unlock()

	if err := s.dev(func() error { return s.player.Volume(ctx, target) }); err != nil {
		return err
	}
	s.volMu.Lock()
	s.muted = on
	s.volMu.Unlock()
	s.probeSoon("静音切换")
	return nil
}

// Enqueue 把曲目插到当前曲后面（next=true）或队尾，并让设备窗口跟着更新。
//
// 整窗模式下设备手里是一份固定列表，所以必须重推；设备不认 startOffset
// （实测被忽略），重推会让当前曲从头开始，因此补一次 seek 回到原位置。
func (s *Session) Enqueue(ctx context.Context, tracks []netease.Track, next bool) error {
	if len(tracks) == 0 {
		return nil
	}
	v := s.q.View(0)
	playing := v.Playing && v.Current != nil
	if next {
		s.q.InsertAfterCurrent(tracks)
	} else {
		s.q.Append(tracks)
	}
	if !s.windowMode {
		return nil
	}
	if !playing {
		// 暂停/停止：此刻不碰设备，等 resume 时重推 + 回进度。
		if v.Current != nil {
			s.setPendingEdit(v.PositionMs)
		}
		return nil
	}
	// 增强固件（runtime=enhanced）：直接增量推入设备窗口，当前播放曲目毫秒无感、不被打断。
	if s.isCustom() {
		if wa, ok := s.player.(player.WindowAppender); ok {
			win := s.makeWindowTracks(tracks)
			var err error
			if next {
				err = s.dev(func() error { return wa.InsertFrontWindow(ctx, win) })
			} else {
				err = s.dev(func() error { return wa.AppendWindow(ctx, win) })
			}
			if err == nil {
				// 设备列表已经变了：拉取记账必须跟着变，否则设备拿新队尾来拉会
				// 收到 unknown_after。顺序与 INSERT_FRONT / APPEND 一致。
				ids := make([]int64, 0, len(tracks))
				for _, t := range tracks {
					ids = append(ids, t.ID)
				}
				s.recordEnqueuedWindowIDs(ids, next)
				log.Printf("[%s] ⚡ 定制播放器即时%s %d 首（当前播放不打断）",
					s.speaker.Name, map[bool]string{true: "插播到下一首", false: "追加"}[next], len(tracks))
				return nil
			}
			log.Printf("[%s] 定制播放器即时加歌失败，回退标脏：%v", s.speaker.Name, err)
		}
	}
	// 原厂音箱（ssh / cloud）或失败兜底：只标脏。整窗模式下设备自己按旧窗继续播，曲尾（推送模式）
	// 或设备换歌（轮询模式）时再一次性重推——直接推窗会让当前曲从头再来。
	s.markWindowDirty()
	return nil
}

// ---------- 设备状态回读 ----------

// updateDeviceStatus 统一把设备回报写进 tracker、更新逻辑音量与可达性。
// 无论是 pollOnce 拉取还是 daemon 主动推送，都走这里——两条路径共用同一套
// 判定，才不会一边判离线一边恢复。
func (s *Session) updateDeviceStatus(st player.DeviceStatus) {
	s.device.put(st)
	s.markDeviceData()
	// 能力探测：这台设备的回读里到底有没有"进度"这一维。起播确认要靠它
	// （见 startack.go），一次都没见过就不对账。
	if st.Position > 0 || st.Duration > 0 {
		s.devProgressSeen.Store(true)
	}
	// window_pull 只在设备明确报了这一维时才改；老壳/原厂机不带该字段，
	// 保持 false（服务端推窗）。两批可以独立上线/回滚。
	if st.WindowPullSet {
		s.devWindowPull.Store(st.WindowPull)
	}
	if st.Volume > 0 {
		s.volMu.Lock()
		// 静音时设备音量是 0，但用户设定的逻辑音量要保留（HA 里音量条不该被拽到 0）
		if !s.muted {
			s.volume = st.Volume
		}
		s.volMu.Unlock()
	}
	if s.deviceErrLogged != "" {
		log.Printf("[%s] 设备状态恢复", s.speaker.Name)
		s.deviceErrLogged = ""
	}
}

func (s *Session) pollOnce(ctx context.Context) {
	timeout := s.probeTimeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := s.probe.Status(c)
	s.noteProbeResult(err)
	if err != nil {
		s.device.fail(err)
		if s.deviceErrLogged != err.Error() {
			log.Printf("[%s] 拉设备状态失败：%v", s.speaker.Name, err)
			s.deviceErrLogged = err.Error()
		}
		return
	}
	s.updateDeviceStatus(st)
}

// deviceFresh 表示最近一次状态获取还在有效期内。
//
// 两种模式的语义不同，别混：
//   - 拉取：3 × 稳态间隔（间隔就是节奏本身，超 3 轮说明探针链路出问题了）；
//   - 推送：直接用静默阈值，与 checkPushLiveness **同一把钟**（lastPushAt）。
//
// 推送模式必须用 lastPushAt 而不是 device.get() 的时间戳：两者虽然都在
// updateDeviceStatus 里赋值，但「数据过期」和「设备离线」若各看一把钟，
// 就可能出现 device 块消失了却没判离线（或反之）的中间态，排查时极难对齐。
func (s *Session) deviceFresh() (player.DeviceStatus, bool) {
	st, _, ok := s.deviceFreshAt()
	return st, ok
}

// deviceFreshAt 与 deviceFresh 相同，但额外返回这份状态的获取时刻
// （DLNA 的 GetPositionInfo 用它做本地插值，见 dlnaStatus）。
func (s *Session) deviceFreshAt() (player.DeviceStatus, time.Time, bool) {
	st, at, ok, _ := s.device.get()
	if !ok {
		return st, time.Time{}, false
	}
	ttl := 3 * s.probeEvery
	if s.pushMode() {
		ttl = s.pushTiming().offline
		if last := s.lastPushAt.Load(); last > 0 {
			at = time.Unix(last, 0)
		}
	}
	if ttl <= 0 {
		ttl = 45 * time.Second
	}
	if time.Since(at) > ttl {
		return st, time.Time{}, false
	}
	return st, at, true
}

// probeNow 同步拉一次设备状态，probeMu 保证同一时刻只有一个探测。
func (s *Session) probeNow(ctx context.Context) {
	if s.probe == nil {
		return
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	s.pollOnce(ctx)
}

// triggerProbe 异步探测（操作后调用）。如果已经有一个在排队，直接跳过。
// probeSoon 是“我们刚做了点什么 / 状态到了不可靠时刻”的统一收尾：
// 先把回读切到不稳定态（burst×rounds），再立刻异步探一次。
func (s *Session) probeSoon(reason string) {
	s.markUnstable(reason)
	s.triggerProbe()
}

func (s *Session) triggerProbe() {
	if s.probe == nil || !s.probePending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.probePending.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.probeNow(ctx)
	}()
}

// triggerProbeWait 用于 ?fresh=1：等这次探测完成再构建响应。
func (s *Session) triggerProbeWait(ctx context.Context) {
	if s.probe == nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	s.probeNow(c)
}

// runScheduler 是唯一的推进器：有设备状态就跟着设备走，没有就按本地计时。
func (s *Session) runScheduler(ctx context.Context) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			s.tracker.finish() // 关机前结算当前曲目（不足门槛会被丢弃）
			s.flushState()     // 关机前补一次落盘，最后这段进度别丢
			return
		case <-tick.C:
			// 可达性：推送静默超时 → 冻结整个播放器（见 poll.go 的 push 部分）
			s.checkPushLiveness()
			live := s.isLive()
			casting := s.isDLNA()
			overlay := s.overlayActive()
			// 预计播完：设备侧可能已经切歌了，立刻探一次，别等下一个 status_poll。
			// 「播完」按可播区间算——试听曲在片段终点就该切，不能按 4 分钟的原曲总长爬。
			// 覆盖层期间不探：设备在播 TTS，主曲位置是 stash 冻结值。
			if v := s.q.View(0); !live && !casting && !overlay && v.Current != nil && v.Playing && v.DurationMs > 0 &&
				v.PositionMs >= v.Current.PlayableEndMs()-1200 {
				if s.endProbeID != v.Current.ID || time.Since(s.endProbeAt) > 2*time.Second {
					s.endProbeID = v.Current.ID
					s.endProbeAt = time.Now()
					s.probeSoon("临近播完")
				}
			}
			// 设备真相：只在新数据到达时同步一次。
			// 稳态间隔被拉长到几十秒后，反复拿同一份过期位置去 SyncPosition
			// 会把进度条钉死在旧值上（然后再跳一下），这里必须按代次去重。
			// 直播/投屏/覆盖层的分路对账都在 consumeDeviceFrame 里。
			if st, fresh := s.deviceFresh(); fresh {
				if g := s.device.generation(); g != s.lastDevGen {
					s.lastDevGen = g
					s.consumeDeviceFrame(ctx, st)
				}
			}
			if live || casting || s.overlayActive() {
				// 直播 / 投屏 / 覆盖层：整体旁路音乐推进——不自动接歌、不续杯、
				// 不累计播放时长（否则会把直播当歌唱到点切歌，还会把时长写回
				// 网易云；覆盖层期间音乐其实没在放，同理）、不推歌词。
				// 覆盖层下队列真值同样一个字不改：设备播完自动回原曲原位置。
				// 落盘照常。自动换线在增强壳侧（设备看真实播放结果），服务端只等上报。
				s.emitStateIfChanged()
				s.saveStateIfChanged()
				continue
			}
			// 起播确认：设备一直没认领当前曲 → 补发一次，再不应答就判失败停下。
			// 必须在 tracker 之前：判失败要先把这段"以为在播"的时间丢掉。
			s.checkStartAck(ctx)
			// 播放日志：用同步后的权威位置累计“真的播了多少秒”。
			// 必须在 advanceByTimer 之前——否则自动接歌会把位置重置，丢掉最后半秒。
			// awaitingStart：设备还没认领这首歌，这段位置前进只是服务端插值，不算播放。
			// 外部内容在播时同样不写回网易云。
			if s.tracker.enabled {
				s.tracker.observe(s.q.View(0), s.unreachable.Load() || s.awaitingStart() || s.isExternalActive(), time.Now())
			}
			// 离线或外部内容接管期间不做任何"猜"：不推进、不续杯、不推歌词帧。
			// 恢复自有播放后下一帧真值会把位置重新锚定，队列指针也没被乱挪过。
			if !s.unreachable.Load() && !s.isExternalActive() {
				// 队列编辑攒下的脏窗口：推送模式在曲尾前换窗（轮询模式等换歌）
				s.windowEditTick(ctx)
				// 本地估算始终在推进：没有设备回读时也能按时接歌
				s.advanceByTimer(ctx)
				// 窗口续页：心动补货/重推，或普通设备的窗口续推；
				// 有 window_pull 能力的设备在这一拍什么都不做，等设备来拉。
				s.windowTick(ctx)
			}
			// 推给 SSE 订阅者（HA / WebUI）：状态与歌词各判一次，没变就是零开销
			s.emitStateIfChanged()
			if !s.unreachable.Load() && !s.isExternalActive() {
				s.emitLyricIfChanged()
			}
			// 落盘：只在“权威数据真的变了”时写（见 state.go 的分桶策略）
			s.saveStateIfChanged()
		}
	}
}

// syncWithDevice 拿设备真相校正队列。
//
// 轴约定：设备回报的 position 是**片段轴**（试听曲播的是截断文件，它的 0 秒 =
// 原曲 start 处），进队列前 +当前曲.TrialStartMs 换算回原曲轴。
func (s *Session) syncWithDevice(ctx context.Context, st player.DeviceStatus) {
	if s.syncExternal(st) {
		return
	}
	v := s.q.View(0)
	if v.Current == nil {
		return
	}
	curID := v.Current.ID
	curStart := v.Current.TrialStartMs
	if curStart < 0 {
		curStart = 0
	}
	// payload 分支回读的就是网易云原 id（`play_song_detail.audio_id`），不需要再做映射
	devTrack := st.TrackID()
	if !s.expectUntil.IsZero() && time.Now().Before(s.expectUntil) && devTrack != 0 && devTrack != s.expectID {
		return
	}
	if devTrack == 0 {
		// 设备没报出任何曲目：如果这首歌**还没被设备认领过**，那"没在播"说的是
		// "我们的指令没生效"，不是"这首歌播完了"——交给 start-ack 去补发/判失败。
		// 在这里切歌就是 2026-12-02 那 75 条假记录的成因。
		if s.awaitingStart() {
			return
		}
		if st.Status == 0 {
			// 空闲帧 = 引擎里已经没有内容的证据，与队列播放态无关（暂停态正常时
			// 设备仍会带 audio_id 残留）。resume 据此分流：重推而不是对空引擎
			// 做空操作 Resume。暂停期间发生的重启在这里被记账，等用户点播放。
			s.devEmpty.Store(true)
		}
		if v.Playing && st.Status == 0 && v.PositionMs > 3000 {
			// 队列编辑过的脏窗口：设备停下可能正是因为旧窗口播到尽头，
			// 直接重推会重播读到的当前曲，改为按新队列从下一首开始。
			if s.windowDirtyState() && s.windowMode {
				if err := s.applyDirtyWindow(ctx, curID); err == nil {
					return
				}
			}
			// 设备报「无曲目 + 已停」而我们这边还在播：典型是播放器进程被 OOM
			// 杀掉后 procd 重启（壳启动清空了队列）或设备整机重启。**不自动续播**
			// （2026-12-23 决策）：把队列对齐成暂停态，UI 显示已停止，队列保留
			// 待命，用户手动点播放才恢复。不向设备下发任何指令——它已经空了，
			// 重推/切歌只会造成「莫名其妙自己响起来」。
			s.q.MarkPaused()
			s.clearStartWait()
			log.Printf("[%s] ⏸ 设备已停止且无曲目（疑似进程重启/重启），不自动续播，队列保持待命", s.speaker.Name)
		}
		return
	}
	if devTrack == curID {
		// 设备认领了我们推的这首歌。**只认 audio_id 对上还不够**：2026-12-02 实测
		// 版权/VIP 取不到直链时，设备照样把这首歌写进 audio_id 并报 status=1，
		// 但 position/duration 一直是 0——它"以为"自己在播，其实一个字节都没放出来。
		// 所以确认条件加上"有进度"：位置前进过，或设备报出了非零时长。
		s.lastOwnID.Store(devTrack)
		s.devEmpty.Store(false)
		if st.Position > 0 || st.Duration > 0 {
			s.confirmStart(devTrack, v.Current.Label())
		}
		// 片段轴 → 原曲轴（换曲对齐之前都是当前曲的片段）
		origPos := st.Position + curStart
		playing := st.Playing()
		// 只有“设备比我们更靠前”才说明中间发生了我们没看见的事（外部快进、
		// 我们漏掉了接歌）。反过来——我们估算在前——多半是单曲循环/窗口绕回把
		// 位置重置成 0 了，SyncPosition 会安静地重新锚定，不该触发加密回读。
		if playing && v.Playing && s.pol.drift > 0 {
			if d := origPos - v.PositionMs; d > int(s.pol.drift/time.Millisecond) {
				s.markUnstable(fmt.Sprintf("设备比我们靠前 %dms", d))
			}
		}
		if playing != v.Playing {
			s.markUnstable("播放态与预期不符")
		}
		s.q.SyncPosition(origPos, playing)
		// 推送模式下 seek 是异步确认的：拿这一帧真值复核登记的目标位置
		s.verifyPendingSeek(ctx, curID, origPos)
		// 设备报播完：这是**设备轴**判定——st.Duration 是设备眼里这个音频文件的
		// 长度（试听曲就是片段长度；设备对代理流上报的 duration 偏差约 ±1s，
		// 之前文档写"约 35s 不准"实为旧样本，试听片段本来就只有 35s）。
		if !playing && st.Duration > 0 && st.Position >= st.Duration-1500 {
			if s.windowMode {
				s.repush(ctx, "设备报播完")
			} else {
				s.finishCurrent(ctx, "设备报播完")
			}
		}
		return
	}
	if t, idx, ok := s.q.FindByID(devTrack); ok {
		// 设备报的这枚 id 确实在自有队列里 → 它是"我们的"，这个事实要比队列活得久：
		// 之后队列被清空（stop / 换歌单）而设备还挂着同一枚 id 时，
		// syncExternal 靠它把自己刚停掉的内容认成自有残留，而不是「未知内容」。
		s.lastOwnID.Store(devTrack)
		s.devEmpty.Store(false)
		if s.windowDirtyState() && s.windowMode {
			if s.deviceOnQueueNext(curID, devTrack) {
				// 设备走到的就是权威队列里的“下一首”：这一窗当前的顺序没坏
				// （多半只是把更后面的歌挪了位置），不值得打断它。
				// 脏标记留着，等下一次换歌再重建。
			} else {
				// 编辑后还没重建窗口：设备自己走进了旧窗口的下一首。
				// 不能把它认领成当前曲（会把新插入的“下一首”跳过），
				// 以队列为准，从当前曲的下一首重推。
				if err := s.applyDirtyWindow(ctx, curID); err != nil {
					log.Printf("[%s] 设备换歌后按新队列重推失败：%v", s.speaker.Name, err)
				}
				return
			}
		}
		// 不循环时窗口到队尾就截断了，但设备的 LoopSequence 仍会绕回窗口开头。
		// 认出来这个“绕回”，就当作整张队列播完，停下。
		winFrom, _, _ := s.windowBounds()
		if s.windowMode && s.q.Loop() == queue.LoopNone && winFrom >= 0 &&
			idx == winFrom && s.q.Index() != winFrom && st.Position < s.wrapPosWindow() {
			log.Printf("[%s] 窗口绕回队首，且不循环 → 视为播完", s.speaker.Name)
			_ = s.stopAtEnd()
			return
		}
		s.q.Jump(idx)
		// 换歌了：之前登记的 seek 校验目标已经不存在
		s.seekMu.Lock()
		s.pendSeek = nil
		s.seekMu.Unlock()
		s.devEmpty.Store(false)
		// 新曲的片段轴 → 原曲轴
		newStart := t.TrialStartMs
		if newStart < 0 {
			newStart = 0
		}
		s.q.SyncPosition(st.Position+newStart, st.Playing())
		s.expectID, s.expectUntil = 0, time.Time{}
		s.confirmStart(devTrack, t.Label())
		log.Printf("[%s] 设备端换歌 → 队列对齐到 [%d/%d] %s", s.speaker.Name, idx+1, s.q.Len(), t.Label())
		s.markUnstable("设备端换歌")
		return
	}
	if v.Playing {
		s.q.MarkPaused()
		// 设备在放别的东西（DLNA/闹钟/米家手动点播）：我们推的那首不再被期待。
		s.clearStartWait()
		log.Printf("[%s] 设备在放别的（track_id=%d audio_id=%s media_type=%d），xiaoai-mb 让位",
			s.speaker.Name, devTrack, st.AudioID, st.MediaType)
		s.markUnstable("外部内容抢占")
	}
}

func (s *Session) advanceByTimer(ctx context.Context) {
	if s.windowMode {
		return
	}
	// 设备还没认领这首歌：这段位置全是本地插值，到点也不该"自动接歌"。
	// 让 start-ack 去补发/判失败（见 startack.go），否则会出现"一路切歌、没出声"。
	if s.awaitingStart() {
		return
	}
	v := s.q.View(0)
	if !v.Playing || v.DurationMs <= 0 || v.Current == nil {
		return
	}
	if s.endedID.Load() == v.Current.ID {
		return
	}
	// 本地计时也要按可播区间算（同 runScheduler，见那里注释）
	if v.PositionMs >= v.Current.PlayableEndMs()-400 {
		s.finishCurrent(ctx, "本地计时到点")
	}
}

func (s *Session) finishCurrent(ctx context.Context, reason string) {
	cur, _, ok := s.q.Current()
	if !ok {
		return
	}
	if !s.endedID.CompareAndSwap(0, cur.ID) && s.endedID.Load() == cur.ID {
		return
	}
	log.Printf("[%s] 曲目结束（%s）：%s", s.speaker.Name, reason, cur.Label())
	if _, _, ok := s.q.Move(1, true); !ok {
		_ = s.stopAtEnd()
		return
	}
	if err := s.startCurrent(ctx); err != nil {
		log.Printf("[%s] 自动下一首失败：%v", s.speaker.Name, err)
	}
}

func (s *Session) repush(ctx context.Context, reason string) {
	if time.Since(s.lastRepush) < 10*time.Second {
		return
	}
	wp, ok := s.player.(player.WindowPlayer)
	if !ok {
		return
	}
	s.lastRepush = time.Now()
	log.Printf("[%s] 设备停止（%s），重新下发整窗", s.speaker.Name, reason)
	if err := s.pushWindow(ctx, wp); err != nil {
		log.Printf("[%s] 重推失败：%v", s.speaker.Name, err)
	}
}

// deviceView 给 /api/device 用。
func (s *Session) deviceView() map[string]any {
	st, at, ok, errMsg := s.device.get()
	poll := int(s.probeEvery / time.Second)
	if poll <= 0 {
		poll = s.speaker.StatusPoll
	}
	out := map[string]any{
		"probe":      s.probe != nil,
		"poll_sec":   poll,
		"last_ok":    ok,
		"last_error": errMsg,
	}
	// 设备不可达时这份回读是**最后一次已知**，不是"探针看到的真相"。
	// 不打标记的话，设备调试页会一边显示 144 秒前的旧采样、一边显示冻结的权威状态，
	// 排查时看着像两个互相矛盾的事实（实测踩过）。
	if off, _ := s.unreachableView(); off {
		out["stale"] = true
	}
	if !at.IsZero() {
		out["age_sec"] = int(time.Since(at).Seconds())
		out["status"] = st.Status
		out["playing"] = st.Playing()
		out["audio_id"] = st.AudioID
		out["global_id"] = st.GlobalID
		out["track_id"] = st.TrackID()
		out["position_ms"] = st.Position
		out["duration_ms"] = st.Duration
		out["volume"] = st.Volume
		out["media_type"] = st.MediaType
		out["loop_type"] = st.LoopType
	}
	if v := s.q.View(0); v.Current != nil {
		out["queue"] = map[string]any{
			"index":   v.Index,
			"total":   v.Total,
			"playing": v.Playing,
			"id":      v.Current.ID,
			"label":   v.Current.Label(),
		}
	}
	return out
}

// moveBy 是 Intent Queue 的净位移执行器：一次移动 + 一次 startCurrent。
// |delta|==1 复用 next/prev（窗口+列表循环时可以走设备侧 Next，不必重推）；
// 更大位移在服务端一次移动到位，避免把一次连点展开成 N 遍重路径。
func (s *Session) moveBy(ctx context.Context, delta int) error {
	if delta == 0 {
		return nil
	}
	if delta == 1 {
		return s.next(ctx)
	}
	if delta == -1 {
		return s.prev(ctx)
	}
	s.clearPendingEdit()
	if s.q.Shuffle() {
		step, n := 1, delta
		if n < 0 {
			step, n = -1, -n
		}
		for i := 0; i < n; i++ {
			if _, _, ok := s.q.Move(step, false); !ok {
				return s.stopAtEnd()
			}
		}
	} else if _, _, ok := s.q.Move(delta, false); !ok {
		return s.stopAtEnd()
	}
	return s.startCurrent(ctx)
}
