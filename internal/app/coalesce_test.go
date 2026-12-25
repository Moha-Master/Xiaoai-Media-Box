package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// RequestVolume 按时间窗口合并：一串不同的值（HA 滑块停顿点）只下发最后一个。
func TestRequestVolumeCoalescesBurst(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, v := range []int{10, 20, 30} {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			_, _, err := s.RequestVolume(context.Background(), v)
			errs <- err
		}(v)
		time.Sleep(20 * time.Millisecond) // 保证提交顺序：后续目标覆盖前值
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("RequestVolume: %v", err)
		}
	}
	vols, _ := vp.snapshot()
	if len(vols) != 1 || vols[0] != 30 {
		t.Fatalf("合并后应只下发最终值 30，实际 %v", vols)
	}
}

// 增量请求要接在「尚未落地的最新目标」上，不能从设备旧值重复累加。
func TestRequestVolumeDeltaUsesPendingTarget(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp

	done := make(chan error, 1)
	go func() {
		_, _, err := s.RequestVolume(context.Background(), 30)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)

	if _, _, err := s.RequestVolumeDelta(context.Background(), -5); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	vols, _ := vp.snapshot()
	if len(vols) != 1 || vols[0] != 25 {
		t.Fatalf("30 尚在合并窗口时 -5 应落到 25（而非旧值减 5），实际 %v", vols)
	}
}

// 静音前丢弃还没落地的音量目标：延迟的音量不能把刚设好的静音改回去。
func TestCancelPendingVolumeBeforeMute(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp

	wait := make(chan struct{})
	go func() {
		defer close(wait)
		_, _, _ = s.RequestVolume(context.Background(), 40)
	}()
	time.Sleep(20 * time.Millisecond)
	s.CancelPendingVolume()
	if err := s.SetMute(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	<-wait

	vols, _ := vp.snapshot()
	if len(vols) != 1 || vols[0] != 0 {
		t.Fatalf("静音后只应有音量 0 下发，实际 %v", vols)
	}
}

// RequestSeek 同样合并连发的目标，只执行最后落点。
func TestRequestSeekCoalescesBurst(t *testing.T) {
	s, _ := newLiveSession(t)
	sp := &seekPlayer{Player: player.NewNoop()}
	s.player = sp
	s.q.Replace([]netease.Track{{ID: 1, Name: "test", Duration: 200_000}}, "test", 0)

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, pos := range []int{10_000, 20_000, 30_000} {
		wg.Add(1)
		go func(pos int) {
			defer wg.Done()
			errs <- s.RequestSeek(context.Background(), pos)
		}(pos)
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("RequestSeek: %v", err)
		}
	}
	got := sp.snapshot()
	if len(got) != 1 || got[0] != 30_000 {
		t.Fatalf("合并后应只执行最后落点 30000ms，实际 %v", got)
	}
	if view := s.q.View(0); view.PositionMs != 30_000 {
		t.Fatalf("队列位置应同步到 30000，实际 %d", view.PositionMs)
	}
}

// 批次执行失败时，这一批等待中的调用方都应拿到错误（不能静默吞掉）。
func TestCoalescerPropagatesApplyError(t *testing.T) {
	s, _ := newLiveSession(t)
	s.player = &failVolPlayer{Player: player.NewNoop(), err: errors.New("boom")}

	if _, _, err := s.RequestVolume(context.Background(), 50); err == nil {
		t.Fatal("设备下发失败应返回错误")
	}
}

// hVolume 端点仍保持 HTTP 语义：合并后返回最终状态，失败返回 502。
func TestHVolumeUsesCoalescer(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp
	a := &App{sessions: map[string]*Session{"sp": s}, order: []string{"sp"}}

	req := httptest.NewRequest(http.MethodPost, "/api/volume?speaker=sp", strings.NewReader(`{"value":42}`))
	rec := httptest.NewRecorder()
	a.hVolume(rec, req)
	if rec.Code != 200 {
		t.Fatalf("hVolume code=%d body=%s", rec.Code, rec.Body.String())
	}
	vols, _ := vp.snapshot()
	if len(vols) != 1 || vols[0] != 42 {
		t.Fatalf("hVolume 未合并生效：%v", vols)
	}
}

type seekPlayer struct {
	player.Player
	mu    sync.Mutex
	seeks []int
}

func (p *seekPlayer) Seek(_ context.Context, positionMs int) error {
	p.mu.Lock()
	p.seeks = append(p.seeks, positionMs)
	p.mu.Unlock()
	return nil
}

func (p *seekPlayer) snapshot() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.seeks...)
}

type failVolPlayer struct {
	player.Player
	err error
}

func (p *failVolPlayer) Volume(context.Context, int) error { return p.err }
