package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/live"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// livePlayer 记录设备侧 Play/Stop，并暴露一个可控的 DeviceStatus 供 liveSync 对账。
type livePlayer struct {
	mu          sync.Mutex
	plays       []string
	liveSources [][]string
	liveKeys    []string
	stops       int
	pauses      int
	resumes     int
	status      player.DeviceStatus
	stDelay     bool // 忽略 player 是 noop 检查
}

func (p *livePlayer) Play(ctx context.Context, url string, t netease.Track) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plays = append(p.plays, url)
	return nil
}
func (p *livePlayer) PlayLive(ctx context.Context, url string, sources []string, key string, t netease.Track) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plays = append(p.plays, url)
	p.liveSources = append(p.liveSources, append([]string(nil), sources...))
	p.liveKeys = append(p.liveKeys, key)
	return nil
}
func (p *livePlayer) Pause(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauses++
	return nil
}
func (p *livePlayer) Resume(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumes++
	return nil
}
func (p *livePlayer) Next(ctx context.Context) error { return nil }
func (p *livePlayer) Prev(ctx context.Context) error { return nil }
func (p *livePlayer) Stop(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops++
	return nil
}
func (p *livePlayer) Seek(ctx context.Context, ms int) error  { return nil }
func (p *livePlayer) Volume(ctx context.Context, v int) error { return nil }
func (p *livePlayer) Describe() string                        { return "livePlayer" }
func (p *livePlayer) Status(ctx context.Context) (player.DeviceStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, nil
}

func sampleChannel(t *testing.T) *live.Channel {
	t.Helper()
	m3u := "#EXTM3U x-tvg-url=\"https://x/epg.xml\"\n" +
		"#EXTINF:-1 tvg-id=\"CCTV1综合\" tvg-logo=\"https://x/c1.png\" group-title=\"央视\",CCTV1综合\n" +
		"https://x/cctv1.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"CCTV1综合\" group-title=\"央视\",CCTV1综合\n" +
		"https://x/cctv1-b.m3u8\n"
	pl, err := live.ParseM3U("家", strings.NewReader(m3u))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pl.Channels() {
		if c.Name == "CCTV1综合" {
			return c
		}
	}
	t.Fatal("no channel")
	return nil
}

func newLiveSession(t *testing.T) (*Session, *livePlayer) {
	t.Helper()
	lp := &livePlayer{}
	app := &App{cfg: config.Config{Window: 5}}
	s := &Session{
		app:        app,
		speaker:    config.SpeakerConfig{ID: "sp", Name: "sp"},
		player:     lp,
		q:          queue.NewQueue(queue.LoopList),
		probeEvery: 5 * time.Second,
		pushedTo:   -1,
	}
	return s, lp
}

// newSessionForRelay 是 newLiveSession 的变体：挂在给定 App 上（中继测试要
// 真实的 relayP / liveSvc / PublicBase）。
func newSessionForRelay(t *testing.T, a *App) *Session {
	t.Helper()
	lp := &livePlayer{}
	s := &Session{
		app:        a,
		speaker:    config.SpeakerConfig{ID: "sp", Name: "sp"},
		player:     lp,
		q:          queue.NewQueue(queue.LoopList),
		probeEvery: 5 * time.Second,
		pushedTo:   -1,
	}
	a.sessions = map[string]*Session{"sp": s}
	a.order = []string{"sp"}
	return s
}

func TestLiveStartClearsMusicAndOverwrites(t *testing.T) {
	s, lp := newLiveSession(t)
	// 先摆一段正在播的音乐队列
	s.q.Replace([]netease.Track{{ID: 1, Duration: 200000}, {ID: 2, Duration: 200000}}, "test", 0)
	s.q.MarkPlaying()

	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatalf("StartLive: %v", err)
	}
	if !s.isLive() {
		t.Fatal("应进入直播态")
	}
	// 音乐队列被清空、心动/待同步标记被复位
	if v := s.q.View(0); v.Current != nil {
		t.Fatalf("起直播应清空音乐队列，仍在播 %v", v.Current.ID)
	}
	// 设备应收到一次 Play，URL = 第一条线路
	if len(lp.plays) != 1 || lp.plays[0] != "https://x/cctv1.m3u8" {
		t.Fatalf("Play 下发不符：%v", lp.plays)
	}
	// 停止直播会 player.Stop 并退出直播态。
	// 计数为 2：StartLive 接管时停了正在播的音乐一次，StopLive 关直播又停一次。
	if !s.StopLive(context.Background()) {
		t.Fatal("StopLive 应返回 true")
	}
	if s.isLive() {
		t.Fatal("StopLive 后不该还是直播态")
	}
	if lp.stops != 2 {
		t.Fatalf("接管停乐 + 关直播各一次，共 2 次 Stop，得到 %d", lp.stops)
	}
}

