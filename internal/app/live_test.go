package app

import (
	"context"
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
	mu      sync.Mutex
	plays   []string
	stops   int
	pauses  int
	resumes int
	status  player.DeviceStatus
	stDelay bool // 忽略 player 是 noop 检查
}

func (p *livePlayer) Play(ctx context.Context, url string, t netease.Track) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plays = append(p.plays, url)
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
	if s.live.probeState == liveProbeHalted {
		t.Fatal("设备在播不该 halted")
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
