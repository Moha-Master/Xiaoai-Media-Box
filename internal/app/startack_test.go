package app

import (
	"context"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// ackPlayer 只记录被下发了几次：起播确认的补发路径要数这个。
type ackPlayer struct {
	plays int
	last  int64
}

func (p *ackPlayer) Play(ctx context.Context, url string, t netease.Track) error {
	p.plays++
	p.last = t.ID
	return nil
}
func (p *ackPlayer) Pause(ctx context.Context) error         { return nil }
func (p *ackPlayer) Resume(ctx context.Context) error        { return nil }
func (p *ackPlayer) Next(ctx context.Context) error          { return nil }
func (p *ackPlayer) Prev(ctx context.Context) error          { return nil }
func (p *ackPlayer) Stop(ctx context.Context) error          { return nil }
func (p *ackPlayer) Volume(ctx context.Context, v int) error { return nil }
func (p *ackPlayer) Seek(ctx context.Context, ms int) error  { return nil }
func (p *ackPlayer) Describe() string                        { return "ack-stub" }

// newAckSession 造一台「推送模式 + 单曲下发」的音箱：推送模式才有设备真值，
// 起播确认才该生效。
func newAckSession(n int) (*Session, *ackPlayer) {
	pl := &ackPlayer{}
	q := queue.NewQueue(queue.LoopList)
	tracks := make([]netease.Track, n)
	for i := range tracks {
		tracks[i] = netease.Track{ID: int64(i + 1), Name: "t", Duration: 200000}
	}
	q.Replace(tracks, "test", 0)
	s := &Session{
		app:        &App{urlFn: func(id int64) (string, int, error) { return "u", 600, nil }},
		speaker:    config.SpeakerConfig{ID: "spk", Name: "spk", StatusMode: "push"},
		player:     pl,
		q:          q,
		pushTim:    pushTimingFromConfig(config.SpeakerConfig{StatusMode: "push"}),
		probeEvery: 5 * time.Second,
		pushedTo:   -1,
	}
	s.tracker = newPlayTracker(config.Config{Scrobble: boolTrue(), ScrobbleMinSeconds: 1},
		func(netease.PlayReport) {})
	return s, pl
}

func boolTrue() *bool { b := true; return &b }

// 下发后设备报"空闲"：这首歌还没被认领，不能当成播完切下一首。
func TestStartAckBlocksFakeTrackAdvance(t *testing.T) {
	s, _ := newAckSession(3)
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	s.expectStart(1, "t")
	if !s.awaitingStart() {
		t.Fatal("下发后应处于待确认")
	}
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 0})
	if s.q.Index() != 0 {
		t.Fatalf("未确认时不该切歌，index=%d", s.q.Index())
	}
	if !s.q.View(0).Playing {
		t.Fatal("待确认期间播放态不该被改")
	}
}

// 设备认领之后，同样的空闲帧就是真的"播完了"，照旧推进。
func TestStartAckConfirmedThenIdleAdvances(t *testing.T) {
	s, _ := newAckSession(3)
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	s.expectStart(1, "t")
	s.confirmStart(1, "t")
	if s.awaitingStart() {
		t.Fatal("确认后不该再待确认")
	}
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 0})
	if s.q.Index() != 1 {
		t.Fatalf("确认后的空闲帧应判播完，index=%d", s.q.Index())
	}
}

