package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/live"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// ---------- 测试基础设施 ----------

func liveTestM3U(name, group, chName string, urls []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n")
	for _, u := range urls {
		fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=%q tvg-logo=\"https://x/logo.png\" group-title=%q,%s\n%s\n",
			chName, group, chName, u)
	}
	return b.String()
}

// liveSwitchEnv：S1 = 订阅源（可动态改内容），S2 = 线路目标（默认全 404 = 源死）。
// Session 的 liveSvc 已指向 S1 并完成一次 Refresh。
type liveSwitchEnv struct {
	t         *testing.T
	s         *Session
	lp        *livePlayer
	subBody   atomic.Value // string：S1 当前返回的 m3u
	subSrv    *httptest.Server
	lineSrv   *httptest.Server
	lineDelay time.Duration // 每次线路请求的延迟（测在途探测闸门用）
	ch        *live.Channel
}

func newLiveSwitchEnv(t *testing.T) *liveSwitchEnv {
	t.Helper()
	env := &liveSwitchEnv{t: t}
	// 线路目标先起（订阅里的线路 URL 指向它）：默认 404 = 源死
	env.lineSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if env.lineDelay > 0 {
			time.Sleep(env.lineDelay)
		}
		http.NotFound(w, r)
	}))
	env.subBody.Store(liveTestM3U("测试源", "央视", "CCTV测试",
		[]string{env.lineSrv.URL + "/init-a.m3u8", env.lineSrv.URL + "/init-b.m3u8"}))
	env.subSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, env.subBody.Load().(string))
	}))
	t.Cleanup(func() {
		env.subSrv.Close()
		env.lineSrv.Close()
	})

	a := &App{cfg: config.Config{Window: 5}}
	a.liveSvc = live.NewService([]live.Subscription{{Name: "测试源", URL: env.subSrv.URL + "/sub.m3u"}})
	env.lp = &livePlayer{}
	env.s = &Session{
		app:        a,
		speaker:    config.SpeakerConfig{ID: "sp", Name: "sp"},
		player:     env.lp,
		q:          queue.NewQueue(queue.LoopList),
		probeEvery: 5 * time.Second,
		pushedTo:   -1,
	}
	env.setLines([]string{env.lineSrv.URL + "/init-a.m3u8", env.lineSrv.URL + "/init-b.m3u8"})
	return env
}

// setLines 更新订阅内容（线路列表）并重新拉取快照；返回**新的** Channel
// （同名频道 Key 稳定）。首建时也用它完成第一次 Refresh。
func (env *liveSwitchEnv) setLines(urls []string) *live.Channel {
	env.t.Helper()
	env.subBody.Store(liveTestM3U("测试源", "央视", "CCTV测试", urls))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := env.s.app.liveSvc.Refresh(ctx); err != nil {
		env.t.Fatalf("Refresh: %v", err)
	}
	var ch *live.Channel
	for _, c := range env.s.app.liveSvc.Snapshot().Channels() {
		if c.Name == "CCTV测试" {
			ch = c
			break
		}
	}
	if ch == nil {
		env.t.Fatal("快照里找不到测试频道")
	}
	env.ch = ch
	return ch
}

// probeRes 造一个 dead 探测结果。
func probeRes(v live.Verdict, reason string) (live.ProbeResult, live.SeqMemo) {
	return live.ProbeResult{Verdict: v, Seq: -1, Target: 10 * time.Second, Reason: reason}, live.SeqMemo{Seq: -1}
}

