package player

import "testing"

// 覆盖层参数是设备侧分支选择的关键（只有 type=1/11 走 stash/restore，
// 其余 type 会插队列跳歌），钉死形状防止回归。
func TestOverlayPayload(t *testing.T) {
	p := OverlayPayload("https://ha/api/tts_proxy/x.mp3", 8000)
	if p["url"] != "https://ha/api/tts_proxy/x.mp3" {
		t.Errorf("url = %v", p["url"])
	}
	if p["type"] != 1 {
		t.Errorf("type = %v（必须是 1：覆盖层分支）", p["type"])
	}
	if p["media"] != "mibrain" {
		t.Errorf("media = %v（必须是 mibrain）", p["media"])
	}
	if p["auth"] != false {
		t.Errorf("auth = %v（必须 false：外部 URL 不拼设备授权）", p["auth"])
	}
	if p["duration"] != 8000 {
		t.Errorf("duration = %v", p["duration"])
	}

	// duration<=0 不下发（设备按引擎结束判定覆盖层完毕）
	p2 := OverlayPayload("https://ha/x.mp3", 0)
	if _, ok := p2["duration"]; ok {
		t.Errorf("duration=0 不应下发：%v", p2)
	}
}

// noop 不实现 OverlayPlayer：服务端据此给出明确的"不支持"，不静默装死。
func TestNoopNotOverlayPlayer(t *testing.T) {
	if _, ok := interface{}(NewNoop()).(OverlayPlayer); ok {
		t.Fatal("noop 不应实现 OverlayPlayer")
	}
}
