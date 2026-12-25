package app

import (
	"context"
	"time"
)

const (
	// 音量 / 进度的高频合并窗口。静默后执行，持续拖动时最迟 maxDelay 落地一次：
	// 既能把一串连续目标收成一个值，又不会让拖动过程长时间没有实际反馈。
	volCoalesceQuiet    = 200 * time.Millisecond
	volCoalesceMaxDelay = 500 * time.Millisecond
	volApplyTimeout     = 20 * time.Second

	seekCoalesceQuiet    = 120 * time.Millisecond
	seekCoalesceMaxDelay = 350 * time.Millisecond
	seekApplyTimeout     = 15 * time.Second
)

func (s *Session) initCoalescers() {
	s.coalesceOnce.Do(func() {
		s.volQ.init(volCoalesceQuiet, volCoalesceMaxDelay, volApplyTimeout, s.SetVolume)
		s.seekQ.init(seekCoalesceQuiet, seekCoalesceMaxDelay, seekApplyTimeout,
			func(ctx context.Context, pos int) error {
				// 与其它轻命令（pause/stop）、导航批次共用 execMu，顺序按到达批次排。
				s.execMu.Lock()
				defer s.execMu.Unlock()
				if s.isDLNA() {
					// 投屏没有设备侧 seek：带 -ss 重启转码管线再重新下发。
					return s.startDLNAAt(ctx, "", "", "", pos)
				}
				if err := s.Seek(ctx, pos); err != nil {
					return err
				}
				s.probeSoon("进度跳转")
				return nil
			})
	})
}

// RequestVolume 是 /api/volume 的入口：目标值先进行时间窗口合并，窗口内只有
// 最后一个值会真正下发到设备。返回最终设备状态（同值已被 SetVolume 合并）。
func (s *Session) RequestVolume(ctx context.Context, v int) (int, bool, error) {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	s.initCoalescers()
	res := s.volQ.submit(ctx, v)
	if res.err != nil {
		return 0, false, res.err
	}
	vol, muted := s.VolumeState()
	return vol, muted, nil
}

// RequestVolumeDelta 把增量接在「尚未落地的最新目标」上：连续 +1 在合并窗口里
// 累计成净增量，而不会每次都从设备已落地的旧音量重新加。
func (s *Session) RequestVolumeDelta(ctx context.Context, delta int) (int, bool, error) {
	s.initCoalescers()
	s.volDeltaMu.Lock()
	base, ok := s.volQ.latest()
	if !ok {
		base, _ = s.VolumeState()
	}
	vol, muted, err := s.RequestVolume(ctx, base+delta)
	s.volDeltaMu.Unlock()
	return vol, muted, err
}

// CancelPendingVolume 丢弃未下发的音量目标并等待正在执行的一批结束。
// 静音切换前调用，避免延迟落地的音量把刚设好的静音又改回去。
func (s *Session) CancelPendingVolume() {
	s.initCoalescers()
	s.volQ.cancelAndWait()
}

// RequestSeek 是 /api/seek 的入口：高频/连发的目标按时间窗口合并，
// 只执行最后一次跳转（相邻目标在同一条流上本来就没有分别落地的意义）。
func (s *Session) RequestSeek(ctx context.Context, pos int) error {
	s.initCoalescers()
	return s.seekQ.submit(ctx, pos).err
}