// ref 返回 liveRef 的**快照**（锁内拷贝）。
//
// 早前它返回 `*liveRef`：锁只护住了取指针这一下，调用方读字段全在锁外，
// 与探测 goroutine（liveSwitchLine 写 lineSwitches / linesTried / probeState）
// 构成数据竞态——`-race` 在 TestLiveSwitchRequeriesChannel 里抓到的就是这条：
// waitsFor 轮询 `env.ref().lineSwitches` 撞上映射换线的锁内写。
// probing() 的注释早就记过同一个反模式，只是没往 ref() 上追。
//
// linesTried 必须单独拷：换线走 `ref.linesTried = append(tried, from)`，
// 复用旧底层数组时浅拷贝会读到写了一半的内容。
func (env *liveSwitchEnv) ref() liveRef {
	env.s.liveMu.Lock()
	defer env.s.liveMu.Unlock()
	if env.s.live == nil {
		return liveRef{}
	}
	snap := *env.s.live
	snap.linesTried = append([]int(nil), env.s.live.linesTried...)
	return snap
}

// probing 在锁内读 probeInFlight。直接 ref().probeInFlight 的读发生在锁外，
// 与探测 goroutine 的写构成数据竞态（-race 会抓）。
func (env *liveSwitchEnv) probing() bool {
	env.s.liveMu.Lock()
	defer env.s.liveMu.Unlock()
	return env.s.live != nil && env.s.live.probeInFlight
}

func (env *liveSwitchEnv) startsWith(t *testing.T) {
	t.Helper()
	if err := env.s.StartLive(context.Background(), env.ch, 0); err != nil {
		t.Fatalf("StartLive: %v", err)
	}
}

func waitsFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg + "（3 秒内未达成）")
}

// ---------- 健康机 ----------

// 一次判坏不换线，连续两次才换；fault/probe_state 的迁移符合状态机。
func TestLiveSwitchNeedsTwoBadProbes(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/line0.m3u8",
		env.lineSrv.URL + "/line1.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key

	// 第一次判坏：suspect，不换线
	res, memo := probeRes(live.VerdictDead, "HTTP 404")
	env.s.liveApplyProbe(key, 0, env.ch, res, memo)
	if r := env.ref(); r.line != 0 || r.probeState != liveProbeSuspect || !r.fault || r.faultReason != "source_dead" {
		t.Fatalf("一次判坏应停在 suspect：%+v", r)
	}
	if len(env.lp.plays) != 1 {
		t.Fatalf("一次判坏不该换线，plays=%v", env.lp.plays)
	}

	// 第二次判坏：换线到第 2 条
	env.s.liveApplyProbe(key, 0, env.ch, res, memo)
	if r := env.ref(); r.line != 1 || r.probeState != liveProbeSwitching || r.lineSwitches != 1 {
		t.Fatalf("连续两次判坏应换到线路 1：%+v", r)
	}
	if r := env.ref(); r.lastSwitchAt == 0 || len(r.linesTried) != 1 || r.linesTried[0] != 0 {
		t.Fatalf("换线记账缺失：%+v", r)
	}
	if len(env.lp.plays) != 2 || !strings.HasSuffix(env.lp.plays[1], "/line1.m3u8") {
		t.Fatalf("应下发新线路地址：%v", env.lp.plays)
	}
}

// 源恢复健康后故障标记必须作废（否则前端红标永久挂在正常播放的频道上）。
func TestLiveFaultClearsWhenSourceRecovers(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/line0.m3u8",
		env.lineSrv.URL + "/line1.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key

	bad, badMemo := probeRes(live.VerdictDead, "HTTP 404")
	env.s.liveApplyProbe(key, 0, env.ch, bad, badMemo)
	env.s.liveApplyProbe(key, 0, env.ch, bad, badMemo)
	if r := env.ref(); !r.fault || r.faultReason != "source_dead" || r.line != 1 {
		t.Fatalf("前置：两次判坏后应已换线并带故障标记：%+v", r)
	}

	// 新线路探测判好 → fault/faultReason/linesTried 全部作废，但换线次数作为历史保留
	good := live.ProbeResult{Verdict: live.VerdictLive, Seq: 42, Target: 10 * time.Second, Reason: "清单正常"}
	env.s.liveApplyProbe(key, 1, env.ch, good, live.SeqMemo{Seq: 42, Since: time.Now()})
	r := env.ref()
	if r.fault || r.faultReason != "" {
		t.Fatalf("源恢复后不应再有故障标记：fault=%v reason=%q", r.fault, r.faultReason)
	}
	if r.probeState != liveProbeHealthy || r.badStreak != 0 || len(r.linesTried) != 0 {
		t.Fatalf("健康态记账不对：%+v", r)
	}
	if r.lineSwitches != 1 || r.lastSwitchAt == 0 {
		t.Fatalf("换线历史应保留（用于展示第几次切换）：%+v", r)
	}
	if r.lastSeq.Seq != 42 {
		t.Fatalf("序号备忘应更新以便下次判 zombie：%+v", r.lastSeq)
	}
}

