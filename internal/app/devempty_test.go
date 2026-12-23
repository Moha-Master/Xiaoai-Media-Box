package app

import (
	"context"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// 暂停期间设备引擎被清空（进程重启 / 整机重启）：
// 空闲帧把 devEmpty 记上；resume 不能走普通 Resume（对空引擎是空操作），
// 必须重新下发当前曲。
func TestResumeAfterDeviceEmptyRedispatches(t *testing.T) {
	s, _ := newAckSession(3)
	s.q.MarkPlaying()
	s.q.SyncPosition(80000, true)
	s.expectStart(1, "t")
	s.confirmStart(1, "t")
	// 用户暂停，随后设备进程重启：设备报「无曲目 + 已停」
	s.q.MarkPaused()
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 0})
	if !s.devEmpty.Load() {
		t.Fatal("空闲帧应记下设备引擎已空")
	}
	// resume：应重新下发（非窗口模式走 startCurrent → Play），而不是空操作 Resume
	pl := &ackPlayer{}
	s.player = pl
	if _, err := s.resumePending(context.Background()); err != nil {
		t.Fatalf("resumePending: %v", err)
	}
	if pl.plays == 0 {
		t.Fatal("设备引擎已空时 resume 必须重新下发，而不是空操作 Resume")
	}
	if s.devEmpty.Load() {
		t.Fatal("重推后 devEmpty 应清除")
	}
}

// 正常暂停（设备仍持有 audio_id）不记 devEmpty，resume 仍走普通 Resume。
func TestPausedWithResidueDoesNotMarkEmpty(t *testing.T) {
	s, _ := newAckSession(3)
	s.q.MarkPlaying()
	s.expectStart(1, "t")
	s.confirmStart(1, "t")
	s.q.MarkPaused()
	// 暂停态正常帧：status=2 + 当前曲残留
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 2, AudioID: "1"})
	if s.devEmpty.Load() {
		t.Fatal("暂停态带 audio_id 残留不是引擎已空")
	}
}
