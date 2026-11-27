package app

import (
	"strings"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/sshcred"
)

// 缺 SSH 凭据必须报错，不能悄悄降级成 noop（会让用户以为在播、还会写假播放记录）。
func TestNewPlayerSSHWithoutCredsFails(t *testing.T) {
	sp := config.SpeakerConfig{ID: "bedroom", Name: "卧室", Control: "ssh", SSHHost: "root@192.168.1.202"}
	p, err := newPlayer(sp, config.XiaomiConfig{}, sshcred.File{})
	if err == nil {
		t.Fatalf("缺凭据应报错，得到 %v", p)
	}
	if p != nil {
		t.Fatalf("失败时不应返回播放器，得到 %v", p)
	}
	if !strings.Contains(err.Error(), "SSH 凭据") {
		t.Fatalf("错误信息应点明凭据：%v", err)
	}
}

func TestNewPlayerUnknownControlFails(t *testing.T) {
	if _, err := newPlayer(config.SpeakerConfig{ID: "x", Name: "x", Control: "bogus"}, config.XiaomiConfig{}, nil); err == nil {
		t.Fatal("未知 control 应报错")
	}
}

// 只有配置里显式写 control=noop 才允许 noop。
func TestNewPlayerExplicitNoop(t *testing.T) {
	p, err := newPlayer(config.SpeakerConfig{ID: "x", Name: "x", Control: "noop"}, config.XiaomiConfig{}, nil)
	if err != nil {
		t.Fatalf("显式 noop 不应报错：%v", err)
	}
	if !player.IsNoop(p) {
		t.Fatalf("应返回 noop，得到 %v", p)
	}
}