// 换线顺序是环形且跳过 tried；环形一圈全部失败 → 回到第 1 条 + 退避 + all_lines_failed。
func TestLiveSwitchRingAndBackoff(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/a.m3u8",
		env.lineSrv.URL + "/b.m3u8",
		env.lineSrv.URL + "/c.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key
	res, memo := probeRes(live.VerdictUnreach, "连接失败")

	// 0 → 1 → 2
	for want := 1; want <= 2; want++ {
		env.s.liveApplyProbe(key, want-1, env.ch, res, memo)
		env.s.liveApplyProbe(key, want-1, env.ch, res, memo)
		if r := env.ref(); r.line != want || r.lineSwitches != want {
			t.Fatalf("应环形换到线路 %d：%+v", want, r)
		}
	}
	// 2 再连坏两次：环形一圈全失败 → 回到第 1 条 + 退避
	env.s.liveApplyProbe(key, 2, env.ch, res, memo)
	env.s.liveApplyProbe(key, 2, env.ch, res, memo)
	r := env.ref()
	if r.line != 0 || r.lineSwitches != 3 {
		t.Fatalf("全失败应回到第 1 条：%+v", r)
	}
	if r.faultReason != "all_lines_failed" {
		t.Fatalf("全失败 fault_reason 应为 all_lines_failed：%+v", r)
	}
	if len(r.linesTried) != 0 {
		t.Fatalf("全失败应清空 tried：%+v", r.linesTried)
	}
	if !time.Now().Before(r.backoffUntil) || r.backoffStep != 1 {
		t.Fatalf("应进入第一档退避：%+v", r)
	}
	if !r.backoffUntil.Before(time.Now().Add(31 * time.Second)) {
		t.Fatalf("第一档退避应为 30s：%+v", r.backoffUntil)
	}

	// 退避期间 liveProbeTick 不起探测（probeInFlight 不置位、无副作用）
	before := env.lp.plays
	env.s.liveProbeTick()
	if env.probing() {
		t.Fatal("退避期间不该起探测")
	}
	if len(env.lp.plays) != len(before) {
		t.Fatal("退避期间不该有任何设备动作")
	}
}

// 全部失败的退避阶梯 30s → 1min → 2min → 5min 封顶；探测恢复 healthy 后清零。
func TestLiveBackoffLadder(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/a.m3u8",
		env.lineSrv.URL + "/b.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key
	res, memo := probeRes(live.VerdictDead, "HTTP 404")

	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		// 一整轮（两条线路 × 各 2 次判坏）触发一次 fullRound
		for round := 0; round < 2; round++ {
			env.s.liveApplyProbe(key, 0, env.ch, res, memo)
			env.s.liveApplyProbe(key, 0, env.ch, res, memo)
		}
		r := env.ref()
		got := time.Until(r.backoffUntil)
		step := i + 1
		if step > len(liveBackoffSteps) {
			step = len(liveBackoffSteps) // 阶梯封顶
		}
		if r.backoffStep != step || got < w-2*time.Second || got > w+time.Second {
			t.Fatalf("第 %d 轮全失败退避应 %s（step=%d）：%+v", i+1, w, r.backoffStep, r)
		}
	}

	// 探测恢复 healthy：退避与阶梯清零
	env.s.liveMu.Lock()
	env.s.live.playing = true
	env.s.liveMu.Unlock()
	okRes := live.ProbeResult{Verdict: live.VerdictLive, Seq: 5, Target: 10 * time.Second, Reason: "ok"}
	env.s.liveApplyProbe(key, 0, env.ch, okRes, live.SeqMemo{Seq: 5, Since: time.Now()})
	r := env.ref()
	if r.backoffStep != 0 || !r.backoffUntil.IsZero() || r.probeState != liveProbeHealthy || r.lastSeq.Seq != 5 {
		t.Fatalf("healthy 应清退避：%+v", r)
	}
}

