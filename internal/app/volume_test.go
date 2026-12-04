package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// volPlayer 记录下发过的音量与最大并发数（设备侧 ssh 并发握手会被直接 reset）。
type volPlayer struct {
	player.Player
	mu       sync.Mutex
	vols     []int
	inflight int
	maxIn    int
}

func (p *volPlayer) Volume(ctx context.Context, v int) error {
	p.mu.Lock()
	p.inflight++
	if p.inflight > p.maxIn {
		p.maxIn = p.inflight
	}
	p.vols = append(p.vols, v)
	p.mu.Unlock()
	time.Sleep(10 * time.Millisecond) // 放大并发窗口
	p.mu.Lock()
	p.inflight--
	p.mu.Unlock()
	return nil
}

func (p *volPlayer) snapshot() ([]int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.vols...), p.maxIn
}

// 同一个目标音量不应重复下发（拖动滑块/重复请求会打成一片）。
func TestSetVolumeDedupesSameValue(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp

	for i := 0; i < 5; i++ {
		if err := s.SetVolume(context.Background(), 30); err != nil {
			t.Fatal(err)
		}
	}
	vols, _ := vp.snapshot()
	if len(vols) != 1 {
		t.Fatalf("同值音量应只下发一次，实际 %v", vols)
	}
}

// 并发请求必须串行下发：ssh 播放器一次操作一条连接，并发握手会被设备 reset。
func TestSetVolumeSerializesConcurrentRequests(t *testing.T) {
	s, _ := newLiveSession(t)
	vp := &volPlayer{Player: player.NewNoop()}
	s.player = vp

	var wg sync.WaitGroup
	for v := 1; v <= 8; v++ {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			if err := s.SetVolume(context.Background(), v); err != nil {
				t.Errorf("SetVolume(%d): %v", v, err)
			}
		}(v)
	}
	wg.Wait()

	vols, maxIn := vp.snapshot()
	if maxIn != 1 {
		t.Fatalf("音量下发应串行，最大并发 %d", maxIn)
	}
	if len(vols) == 0 {
		t.Fatal("应至少下发一次")
	}
	// 最终逻辑音量必须是最后落地的那个值（顺序由锁保证，不在这里断言具体数字）
	if got, _ := s.VolumeState(); got < 1 || got > 8 {
		t.Fatalf("最终音量不在请求范围内：%d", got)
	}
}
