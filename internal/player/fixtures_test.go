// 真机抓包 fixture 回归。
//
// 这里锁的不是「解析出多少字段」，而是**字段不存在时的零值语义**——那是原厂机
// 一切判定分支的地基。每条断言都在注释里写了「改坏会发生什么」，因为这类回归
// 的共性是：改 ParseStatus 的人以为加了个方便的默认值，结果某台设备上的功能静默消失。
//
// 文件来源（都是 `ubus call mediaplayer ...` 的原始输出，未做整理）：
//
//	stock_*    原厂 mediaplayer（198067B，md5 47bdc99b…，ROM 1.82.10）/ bedroom 刷增强壳前
//	enhanced_* 自研壳（121812B，md5 b5609c33…）/ living 播放中、bedroom 刷机后空闲
//
// 想补新形态：原厂壳随时可取（mount -t squashfs -o ro /dev/nand0p3 /mnt 跑 /mnt/usr/bin/mediaplayer），
// 直接把 ubus 输出整段存成 testdata 下的文件，别手抄进 .go（转义层数一错就等于没测）。
package player

import (
	"os"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("读取 fixture %s 失败：%v", name, err)
	}
	return raw
}

// 原厂空闲态：只有 status/volume/loop_type 三个字段。
// 这是原厂机上出现频率最高的一帧（音箱没在放东西时每次回读都是它）。
func TestFixtureStockIdle(t *testing.T) {
	st, err := ParseStatus(fixture(t, "stock_idle_play_status.json"))
	if err != nil {
		t.Fatalf("原厂空闲帧解析失败：%v", err)
	}
	if st.Status != 0 || st.Playing() {
		t.Errorf("status=%d playing=%v，期望 0/false", st.Status, st.Playing())
	}
	if st.Volume != 30 || st.LoopType != 1 {
		t.Errorf("volume=%d loop=%d，期望 30/1", st.Volume, st.LoopType)
	}
	if st.AudioID != "" || st.TrackID() != 0 {
		t.Errorf("audio_id=%q trackID=%d，空闲帧不该有曲目身份", st.AudioID, st.TrackID())
	}
	// 能力位完全不存在 → 必须让调用方分辨出「不知道」而不是「不支持」。
	// 误判成 WindowPull=true 的后果：服务端彻底不再推窗，而原厂设备永远不会自己拉，
	// 现象是长队列只播头 20 首循环，且日志一条错误都没有。
	if st.WindowPullSet {
		t.Error("WindowPullSet 应为 false：原厂帧里没有 window_pull 字段")
	}
	if st.WindowPull {
		t.Error("WindowPull 应为 false")
	}
	// Source 必须是空串，不能是 "music" / "idle" 之类的默认值。
	// 后果：external.go 的增强壳分支按 source 精确切 app/dlna/bt/url，
	// 一旦原厂机也带上非空 source，就会被推进那条分支，外部内容从此不再上报。
	if st.Source != "" {
		t.Errorf("Source=%q，原厂帧没有 source，必须保持空串", st.Source)
	}
	if st.AudioType != "" {
		t.Errorf("AudioType=%q，原厂空闲帧没有 audio_type", st.AudioType)
	}
	// Loadmore 空串与 "none" 语义不同：空串是「这台设备没告诉我」，
	// "none" 是「壳明确说没有续页通道」。排查方向完全不同，不要混。
	if st.Loadmore != "" {
		t.Errorf("Loadmore=%q，原厂帧不该有这个字段", st.Loadmore)
	}
	if st.Overlay {
		t.Error("Overlay 应为 false")
	}
}

// 原厂 player_get_context：注意 device_player_status 是嵌套对象，
// 而空闲时整段没有 audio_meta——这正是「原厂机上 TTS / DLNA / 裸 URL 无法区分」的根因。
func TestFixtureStockIdleContext(t *testing.T) {
	st, err := ParseStatus(fixture(t, "stock_idle_context.json"))
	if err != nil {
		t.Fatalf("原厂 context 帧解析失败：%v", err)
	}
	if st.Status != 0 || st.Volume != 30 {
		t.Errorf("status=%d volume=%d，期望 0/30", st.Status, st.Volume)
	}
	if st.AudioID != "" {
		t.Errorf("AudioID=%q，空闲 context 没有 audio_meta", st.AudioID)
	}
	if st.Source != "" || st.WindowPullSet || st.Loadmore != "" {
		t.Error("context 帧同样不该带出壳的能力位")
	}
	// Raw 里能看到原厂独有的记账字段，说明解析没有把陌生结构整体丢弃。
	if _, ok := st.Raw["device_player_status"]; !ok {
		t.Error("Raw 丢了 device_player_status，嵌套对象解析可能被短路")
	}
}