// 探测判 live 但设备 status=0（用户主动停）→ halted，绝不换线；之后 tick 完全静默。
func TestLiveProbeHaltWhenDeviceStopped(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/a.m3u8",
		env.lineSrv.URL + "/b.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key

	// 先报一帧「在播」（真实设备起播后必然会有这一帧），再报停播：
	// 设备报 status=0（面板键/语音停的，服务端无法区分原因）
	env.s.liveSync(player.DeviceStatus{Status: 1})
	env.s.liveSync(player.DeviceStatus{Status: 0})
	if env.ref().playing {
		t.Fatal("status=0 应记为不在播")
	}
	// 源是好的：判 live。此时绝不能换线，只能 halted。
	okRes := live.ProbeResult{Verdict: live.VerdictLive, Seq: 9, Target: 10 * time.Second, Reason: "ok"}
	env.s.liveApplyProbe(key, 0, env.ch, okRes, live.SeqMemo{Seq: 9, Since: time.Now()})
	r := env.ref()
	if r.probeState != liveProbeHalted || r.faultReason != "halted" || !r.fault {
		t.Fatalf("设备停 + 源健康应 halted：%+v", r)
	}
	if r.lineSwitches != 0 || len(env.lp.plays) != 1 {
		t.Fatalf("halted 路径不该换线：switches=%d plays=%v", r.lineSwitches, env.lp.plays)
	}
	// halted 之后 tick 不再起探测
	env.s.liveProbeTick()
	if env.probing() {
		t.Fatal("halted 后不该再探测")
	}
}

var _ = player.DeviceStatus{} // 保持 player 导入（状态构造见各用例）

// 自动换线总开关关闭：连续判坏也只记录、不换线。
func TestLiveAutoSwitchDisabled(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/a.m3u8",
		env.lineSrv.URL + "/b.m3u8",
	})
	off := false
	env.s.app.liveKnobs.Store(newLiveKnobs(&config.LiveConfig{AutoLineSwitch: &off, ProbeSeconds: 20}))
	env.startsWith(t)
	key := env.ch.Key
	res, memo := probeRes(live.VerdictDead, "HTTP 404")

	env.s.liveApplyProbe(key, 0, env.ch, res, memo)
	env.s.liveApplyProbe(key, 0, env.ch, res, memo)
	env.s.liveApplyProbe(key, 0, env.ch, res, memo)
	r := env.ref()
	if r.line != 0 || r.probeState != liveProbeSuspect || r.lineSwitches != 0 {
		t.Fatalf("auto_line_switch=false 不该换线：%+v", r)
	}
	if !r.fault || r.faultReason != "source_dead" {
		t.Fatalf("关开关仍要记录故障：%+v", r)
	}
}

