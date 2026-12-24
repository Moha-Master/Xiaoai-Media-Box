package app

import (
	"strconv"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/relay"
)

// TestSeekFreezeRelease 验证 seek 冻结的解除条件（B站 seek 风暴事故的回归）：
// 旧流的残留帧（audio_id 不匹配）不得解除冻结；起播进行中（castBusy）不得
// 解除；当前内容的帧到达才解除；归属永远对不上时有超时保险丝。
func TestSeekFreezeRelease(t *testing.T) {
	_, s := newTestPushApp()
	stream := &relay.Stream{ID: "00112233445566778899aabb"}
	cid := dlnaAudioID(stream)
	if cid == 0 {
		t.Fatal("dlnaAudioID 应为非零")
	}
	s.cast = &castRef{stream: stream, uri: "http://x/u", metadata: "", title: "t",
		startedAt: time.Now(), playing: true, offset: 60_000}

	// 冻结回拨 5s：push 模式的设备帧时刻是秒精度，必须保证「帧比冻结新」，
	// 否则时间条件本身就holds住冻结，测不到归属校验。
	backdate := func(d time.Duration) {
		s.seekFreezeAt.Store(time.Now().Add(-d).UnixNano())
		s.seekFreezePos.Store(60_000)
	}
	feed := func(audioID string, posMs int) {
		s.updateDeviceStatus(player.DeviceStatus{Status: 1, AudioID: audioID, Position: posMs})
	}

	// 冻结期间状态保持 PLAYING（不覆盖成 TRANSITIONING——B站实测会停读位置）。

	// ① 旧流残留帧（audio_id 不匹配、时间更新）：不得解除。
	backdate(5 * time.Second)
	feed(strconv.FormatInt(cid-1, 10), 5_000)
	st := s.dlnaStatus()
	if st.State != "PLAYING" || st.Position != 60*time.Second {
		t.Fatalf("残留帧不应解除冻结：state=%s pos=%v", st.State, st.Position)
	}

	// ② 起播进行中（castBusy）：即使帧归属匹配也不得解除。
	s.castBusy.Store(true)
	feed(strconv.FormatInt(cid, 10), 3_000)
	if st := s.dlnaStatus(); st.Position != 60*time.Second {
		t.Fatalf("castBusy 期间应保持冻结：pos=%v", st.Position)
	}

	// ③ 当前内容的帧 + 起播完成：解除，位置 = 设备位置 + offset（+插值）。
	s.castBusy.Store(false)
	feed(strconv.FormatInt(cid, 10), 3_000)
	st = s.dlnaStatus()
	if st.Position < 63*time.Second || st.Position > 65*time.Second {
		t.Fatalf("解除后位置应 ≈63s（offset 60s + 设备 3s + 插值），got %v", st.Position)
	}

	// ④ 超时保险丝：归属永远对不上时也必须强制解除（防显示永久卡死）。
	backdate(seekFreezeMaxAge + time.Second)
	feed(strconv.FormatInt(cid-1, 10), 5_000)
	if st := s.dlnaStatus(); st.Position < 62*time.Second {
		t.Fatalf("超时保险丝应强制解除冻结：pos=%v", st.Position)
	}

	// ⑤ 设备不报 audio_id（空串）：跳过归属校验，新帧即解除（老固件兼容）。
	backdate(5 * time.Second)
	feed("", 2_000)
	if st := s.dlnaStatus(); st.Position < 61*time.Second {
		t.Fatalf("设备不报 audio_id 时应按旧规则解除：pos=%v", st.Position)
	}
}

// TestDlnaAudioID 校验 audio_id 派生：16 位流 id → 8e15+ 十进制串，
// 与壳侧 %lld 回报格式一致；异常 id 返回 0（调用方跳过归属校验）。
func TestDlnaAudioID(t *testing.T) {
	st := &relay.Stream{ID: "00112233445566778899aabb"}
	got := dlnaAudioID(st)
	// 按定义重算：8e15 + 流 id 前 12 位 hex。
	base := int64(8_000_000_000_000_000)
	sid, _ := strconv.ParseUint("001122334455", 16, 64)
	want := base + int64(sid)
	if got != want {
		t.Fatalf("dlnaAudioID = %d, want %d", got, want)
	}
	if dlnaAudioID(nil) != 0 || dlnaAudioID(&relay.Stream{ID: "zz"}) != 0 {
		t.Fatal("异常流 id 应返回 0")
	}
}

// TestSeekFreezePositionCeiling 验证 instant seek 场景：流与 audio_id 不变，
// 旧引擎残留帧（旧位置 + 新 offset，恒 ≥ 冻结值）超出冻结值 60s 时不得解除；
// 新帧（视图 0-based，只高出几秒）才解除。
func TestSeekFreezePositionCeiling(t *testing.T) {
	_, s := newTestPushApp()
	stream := &relay.Stream{ID: "aabbccddeeff001122334455"}
	cid := dlnaAudioID(stream)
	s.cast = &castRef{stream: stream, uri: "http://x/u", metadata: "", title: "t",
		startedAt: time.Now(), playing: true, offset: 600_000} // 用户从 10:00 回拖到…不对，offset=10min
	s.seekFreezeAt.Store(time.Now().Add(-5 * time.Second).UnixNano())
	s.seekFreezePos.Store(600_000)

	feed := func(posMs int) {
		s.updateDeviceStatus(player.DeviceStatus{Status: 1, AudioID: strconv.FormatInt(cid, 10), Position: posMs})
	}
	// ① 残留帧：旧引擎位置 30min → 显示 30min+10min=40min，远超冻结值 10min+60s。
	feed(1_800_000)
	if st := s.dlnaStatus(); st.Position != 600*time.Second {
		t.Fatalf("高位置残留帧不应解除冻结：pos=%v", st.Position)
	}
	// ② 新帧：视图 0-based、刚起播 → 显示 10min+3s，解除。
	feed(3_000)
	if st := s.dlnaStatus(); st.Position < 601*time.Second {
		t.Fatalf("新帧应解除冻结：pos=%v", st.Position)
	}
}