func TestLiveLineSelection(t *testing.T) {
	s, lp := newLiveSession(t)
	ch := sampleChannel(t)
	if len(ch.Lines) != 2 {
		t.Fatalf("样本应有 2 条线路，得到 %d", len(ch.Lines))
	}
	if err := s.StartLive(context.Background(), ch, 1); err != nil {
		t.Fatalf("StartLive line=1: %v", err)
	}
	if lp.plays[len(lp.plays)-1] != "https://x/cctv1-b.m3u8" {
		t.Fatalf("应下发第二条线路：%v", lp.plays)
	}
	if err := s.StartLive(context.Background(), ch, 5); err == nil {
		t.Fatal("越界线路应报错")
	}
}

func TestLivePayloadShape(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	lv, ok := s.livePayload()
	if !ok {
		t.Fatal("直播态应有 livePayload")
	}
	if lv["name"] != "CCTV1综合" || lv["group"] != "央视" || lv["sub"] != "家" {
		t.Fatalf("直播元信息不符：%v", lv)
	}
	if lv["lines"] != 2 || lv["line"] != 0 {
		t.Fatalf("线路数不符：%v", lv)
	}
	if _, ok := lv["logo"].(string); !ok {
		t.Error("应有台标字段（前端映射为封面）")
	}
}

// 设备不可达时 live 块不能宣称「正在播」——必须与顶层 unreachable 自洽，
// 否则只读 live 块的消费者会看到 mode=live + playing=true 的矛盾快照
// （HA/WebUI 在顶层兜底，但 payload 自身也要一致，见 livePayload 注释）。
func TestLivePayloadUnreachableNotPlaying(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	if lv, ok := s.livePayload(); !ok || lv["playing"] != true {
		t.Fatalf("在线时 live.playing 应为 true：%v", lv)
	}
	// 模拟设备静默被判离线（正常由 checkPushLiveness 置位）
	s.unreachable.Store(true)
	if lv, ok := s.livePayload(); !ok || lv["playing"] != false {
		t.Fatalf("不可达时 live.playing 应兜底为 false（且仍处直播态）：%v", lv)
	}
	out := s.statePayload(context.Background(), false)
	if out["unreachable"] != true || out["mode"] != "live" {
		t.Fatalf("离线时应 unreachable=true 且 mode=live，实际 %v/%v", out["unreachable"], out["mode"])
	}
	if lv2, _ := out["live"].(map[string]any); lv2 == nil || lv2["playing"] != false {
		t.Fatalf("不可达时 live 块的 playing 应为 false：%v", out["live"])
	}
}

func TestLiveMusicActionExitsLive(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	// 模拟用户点「播放某首歌」→ Replace + startCurrent 会覆盖直播
	s.q.Replace([]netease.Track{{ID: 42, Duration: 1000}}, "test", 0)
	// startCurrent 走 noop 之外的真实 player 需要 app.resolve；这里直接测 exitLive 语义
	s.exitLive("测试音乐覆盖")
	if s.isLive() {
		t.Fatal("exitLive 后应退出直播态")
	}
}

// 直播暂停/恢复：暂停停设备；恢复必须重新下发同一个流（回到直播最新进度），
// 不能走 player.Resume —— 那会从暂停时的缓冲位置继续。
func TestLivePauseResumeReplaysLatest(t *testing.T) {
	s, lp := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseLive(context.Background()); err != nil {
		t.Fatalf("PauseLive: %v", err)
	}
	if lp.pauses != 1 {
		t.Fatalf("应调用一次 player.Pause，得到 %d", lp.pauses)
	}
	if lv, ok := s.livePayload(); !ok || lv["playing"] != false {
		t.Fatalf("暂停后 live.playing 应为 false：%v", lv)
	}
	if err := s.ResumeLive(context.Background()); err != nil {
		t.Fatalf("ResumeLive: %v", err)
	}
	if lp.resumes != 0 {
		t.Fatalf("直播恢复不该用 player.Resume（会从旧缓冲续播），调用 %d 次", lp.resumes)
	}
	if len(lp.plays) != 2 || lp.plays[1] != lp.plays[0] {
		t.Fatalf("恢复应重发同一个流地址：%v", lp.plays)
	}
	if lv, ok := s.livePayload(); !ok || lv["playing"] != true {
		t.Fatalf("恢复后 live.playing 应为 true：%v", lv)
	}
}