// 换线必须回查**当前**订阅快照里的 Channel（签名线路会过期）：换线用的是刷新后的新 URL。
func TestLiveSwitchRequeriesChannel(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/old-a.m3u8",
		env.lineSrv.URL + "/old-b.m3u8",
	})
	env.startsWith(t)

	// 订阅刷新：同名频道（Key 不变）的线路地址换成新的
	env.setLines([]string{
		env.lineSrv.URL + "/new-a.m3u8",
		env.lineSrv.URL + "/new-b.m3u8",
	})

	// 走真实 tick（探测 goroutine 里自己回查 Channel），两次判坏触发换线
	for i := 0; i < 2; i++ {
		env.s.liveMu.Lock()
		env.s.live.probeDue = time.Now().Add(-time.Second)
		env.s.live.backoffUntil = time.Time{}
		env.s.liveMu.Unlock()
		env.s.liveProbeTick()
		// 注意：换线成功的分支会 StartLive → lastProbeAt 被重置，只能等在途标记清掉
		waitsFor(t, func() bool { return !env.probing() }, "探测未完成")
	}
	waitsFor(t, func() bool { return env.ref().lineSwitches == 1 }, "应完成一次自动换线")
	last := env.lp.plays[len(env.lp.plays)-1]
	if !strings.HasSuffix(last, "/new-b.m3u8") {
		t.Fatalf("换线应使用刷新后的新地址（第 2 条），得到 %s", last)
	}
}

// 端到端 tick：探测到期才起探测、在途时不重复起（同一 session 只允许一个在途探测）。
func TestLiveProbeTickGating(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/slow-a.m3u8",
		env.lineSrv.URL + "/slow-b.m3u8",
	})
	env.lineDelay = 300 * time.Millisecond // 拖慢探测，保证在途窗口可观察
	env.startsWith(t)

	// 未到期（probeDue 在将来）：tick 不起探测
	env.s.liveMu.Lock()
	env.s.live.probeDue = time.Now().Add(10 * time.Second)
	env.s.liveMu.Unlock()
	env.s.liveProbeTick()
	if env.ref().probeInFlight {
		t.Fatal("未到期不该起探测")
	}

	// 到期：tick 起一次探测；在途期间紧接的第二次 tick 被挡掉
	env.s.liveMu.Lock()
	env.s.live.probeDue = time.Now().Add(-time.Second)
	env.s.liveMu.Unlock()
	env.s.liveProbeTick()
	if !env.probing() {
		t.Fatal("到期应起探测")
	}
	env.s.liveProbeTick()
	waitsFor(t, func() bool {
		r := env.ref()
		return !env.probing() && !r.lastProbeAt.IsZero()
	}, "探测未完成")
	// S2 恒 404 → 判坏一次 → suspect
	if r := env.ref(); r.probeState != liveProbeSuspect || r.badStreak != 1 {
		t.Fatalf("404 探测应记一次判坏：%+v", r)
	}
}

// PauseLive → halted；ResumeLive 清 halted 并重查频道拿新地址（长暂停后旧地址已过期）。
func TestLivePauseHaltsAndResumeRequeries(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/p-a.m3u8",
		env.lineSrv.URL + "/p-b.m3u8",
	})
	env.startsWith(t)

	if err := env.s.PauseLive(context.Background()); err != nil {
		t.Fatalf("PauseLive: %v", err)
	}
	if r := env.ref(); r.probeState != liveProbeHalted {
		t.Fatalf("暂停应直接 halted：%+v", r)
	}

	// 暂停期间订阅刷新换地址
	env.setLines([]string{
		env.lineSrv.URL + "/q-a.m3u8",
		env.lineSrv.URL + "/q-b.m3u8",
	})
	if err := env.s.ResumeLive(context.Background()); err != nil {
		t.Fatalf("ResumeLive: %v", err)
	}
	r := env.ref()
	if r.probeState != liveProbeProbing || r.fault {
		t.Fatalf("恢复应清 halted 回 probing：%+v", r)
	}
	if last := env.lp.plays[len(env.lp.plays)-1]; !strings.HasSuffix(last, "/q-a.m3u8") {
		t.Fatalf("恢复应重查快照拿新地址，得到 %s", last)
	}
}