// 超时先补发一次，补发还不认就判失败：队列停在原地、这一笔不计播放时长。
func TestStartAckRetryThenFault(t *testing.T) {
	s, pl := newAckSession(3)
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	s.devProgressSeen.Store(true) // 这台机器的回读带进度：起播确认才该生效
	s.expectStart(1, "t")
	// 让 tracker 先累计一点（模拟"服务端以为在播"）
	s.tracker.observe(s.q.View(0), false, time.Now())
	s.pendStart.due = time.Now().Add(-time.Second)
	s.checkStartAck(context.Background())
	if pl.plays != 1 {
		t.Fatalf("超时应补发一次，实际下发 %d 次", pl.plays)
	}
	if s.awaitingStart() == false {
		t.Fatal("补发后应继续待确认")
	}
	if _, ok := s.startFaultInfo(); ok {
		t.Fatal("第一次超时不该直接判失败")
	}

	s.pendStart.due = time.Now().Add(-time.Second)
	s.checkStartAck(context.Background())
	f, ok := s.startFaultInfo()
	if !ok {
		t.Fatal("补发仍无应答应判起播失败")
	}
	if f["song_id"].(int64) != 1 {
		t.Fatalf("失败应指向当前曲：%v", f)
	}
	if s.q.View(0).Playing {
		t.Fatal("起播失败后应停在暂停态，不许继续跑")
	}
	if s.q.Index() != 0 {
		t.Fatalf("失败不该切歌，index=%d", s.q.Index())
	}
	if s.tracker.cur != nil {
		t.Fatal("这段假播放必须被丢弃而不是记账")
	}

	// 设备后来认领了这首歌 → 失败标记自动解除
	s.confirmStart(1, "t")
	if _, ok := s.startFaultInfo(); ok {
		t.Fatal("设备接上后应解除失败标记")
	}
}

// 队列换了别的歌（清列表、跳到别处）：挂着的"起播失败"必须跟着作废，
// 否则 HA / WebUI 会一直红着一条已经过期的结论。
func TestStartFaultExpiresWithQueue(t *testing.T) {
	s, _ := newAckSession(3)
	s.devProgressSeen.Store(true)
	s.q.MarkPlaying()
	s.expectStart(1, "t")
	s.pendStart.due = time.Now().Add(-time.Second)
	s.checkStartAck(context.Background())
	s.pendStart.due = time.Now().Add(-time.Second)
	s.checkStartAck(context.Background())
	if _, ok := s.startFaultInfo(); !ok {
		t.Fatal("前置条件：应处于起播失败")
	}
	s.q.Jump(2) // 换到别的歌
	if _, ok := s.startFaultInfo(); ok {
		t.Fatal("当前曲已变，失败结论应作废")
	}
}

// 设备把歌写进了 audio_id 也报了 status=1，但位置/时长恒为 0（取不到直链、
// 一个字节都没放出来）：这不算确认，否则就会被"设备自己以为在播"骗过去。
func TestStartAckNeedsProgress(t *testing.T) {
	s, _ := newAckSession(2)
	s.q.MarkPlaying()
	s.expectStart(1, "t")
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 1, AudioID: "1"})
	if !s.awaitingStart() {
		t.Fatal("零进度的认领不该算确认")
	}
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 1, AudioID: "1", Position: 3000, Duration: 200000})
	if s.awaitingStart() {
		t.Fatal("有进度后应算确认")
	}
}

// 通道里从来没有进度信息（原厂机 + 云端回读的常见形态）：没有判据就不能判失败，
// 只能清掉待确认并提示一次，绝不把用户能正常听的歌停掉。
func TestStartAckSkipsWhenNoProgressCapability(t *testing.T) {
	s, pl := newAckSession(2)
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	s.expectStart(1, "t")
	s.pendStart.due = time.Now().Add(-time.Second)
	s.checkStartAck(context.Background())
	if _, ok := s.startFaultInfo(); ok {
		t.Fatal("看不见进度时不该判起播失败")
	}
	if pl.plays != 0 {
		t.Fatalf("不该补发，实际下发 %d 次", pl.plays)
	}
	if s.awaitingStart() {
		t.Fatal("对账不适用时应清掉待确认，别每拍都判")
	}
	// 空闲帧照旧按"播完"处理（行为回退到改动前）
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 0})
	if s.q.Index() != 1 {
		t.Fatalf("回退后应正常接歌，index=%d", s.q.Index())
	}
}

// 纯本地推算（status_mode=none，没有探针）没有对账依据：不判、不卡。
func TestStartAckSkippedWithoutDeviceTruth(t *testing.T) {
	s, _ := newAckSession(2)
	s.speaker.StatusMode = "none"
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	s.expectStart(1, "t")
	if s.awaitingStart() {
		t.Fatal("没有设备真值通道时不该登记待确认")
	}
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 0})
	if s.q.Index() != 1 {
		t.Fatalf("应照旧按播完处理，index=%d", s.q.Index())
	}
}