// liveSync 对账：直播态真机只报 status（无 audio_id/进度），这里只验证
// 「设备真值说在播」会被记进 liveRef.playing（halted 判定的唯一输入）。
func TestLiveSyncTracksPlaying(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	st := player.DeviceStatus{Status: 1, AudioID: strconv.FormatInt(ch.SynthID(), 10), Position: 3000}
	s.liveSync(st)
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if !s.live.playing {
		t.Fatalf("status=1 应记为在播：%+v", s.live)
	}
	if s.live.fault {
		t.Fatal("设备在播不该有故障标记")
	}
}

// 云端通道只给 status、audio_id 恒空：照样记播放态（真机实测直播态只有 status 可看）。
func TestLiveSyncCloudNoFalseStall(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	// 没有 track_id 的帧也照记（真机直播态只有 status 一个字段可看）
	s.liveSync(player.DeviceStatus{Status: 1})
	s.liveMu.Lock()
	if !s.live.playing {
		s.liveMu.Unlock()
		t.Fatal("status=1 应视为在播")
	}
	s.liveMu.Unlock()
	// 设备报 0（用户面板停了）→ playing=false。探测判 live 时会因此 halted，
	// 而不是换线（见 live_switch_test.go 的 TestLiveProbeHaltWhenDeviceStopped）。
	s.liveSync(player.DeviceStatus{Status: 0})
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.live.playing {
		t.Fatal("status=0 应记为不在播")
	}
}

func TestLiveSchedulerSkipsMusicAdvance(t *testing.T) {
	// 直播态下即便设备回报「播完」，也不该自动接歌（队列已空，本来就没得接）
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	// 断言队列确实为空（音乐被接管清空），advanceByTimer 会因 Current==nil 直接返回
	if s.q.Len() != 0 {
		t.Fatalf("直播态队列应为空，得到 %d", s.q.Len())
	}
	// 手动调 advanceByTimer 不应 panic / 不应改动
	s.advanceByTimer(context.Background())
	if s.isLive() == false {
		t.Fatal("advanceByTimer 不该退出直播态")
	}
}

// 直播换线/同频道重播必须先停旧管线再下发：设备侧旧管线占着 ALSA 时直接换
// URL 会让新管线 open 失败（ENOMEM）并卡在 status=1 不出声（2026-12-04 实测）。
func TestLiveSwitchStopsOldPipelineFirst(t *testing.T) {
	s, lp := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	if lp.stops != 0 {
		t.Fatalf("首次起播不该 Stop，实际 %d", lp.stops)
	}
	if err := s.StartLive(context.Background(), ch, 1); err != nil {
		t.Fatal(err)
	}
	if lp.stops != 1 {
		t.Fatalf("同频道换线应先 Stop 旧管线一次，实际 %d", lp.stops)
	}
	if len(lp.plays) != 2 || lp.plays[1] != "https://x/cctv1-b.m3u8" {
		t.Fatalf("第二条线路应正常下发：%v", lp.plays)
	}
}

func TestLiveStartSendsAllSources(t *testing.T) {
	s, lp := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 1); err != nil {
		t.Fatal(err)
	}
	if len(lp.liveSources) != 1 || len(lp.liveSources[0]) != 2 {
		t.Fatalf("应把整组线路下发：%v", lp.liveSources)
	}
	if lp.liveSources[0][0] != "https://x/cctv1.m3u8" || lp.liveSources[0][1] != "https://x/cctv1-b.m3u8" {
		t.Fatalf("线路顺序不符：%v", lp.liveSources[0])
	}
	if lp.liveKeys[0] != ch.Key {
		t.Fatalf("应带频道 Key：%q != %q", lp.liveKeys[0], ch.Key)
	}
	if lp.plays[0] != "https://x/cctv1-b.m3u8" {
		t.Fatalf("起播 URL 应为指定线路：%v", lp.plays)
	}
}

