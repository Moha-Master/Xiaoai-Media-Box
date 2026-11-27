package player

import "testing"

func TestIsNoop(t *testing.T) {
	if !IsNoop(NewNoop()) {
		t.Fatal("NewNoop() 应被识别为 noop")
	}
	// 其它实现（ssh / cloud / 测试桩）都算真实播放器
	if IsNoop(nil) {
		t.Fatal("nil 不应被识别为 noop")
	}
}