// 热更新：管理页保存 live 块后，探测间隔与自动换线开关必须立刻生效。
// 运行期不写 a.cfg（那是启动期只读的），改用原子快照——否则 PUT 与 500ms
// 调度器的读取会构成数据竞态。
func TestLiveKnobsHotReload(t *testing.T) {
	env := newLiveSwitchEnv(t)
	// 测试环境没走 NewApp，模拟启动时的初始化
	env.s.app.liveKnobs.Store(newLiveKnobs(nil))
	if got := env.s.app.liveProbeInterval(); got != 20*time.Second {
		t.Fatalf("默认探测间隔应为 20s，得到 %v", got)
	}
	if !env.s.app.liveAutoSwitch() {
		t.Fatal("默认应开启自动换线")
	}

	off := false
	env.s.app.applyLiveConfig(&config.LiveConfig{ProbeSeconds: 45, AutoLineSwitch: &off})
	if got := env.s.app.liveProbeInterval(); got != 45*time.Second {
		t.Fatalf("热更新后间隔应为 45s，得到 %v", got)
	}
	if env.s.app.liveAutoSwitch() {
		t.Fatal("热更新后应关闭自动换线")
	}
	// 越界/零值归一化由 config.Normalize 负责，这里只保证兜底不会变成 0 间隔空转
	env.s.app.applyLiveConfig(&config.LiveConfig{})
	if got := env.s.app.liveProbeInterval(); got != 20*time.Second {
		t.Fatalf("零值应回落到默认 20s，得到 %v", got)
	}
}

// 起播失败（设备从没报过在播）必须照旧换线：这是本功能最主要的场景。
// 若把「status!=1」直接当成用户主动停，这条路会被 halt 掉，功能等于废掉。
func TestLiveStartFailureStillSwitches(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{
		env.lineSrv.URL + "/a.m3u8",
		env.lineSrv.URL + "/b.m3u8",
	})
	env.startsWith(t)
	key := env.ch.Key
	// 起播即失败：设备报 status=0，但本场从未报过在播
	env.s.liveSync(player.DeviceStatus{Status: 0})
	bad, memo := probeRes(live.VerdictDead, "HTTP 404")
	env.s.liveApplyProbe(key, 0, env.ch, bad, memo)
	env.s.liveApplyProbe(key, 0, env.ch, bad, memo)
	r := env.ref()
	if r.probeState == liveProbeHalted || r.faultReason == "halted" {
		t.Fatalf("起播失败不该 halt（必须换线）：%+v", r)
	}
	if r.line != 1 || r.lineSwitches != 1 {
		t.Fatalf("两次判坏后应换到线路 2：%+v", r)
	}
}

// 起播后第一帧就是 0（云端轮询可能拿到下发前的旧值）不能 halt：
// 那时 sawPlaying 还是 false，应继续探测，等设备真正起播。
func TestLiveStaleStoppedFrameDoesNotHalt(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.startsWith(t)
	env.s.liveSync(player.DeviceStatus{Status: 0})
	ok := live.ProbeResult{Verdict: live.VerdictLive, Seq: 7, Target: 10 * time.Second, Reason: "ok"}
	env.s.liveApplyProbe(env.ch.Key, 0, env.ch, ok, live.SeqMemo{Seq: 7, Since: time.Now()})
	if r := env.ref(); r.probeState != liveProbeHealthy || r.faultReason == "halted" {
		t.Fatalf("未证实曾播放过时不该判成用户停止：%+v", r)
	}
}

// SSE 变化签名必须包含 fault_reason：source_dead → halted（用户停播）时
// fault 仍是 true、line_switches 也不变，只靠布尔与计数推不出这一帧。
func TestStateSigIncludesLiveFaultReason(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.startsWith(t)
	env.s.liveMu.Lock()
	env.s.live.fault = true
	env.s.live.faultReason = "source_dead"
	env.s.liveMu.Unlock()
	sig := env.s.stateSig()

	env.s.liveMu.Lock()
	env.s.live.faultReason = "halted"
	env.s.liveMu.Unlock()
	if env.s.stateSig() == sig {
		t.Fatal("fault_reason 变化必须改变签名，否则前端红标停在旧原因")
	}
}