func TestLiveSyncDeviceReportedFailover(t *testing.T) {
	s, _ := newLiveSession(t)
	ch := sampleChannel(t)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	// 设备切到第 2 条、正在切源中
	s.liveSync(player.DeviceStatus{
		Status: 0, LiveState: "switching", LiveLine: 1, LiveLines: 2,
		LiveLineSwitches: 1, LiveTriedMask: 1,
	})
	lv, _ := s.livePayload()
	if lv["line"] != 1 || lv["state"] != "switching" || lv["line_switches"] != 1 {
		t.Fatalf("切源状态镜像不符：%v", lv)
	}
	if lv["fault"] != true || lv["fault_reason"] != "source_failed" {
		t.Fatalf("切源故障标记不符：%v", lv)
	}
	if tried, _ := lv["lines_tried"].([]int); len(tried) != 1 || tried[0] != 0 {
		t.Fatalf("已试线路不符：%v", lv["lines_tried"])
	}
	// 新线路恢复播放：故障清除，切换计数保留
	s.liveSync(player.DeviceStatus{
		Status: 1, LiveState: "playing", LiveLine: 1, LiveLines: 2,
		LiveLineSwitches: 1, LiveTriedMask: 1,
	})
	lv, _ = s.livePayload()
	if lv["playing"] != true || lv["fault"] != false || lv["fault_reason"] != "" {
		t.Fatalf("恢复播放后状态不符：%v", lv)
	}
	if lv["line_switches"] != 1 {
		t.Fatalf("换线计数应保留：%v", lv["line_switches"])
	}
	// 全部失败退避
	s.liveSync(player.DeviceStatus{
		Status: 0, LiveState: "backoff", LiveLine: 1, LiveLines: 2,
		LiveLineSwitches: 1, LiveTriedMask: 3,
	})
	lv, _ = s.livePayload()
	if lv["fault"] != true || lv["fault_reason"] != "all_lines_failed" {
		t.Fatalf("退避故障标记不符：%v", lv)
	}
	// 用户主动停：halted
	s.liveSync(player.DeviceStatus{Status: 0, LiveState: "stopped", LiveLine: 1, LiveLines: 2, LiveLineSwitches: 1})
	lv, _ = s.livePayload()
	if lv["state"] != "stopped" || lv["fault_reason"] != "halted" {
		t.Fatalf("用户停止状态不符：%v", lv)
	}
	// 恢复播放后 line_switches 增量累计（设备新会话计数从 0 重新涨回 1 不重复计）
	s.liveSync(player.DeviceStatus{
		Status: 1, LiveState: "playing", LiveLine: 1, LiveLines: 2, LiveLineSwitches: 1,
	})
	if lv, _ = s.livePayload(); lv["line_switches"] != 1 {
		t.Fatalf("同会话重报不应重复累加：%v", lv["line_switches"])
	}
}

func TestDeviceLiveSourcesEndpoint(t *testing.T) {
	s, _ := newLiveSession(t)
	m3u := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"CCTV1\" group-title=\"央视\",CCTV1\nhttps://x/a.m3u8\n" +
		"#EXTINF:-1 tvg-id=\"CCTV1\" group-title=\"央视\",CCTV1\nhttps://x/b.m3u8\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(m3u))
	}))
	defer srv.Close()
	s.app.liveSvc = live.NewService([]live.Subscription{{Name: "测试源", URL: srv.URL + "/sub.m3u"}})
	if err := s.app.liveSvc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ch := s.app.liveSvc.Snapshot().Channels()[0]
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	s.app.sessions = map[string]*Session{"sp": s}
	s.app.order = []string{"sp"}
	req := httptest.NewRequest("GET", "/api/device/live-sources?speaker=sp&key="+ch.Key, nil)
	rec := httptest.NewRecorder()
	s.app.hDeviceLiveSources(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK    bool     `json:"ok"`
		Lines []string `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || len(out.Lines) != 2 || out.Lines[1] != "https://x/b.m3u8" {
		t.Fatalf("响应不符：%+v", out)
	}
	// 当前不在播的频道 Key → 409
	bad := httptest.NewRequest("GET", "/api/device/live-sources?speaker=sp&key=other", nil)
	rec2 := httptest.NewRecorder()
	s.app.hDeviceLiveSources(rec2, bad)
	if rec2.Code != 409 {
		t.Fatalf("非在播频道应 409，得到 %d", rec2.Code)
	}
}