// 自研壳空闲态：能力位齐全，且明确报 source=idle、loadmore=none。
func TestFixtureEnhancedIdle(t *testing.T) {
	st, err := ParseStatus(fixture(t, "enhanced_idle_play_status.json"))
	if err != nil {
		t.Fatalf("增强壳空闲帧解析失败：%v", err)
	}
	if !st.WindowPullSet || !st.WindowPull {
		t.Errorf("WindowPullSet=%v WindowPull=%v，期望 true/true", st.WindowPullSet, st.WindowPull)
	}
	if st.Source != "idle" {
		t.Errorf("Source=%q，期望 idle", st.Source)
	}
	if st.Loadmore != "none" {
		t.Errorf("Loadmore=%q，期望 none（空闲时没有自有窗口，none 是正常的）", st.Loadmore)
	}
	if st.AudioType != "MUSIC" {
		t.Errorf("AudioType=%q，期望 MUSIC（壳报字符串，不是 int）", st.AudioType)
	}
	if st.Overlay {
		t.Error("Overlay 应为 false")
	}
	if st.Volume != 24 || st.LoopType != 2 {
		t.Errorf("volume=%d loop=%d，期望 24/2", st.Volume, st.LoopType)
	}
}

// 自研壳播放态：字段**分散在外层与 play_song_detail 两层**——
// 身份/进度在子对象里，能力位（window_pull/source/audio_type/loadmore）在外层。
// 这是真机上最容易改坏的一种形态：只改一层就会让另一层取不到值。
func TestFixtureEnhancedPlaying(t *testing.T) {
	st, err := ParseStatus(fixture(t, "enhanced_playing_play_status.json"))
	if err != nil {
		t.Fatalf("增强壳播放帧解析失败：%v", err)
	}
	if st.Status != 1 || !st.Playing() {
		t.Errorf("status=%d playing=%v，期望 1/true", st.Status, st.Playing())
	}
	if st.AudioID != "2009845320" {
		t.Errorf("AudioID=%q，期望来自 play_song_detail 的 2009845320", st.AudioID)
	}
	if st.Position != 52843 || st.Duration != 230256 {
		t.Errorf("position=%d duration=%d，期望 52843/230256（都来自子对象）", st.Position, st.Duration)
	}
	// 子对象没有 global_id → TrackID 必须回退到 audio_id，否则对账认领不到曲目。
	if st.TrackID() != 2009845320 {
		t.Errorf("TrackID=%d，期望回退 audio_id 得到 2009845320", st.TrackID())
	}
	if !st.WindowPullSet || !st.WindowPull {
		t.Error("window_pull 在外层，必须仍然取到")
	}
	if st.Source != "music" || st.Loadmore != "server" {
		t.Errorf("source=%q loadmore=%q，期望 music/server", st.Source, st.Loadmore)
	}
	if st.AudioType != "MUSIC" {
		t.Errorf("AudioType=%q，期望 MUSIC", st.AudioType)
	}
	if st.MediaType != 3 {
		t.Errorf("MediaType=%d，期望 3", st.MediaType)
	}
	// track_list 是设备本地窗口（20 首），不属于 DeviceStatus 的字段，
	// 但必须留在 Raw 里——排查窗口续页时唯一的现场证据。
	if _, ok := st.Raw["track_list"]; !ok {
		t.Error("Raw 丢了 track_list，窗口续页排障会失去依据")
	}
}

// 自研壳播放态的 context：audio_id 藏在 audio_meta 里，而 ParseStatus **不读** audio_meta。
// 这是有意的事实记录：想拿曲目身份只能问 player_get_play_status，
// 拿 context 当状态源会稳定得到「陌生 audio_id」，进而被误判成外部内容抢占。
func TestFixtureEnhancedPlayingContext(t *testing.T) {
	st, err := ParseStatus(fixture(t, "enhanced_playing_context.json"))
	if err != nil {
		t.Fatalf("增强壳 context 帧解析失败：%v", err)
	}
	if st.AudioID != "" {
		t.Errorf("AudioID=%q：ParseStatus 设计上不读 audio_meta，若变成非空说明有人改了取法", st.AudioID)
	}
	if st.Volume != 25 {
		t.Errorf("Volume=%d，期望 25", st.Volume)
	}
	// context 不带能力位，空闲/播放都一样。
	if st.WindowPullSet {
		t.Error("context 帧没有 window_pull，WindowPullSet 应为 false")
	}
	if meta, ok := st.Raw["audio_meta"].(map[string]any); !ok {
		t.Error("Raw 丢了 audio_meta（cp.name 是判断来源的线索）")
	} else if cp, ok := meta["cp"].(map[string]any); !ok || cp["name"] != "wangyiyun" {
		t.Errorf("audio_meta.cp 形态与预期不符：%v", meta["cp"])
	}
}