// setBody 直接替换订阅内容并刷新快照（用于构造多频道/多分组的场景）。
func (env *liveSwitchEnv) setBody(body string) {
	env.t.Helper()
	env.subBody.Store(body)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := env.s.app.liveSvc.Refresh(ctx); err != nil {
		env.t.Fatalf("Refresh: %v", err)
	}
}

func (env *liveSwitchEnv) channel(name string) *live.Channel {
	env.t.Helper()
	for _, c := range env.s.app.liveSvc.Snapshot().Channels() {
		if c.Name == name {
			return c
		}
	}
	env.t.Fatalf("快照里找不到频道 %q", name)
	return nil
}

// 换台：分组内环形，不跨组；组内只有一个频道时是空操作。
func TestLiveStepSwitchesWithinGroup(t *testing.T) {
	env := newLiveSwitchEnv(t)
	u := func(n string) string { return env.lineSrv.URL + "/" + n + ".m3u8" }
	env.setBody("#EXTM3U\n" +
		fmt.Sprintf("#EXTINF:-1 group-title=\"央视\",CCTV1\n%s\n", u("cctv1")) +
		fmt.Sprintf("#EXTINF:-1 group-title=\"央视\",CCTV2\n%s\n", u("cctv2")) +
		fmt.Sprintf("#EXTINF:-1 group-title=\"卫视\",卫视1\n%s\n", u("ws1")))
	c1, c2 := env.channel("CCTV1"), env.channel("CCTV2")

	if err := env.s.StartLive(context.Background(), c1, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.s.LiveStep(context.Background(), 1); err != nil {
		t.Fatalf("下一频道: %v", err)
	}
	if got := env.ref().ch.Key; got != c2.Key {
		t.Fatalf("应切到 CCTV2，实际 key=%s", got)
	}
	if last := env.lp.plays[len(env.lp.plays)-1]; last != u("cctv2") {
		t.Fatalf("应下发 CCTV2 的地址，实际 %s", last)
	}
	// 组内环形：CCTV2 的下一个回到 CCTV1，而不是跨到「卫视1」
	if err := env.s.LiveStep(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got := env.ref().ch.Key; got != c1.Key {
		t.Fatalf("组内应环形回到 CCTV1，实际 key=%s", got)
	}
	// 反向同理
	if err := env.s.LiveStep(context.Background(), -1); err != nil {
		t.Fatal(err)
	}
	if got := env.ref().ch.Key; got != c2.Key {
		t.Fatalf("上一频道应回到 CCTV2，实际 key=%s", got)
	}
}

func TestLiveStepSingleChannelIsNoop(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.startsWith(t)
	plays := len(env.lp.plays)
	if err := env.s.LiveStep(context.Background(), 1); err != nil {
		t.Fatalf("组内只有一个频道应为空操作，实际报错：%v", err)
	}
	if len(env.lp.plays) != plays {
		t.Fatalf("空操作不该重新下发，plays %d → %d", plays, len(env.lp.plays))
	}
}

// live.media 是 WebUI 与 HA 共用的元数据口径；display 决定三行的映射。
func TestLiveMediaViewDisplayModes(t *testing.T) {
	ch := &live.Channel{Name: "CCTV13新闻", Group: "央视", Sub: "JIAHUI"}
	prog := map[string]any{"now": map[string]any{"title": "共同关注"}}

	got := liveMediaView(ch, prog, config.LiveDisplayChannel)
	if got["title"] != "CCTV13新闻" || got["artist"] != "央视" || got["album"] != "JIAHUI" {
		t.Fatalf("频道优先口径不符：%v", got)
	}

	got = liveMediaView(ch, prog, config.LiveDisplayProgram)
	if got["title"] != "共同关注" || got["artist"] != "CCTV13新闻" || got["album"] != "央视" {
		t.Fatalf("节目优先口径不符：%v", got)
	}

	// 节目优先但没有节目单：回退到频道口径，不要空标题
	got = liveMediaView(ch, nil, config.LiveDisplayProgram)
	if got["title"] != "CCTV13新闻" {
		t.Fatalf("无节目单应回退频道口径：%v", got)
	}
}

func TestLivePayloadDisplayAndGroupPos(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.startsWith(t)
	env.s.app.liveKnobs.Store(newLiveKnobs(&config.LiveConfig{
		Display: config.LiveDisplayProgram, ProbeSeconds: 3,
	}))
	lv, ok := env.s.livePayload()
	if !ok {
		t.Fatal("直播态应有 livePayload")
	}
	if lv["display"] != config.LiveDisplayProgram {
		t.Fatalf("payload 应带 display=program，实际 %v", lv["display"])
	}
	if lv["group_index"] != 0 || lv["group_total"] != 1 {
		t.Fatalf("分组信息不符：index=%v total=%v", lv["group_index"], lv["group_total"])
	}
	media, _ := lv["media"].(map[string]any)
	if media["title"] != "CCTV测试" {
		t.Fatalf("无节目单时 media.title 应回退频道名，实际 %v", media)
	}
}

// 展示口径变化必须改变 SSE 签名，否则前端/HA 收不到新元数据帧。
func TestStateSigIncludesLiveDisplay(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.startsWith(t)
	env.s.app.liveKnobs.Store(newLiveKnobs(&config.LiveConfig{Display: config.LiveDisplayChannel}))
	sig := env.s.stateSig()
	env.s.app.liveKnobs.Store(newLiveKnobs(&config.LiveConfig{Display: config.LiveDisplayProgram}))
	if env.s.stateSig() == sig {
		t.Fatal("display 变化必须改变签名")
	}
}

// 设备停止 + 源也判坏：不能直接判定为用户停手，必须继续走换线/重播。
// 2026-12-04 事故：订阅源重启把设备打停，源恢复后设备没自己重连，
// 旧逻辑「设备一停就 halted」让退避/换线完全没机会跑。
func TestLiveDeviceStoppedWithDeadSourceStillSwitches(t *testing.T) {
	env := newLiveSwitchEnv(t)
	env.setLines([]string{env.lineSrv.URL + "/a.m3u8", env.lineSrv.URL + "/b.m3u8"})
	env.startsWith(t)
	env.s.liveSync(player.DeviceStatus{Status: 1})
	env.s.liveSync(player.DeviceStatus{Status: 3})
	if env.ref().playing {
		t.Fatal("status=3 应记为不在播")
	}

	dead, memo := probeRes(live.VerdictDead, "HTTP 502")
	env.s.liveApplyProbe(env.ch.Key, 0, env.ch, dead, memo)
	r := env.ref()
	if r.probeState == liveProbeHalted || r.faultReason == "halted" {
		t.Fatalf("源也坏时不能判 halted：%+v", r)
	}
	if r.badStreak != 1 {
		t.Fatalf("第一次判坏应只记 streak=1，实际 %d", r.badStreak)
	}

	// 第二次判坏：正常换到线路 2 并重新下发（playing 乐观置真）
	env.s.liveApplyProbe(env.ch.Key, 0, env.ch, dead, memo)
	r = env.ref()
	if r.probeState == liveProbeHalted {
		t.Fatal("第二次判坏应换线而不是 halted")
	}
	if r.line != 1 {
		t.Fatalf("应换到线路 2，实际 line=%d", r.line)
	}
	if !r.playing {
		t.Fatal("换线后应重新下发（playing=true）")
	}
	if last := env.lp.plays[len(env.lp.plays)-1]; last != env.lineSrv.URL+"/b.m3u8" {
		t.Fatalf("应下发线路 2，实际 %s", last)
	}
}
