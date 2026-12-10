package app

import (
	"context"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

func TestExternalStateEnhancedShell(t *testing.T) {
	_, s, _ := newWindowTestSession(t, 5, queue.LoopList, 5)
	ctx := context.Background()

	// 1. 增强壳上报 source="app"，status=1 → 激活外部内容（米家音乐）
	st := player.DeviceStatus{
		Status:    1,
		Source:    "app",
		AudioType: "MUSIC",
		AudioID:   "2867665181549265285",
	}
	s.syncWithDevice(ctx, st)

	if !s.isExternalActive() {
		t.Fatal("source=app 且 status=1 应激活外部内容")
	}
	ext, ok := s.externalPayload()
	if !ok || ext["source"] != "app" || ext["label"] != "米家音乐" || ext["playing"] != true {
		t.Fatalf("externalPayload 不符合预期: %+v", ext)
	}
	p := s.statePayload(ctx, false)
	if p["mode"] != "external" {
		t.Fatalf("mode 应为 external，实际为 %v", p["mode"])
	}

	// 2. 外部内容暂停（status=2）
	st.Status = 2
	s.syncWithDevice(ctx, st)
	if !s.isExternalActive() {
		t.Fatal("status=2 时外部内容应保持激活态（暂停）")
	}
	ext, _ = s.externalPayload()
	if ext["playing"] != false || ext["status"] != 2 {
		t.Fatalf("暂停态不符合预期: %+v", ext)
	}

	// 3. 增强壳上报 source="music" → 清除外部状态
	st = player.DeviceStatus{
		Status:    1,
		Source:    "music",
		AudioType: "MUSIC",
		AudioID:   "1",
	}
	s.syncWithDevice(ctx, st)
	if s.isExternalActive() {
		t.Fatal("source=music 应清除外部状态")
	}
	p = s.statePayload(ctx, false)
	if p["mode"] != "music" {
		t.Fatalf("mode 应切回 music，实际为 %v", p["mode"])
	}

	// 4. 增强壳上报 overlay=true（TTS/报时）→ 不激活外部内容
	st = player.DeviceStatus{
		Status:    1,
		Source:    "tts",
		AudioType: "TTS",
		Overlay:   true,
	}
	s.syncWithDevice(ctx, st)
	if s.isExternalActive() {
		t.Fatal("Overlay 不应激活外部内容")
	}
}

func TestExternalStateStockShell(t *testing.T) {
	_, s, _ := newWindowTestSession(t, 5, queue.LoopList, 5)
	ctx := context.Background()

	// 队列里只有 id=1..5
	// 1. 原厂机上报未知的 audio_id=999999 → 能确定不是我们的，报“未知内容”
	st := player.DeviceStatus{
		Status:  1,
		AudioID: "999999",
	}
	s.syncWithDevice(ctx, st)
	if !s.isExternalActive() {
		t.Fatal("原厂机陌生 audio_id 应激活外部内容")
	}
	ext, ok := s.externalPayload()
	if !ok || ext["source"] != "unknown" || ext["label"] != "未知内容" {
		t.Fatalf("未知内容 payload 不符: %+v", ext)
	}

	// 2. 原厂机上报空 audio_id 且 status=1（如 TTS、报时）→ 什么都不宣称
	s.clearExternal()
	st = player.DeviceStatus{
		Status:  1,
		AudioID: "",
	}
	s.syncWithDevice(ctx, st)
	if s.isExternalActive() {
		t.Fatal("无 audio_id 时原厂机什么都不宣称，不该激活外部内容")
	}

	// 3. 原厂机上报队列内的 audio_id=1 → 自有音乐，不报未知内容
	s.q.Reset()
	s.q.Append([]netease.Track{{ID: 100, Name: "Song"}})
	s.q.Jump(0)
	st = player.DeviceStatus{
		Status:  1,
		AudioID: "100",
	}
	s.syncWithDevice(ctx, st)
	if s.isExternalActive() {
		t.Fatal("自有 audio_id 不应激活外部内容")
	}
}

func TestExternalStateEmptyQueueDetection(t *testing.T) {
	_, s, _ := newWindowTestSession(t, 0, queue.LoopList, 5)
	ctx := context.Background()

	// 队列为空（v.Current == nil）
	if s.q.Len() != 0 {
		t.Fatal("队列应为空")
	}

	// 此时设备放外部音乐（如米家 App）
	st := player.DeviceStatus{
		Status:  1,
		Source:  "app",
		AudioID: "2867665181549265285",
	}
	s.syncWithDevice(ctx, st)
	if !s.isExternalActive() {
		t.Fatal("队列为空时外部播放也必须能被捕获")
	}
	ext, _ := s.externalPayload()
	if ext["label"] != "米家音乐" {
		t.Fatalf("label 期望 米家音乐，得到 %v", ext["label"])
	}

	// 设备停止 (status=0) → 外部内容自动清除
	st.Status = 0
	s.syncWithDevice(ctx, st)
	if s.isExternalActive() {
		t.Fatal("设备停止时外部内容应自动清除")
	}
}

// TestExternalStateStockOwnResidueAfterStop 复现 2026-12-08 bedroom 实测到的误报路径：
// 原厂壳 `player_play_operation stop` 只回 code 0，状态可以长期停在 2、
// play_song_detail 整段残留；而服务端 `/api/stop` 已把权威队列清空。
// 此时那枚 id 同时满足「陌生 id + status≠0」，必须靠 lastOwnID 认成自有残留，
// 不能报「未知内容」抢占（用户点了停止却看到"未知内容在播"）。
func TestExternalStateStockOwnResidueAfterStop(t *testing.T) {
	_, s, _ := newWindowTestSession(t, 3, queue.LoopList, 3)
	ctx := context.Background()

	// 1. 设备认领自有曲目 id=2 → 记下 lastOwnID，且不进外部态
	s.syncWithDevice(ctx, player.DeviceStatus{Status: 1, AudioID: "2", Position: 30000, Duration: 200000})
	if s.isExternalActive() {
		t.Fatal("自有曲目不该进外部态")
	}
	if got := s.lastOwnID.Load(); got != 2 {
		t.Fatalf("认领自有曲目后 lastOwnID 应为 2，实际 %d", got)
	}

	// 2. 用户停止：服务端清空队列，设备仍挂着同一枚 id 的暂停残留
	s.q.Reset()
	s.syncWithDevice(ctx, player.DeviceStatus{Status: 2, AudioID: "2", Position: 30000, Duration: 200000})
	if s.isExternalActive() {
		t.Fatal("自有内容残留（stop 后 status=2）不得报成未知内容")
	}
	if _, ok := s.externalPayload(); ok {
		t.Fatal("external 载荷不应出现")
	}

	// 3. 换成真正陌生的 id（外部投屏）→ 仍然要报未知内容：修复不许吞掉真抢占
	s.syncWithDevice(ctx, player.DeviceStatus{Status: 1, AudioID: "999999", Position: 1000, Duration: 200000})
	if !s.isExternalActive() {
		t.Fatal("陌生 audio_id 仍应报未知内容")
	}
	if ext, _ := s.externalPayload(); ext["label"] != "未知内容" {
		t.Fatalf("label 应为「未知内容」，实际 %v", ext["label"])
	}

	// 4. 设备落回 0 → 清除
	s.syncWithDevice(ctx, player.DeviceStatus{Status: 0, AudioID: "999999"})
	if s.isExternalActive() {
		t.Fatal("status=0 应清除外部态")
	}
}

func TestExternalStateSignatureChanges(t *testing.T) {
	_, s, _ := newWindowTestSession(t, 2, queue.LoopList, 2)
	ctx := context.Background()

	sig0 := s.stateSig()

	// 触发外部播放
	s.syncWithDevice(ctx, player.DeviceStatus{
		Status: 1,
		Source: "dlna",
	})
	sig1 := s.stateSig()
	if sig1 == sig0 {
		t.Fatal("外部内容激活时 stateSig 必须改变")
	}

	// 外部暂停
	s.syncWithDevice(ctx, player.DeviceStatus{
		Status: 2,
		Source: "dlna",
	})
	sig2 := s.stateSig()
	if sig2 == sig1 {
		t.Fatal("外部内容暂停时 stateSig 必须改变")
	}

	// 设备停播
	s.syncWithDevice(ctx, player.DeviceStatus{
		Status: 0,
		Source: "dlna",
	})
	sig3 := s.stateSig()
	if sig3 == sig2 {
		t.Fatal("外部内容停播时 stateSig 必须改变")
	}
}
