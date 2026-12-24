package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// key_file 必须跟着 token_file 走：给绝对路径的 token_file、不给 key_file 时，
// 密钥不能落到进程 cwd（曾经因为 Default 预置了相对路径而踩过）。
func TestKeyFileDerivedFromTokenFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "cfg.json")
	tokenPath := filepath.Join(dir, "auth.json")
	cfgObj := map[string]any{
		"cookie_file": "c.json",
		"speakers": []map[string]any{
			{"id": "a", "name": "A", "control": "ssh", "ssh_host": "root@h"},
		},
		"xiaomi": map[string]any{"user": "1", "device_id": "D", "token_file": tokenPath},
	}
	body, err := json.Marshal(cfgObj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := tokenPath + ".key"; cfg.Xiaomi.KeyFile != want {
		t.Fatalf("key_file=%q，期望 %q", cfg.Xiaomi.KeyFile, want)
	}
}

// 相对路径的 token_file 必须相对**配置文件所在目录**解析，而不是进程 cwd。
func TestRelativeTokenFileResolvedAgainstConfigDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "cfg.json")
	cfgObj := map[string]any{
		"speakers": []map[string]any{
			{"id": "a", "name": "A", "control": "ssh", "ssh_host": "root@h"},
		},
		"xiaomi": map[string]any{"user": "1", "device_id": "D", "token_file": ".mina_token.json"},
	}
	body, _ := json.Marshal(cfgObj)
	if err := os.WriteFile(cfgPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, ".mina_token.json"); cfg.Xiaomi.TokenFile != want {
		t.Fatalf("token_file=%q，期望 %q", cfg.Xiaomi.TokenFile, want)
	}
	if want := filepath.Join(dir, ".mina_token.json.key"); cfg.Xiaomi.KeyFile != want {
		t.Fatalf("key_file=%q，期望 %q", cfg.Xiaomi.KeyFile, want)
	}
}

func TestStatusModeNormalizationAndValidation(t *testing.T) {
	// 默认状态模式推导
	c1 := Config{
		Speakers: []SpeakerConfig{
			{ID: "spk1", Name: "云端", Control: "cloud"},
			{ID: "spk2", Name: "SSH", Control: "ssh", SSHHost: "root@192.168.1.20"},
			{ID: "spk3", Name: "无状态", Control: "ssh", SSHHost: "root@192.168.1.20", StatusPoll: -1},
			{ID: "spk4", Name: "推送", Control: "ssh", SSHHost: "root@192.168.1.20", StatusMode: "push"},
		},
	}
	if err := Normalize(&c1, ""); err != nil {
		t.Fatal(err)
	}
	if err := c1.Validate(); err != nil {
		t.Fatal(err)
	}
	if c1.Speakers[0].StatusMode != "cloud" {
		t.Fatalf("spk1 默认应为 cloud，实际 %q", c1.Speakers[0].StatusMode)
	}
	if c1.Speakers[1].StatusMode != "ssh" {
		t.Fatalf("spk2 默认应为 ssh，实际 %q", c1.Speakers[1].StatusMode)
	}
	if c1.Speakers[2].StatusMode != "none" {
		t.Fatalf("spk3 应为 none，实际 %q", c1.Speakers[2].StatusMode)
	}
	if c1.Speakers[3].StatusMode != "push" {
		t.Fatalf("spk4 应为 push，实际 %q", c1.Speakers[3].StatusMode)
	}
	if c1.Speakers[3].StatusPoll != -1 {
		t.Fatalf("push 模式下 status_poll 应归一成 -1，实际 %d", c1.Speakers[3].StatusPoll)
	}

	// 非法 status_mode
	c2 := Config{
		Speakers: []SpeakerConfig{
			{ID: "spk1", Name: "测试", Control: "ssh", SSHHost: "root@h", StatusMode: "invalid_mode"},
		},
	}
	_ = Normalize(&c2, "")
	if err := c2.Validate(); err == nil {
		t.Fatal("非法的 status_mode 应校验失败")
	}
}

// 三轴拆分：旧 control=custom 升级成 runtime=enhanced + control=ssh；
// 状态通道独立于控制通道（允许跨源）。
func TestRuntimeSplitAndCrossSource(t *testing.T) {
	c := Config{Speakers: []SpeakerConfig{
		{ID: "legacy", Name: "旧定制", Control: "custom", SSHHost: "root@h"},
		{ID: "cross", Name: "云控+SSH轮询", Control: "cloud", DeviceID: "d", StatusMode: "ssh", SSHHost: "root@h"},
		{ID: "enh", Name: "增强+云轮询", Runtime: "enhanced", Control: "ssh", SSHHost: "root@h", DeviceID: "d", StatusMode: "cloud"},
	}}
	if err := Normalize(&c, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	legacy := c.Speakers[0]
	if legacy.Runtime != "enhanced" || legacy.Control != "ssh" {
		t.Fatalf("control=custom 应升级为 enhanced+ssh，得到 runtime=%q control=%q",
			legacy.Runtime, legacy.Control)
	}
	if legacy.StatusMode != "push" || legacy.StatusPoll != -1 {
		t.Fatalf("增强设备未指定状态时应默认 push，得到 %q / %d", legacy.StatusMode, legacy.StatusPoll)
	}
	cross := c.Speakers[1]
	if cross.Runtime != "stock" || cross.StatusMode != "ssh" || cross.StatusPoll != 60 {
		t.Fatalf("跨源组合归一化不对：%+v", cross)
	}
	enh := c.Speakers[2]
	if enh.Runtime != "enhanced" || enh.StatusMode != "cloud" {
		t.Fatalf("显式 runtime/status 不该被覆盖：%+v", enh)
	}

	// 状态走 SSH 却没有 ssh_host → 归一化直接拒绝（别等运行时才炸）
	bad := Config{Speakers: []SpeakerConfig{{ID: "x", Name: "x", Control: "cloud", StatusMode: "ssh"}}}
	if err := Normalize(&bad, ""); err == nil {
		t.Fatal("status_mode=ssh 缺 ssh_host 应报错")
	}

	// 非法 runtime
	bad2 := Config{Speakers: []SpeakerConfig{{ID: "x", Name: "x", Control: "cloud", Runtime: "magic"}}}
	_ = Normalize(&bad2, "")
	if err := bad2.Validate(); err == nil {
		t.Fatal("非法 runtime 应校验失败")
	}
}

// 旧版 player.type 不允许静默变成 noop：只认显式 noop，未知值直接报错。
func TestLegacyPlayerTypeMapping(t *testing.T) {
	cases := []struct {
		typ  string
		want string
	}{
		{"", "cloud"},
		{"mina", "cloud"},
		{"ubus-ssh", "ssh"},
		{"noop", "noop"},
	}
	for _, c := range cases {
		cfg := Config{Player: &PlayerConfig{Type: c.typ, SSHHost: "root@h"}}
		if err := NormalizeSpeakers(&cfg); err != nil {
			t.Fatalf("type=%q 不应报错：%v", c.typ, err)
		}
		if len(cfg.Speakers) != 1 || cfg.Speakers[0].Control != c.want {
			t.Fatalf("type=%q → control=%q，期望 %q", c.typ, cfg.Speakers[0].Control, c.want)
		}
	}
	cfg := Config{Player: &PlayerConfig{Type: "bogus"}}
	if err := NormalizeSpeakers(&cfg); err == nil {
		t.Fatal("未知 player.type 应报错")
	}
}

// validBase 是能过 Validate 的最小配置底座（speakers 一台 noop、基本字段齐）。
func validBase() Config {
	return Config{
		Listen:     "127.0.0.1:18088",
		PublicBase: "http://127.0.0.1:18088",
		CookieFile: "c.json",
		Quality:    "exhigh",
		Window:     20,
		Loop:       "list",
		StreamMode: "redirect",
		Speakers:   []SpeakerConfig{{ID: "sp", Name: "测试", Control: "noop"}},
	}
}

// 直播信息展示口径：缺省 = 频道优先；只接受 channel/program。
func TestLiveDisplayNormalizeValidate(t *testing.T) {
	cfg := validBase()
	cfg.Live = &LiveConfig{Subscriptions: []LiveSubscription{{Name: "a", URL: "http://x/s.m3u"}}}
	if err := Normalize(&cfg, "/tmp/x.json"); err != nil {
		t.Fatal(err)
	}
	if cfg.Live.Display != LiveDisplayChannel {
		t.Fatalf("display 缺省应为 %q，得到 %q", LiveDisplayChannel, cfg.Live.Display)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("缺省配置应合法：%v", err)
	}

	cfg.Live.Display = LiveDisplayProgram
	if err := cfg.Validate(); err != nil {
		t.Fatalf("%q 应合法：%v", LiveDisplayProgram, err)
	}

	cfg.Live.Display = "epg"
	if err := cfg.Validate(); err == nil {
		t.Fatal("未知 display 应校验失败")
	}
}

// netease_identity 的身份枚举必须有缺省值，且拼错要报错（不能悄悄退化成别的身份）。
func TestNeteaseIdentityNormalizeValidate(t *testing.T) {
	cfg := validBase()
	cfg.NeteaseIdentity = ""
	if err := Normalize(&cfg, "/tmp/x.json"); err != nil {
		t.Fatal(err)
	}
	if cfg.NeteaseIdentity != "pc-client" {
		t.Fatalf("缺省身份应为 pc-client，得到 %q", cfg.NeteaseIdentity)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("缺省配置应合法：%v", err)
	}

	for _, name := range []string{"web", "android", "ios", "pc-client"} {
		cfg.NeteaseIdentity = name
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%q 应合法：%v", name, err)
		}
	}

	// 大小写不同的变体不做宽容：身份是枚举，错误的值应当被拦下而不是猜。
	cfg.NeteaseIdentity = "PC-Client"
	if err := cfg.Validate(); err == nil {
		t.Fatal("未知身份应校验失败")
	}
}

// 直播播放模式：缺省（nil）= 中继；显式 false = 直连；stream_mode 枚举含 relay。
func TestLiveRelayDefaultAndStreamModeValidate(t *testing.T) {
	cfg := validBase()
	cfg.Live = &LiveConfig{Subscriptions: []LiveSubscription{{Name: "a", URL: "http://x/s.m3u"}}}
	if err := Normalize(&cfg, "/tmp/x.json"); err != nil {
		t.Fatal(err)
	}
	if !cfg.Live.LiveRelay() {
		t.Fatal("live.relay 缺省应为开（中继）")
	}
	off := false
	cfg.Live.Relay = &off
	if cfg.Live.LiveRelay() {
		t.Fatal("显式 relay=false 应为直连")
	}

	cfg2 := validBase()
	if err := Normalize(&cfg2, "/tmp/x.json"); err != nil {
		t.Fatal(err)
	}
	cfg2.StreamMode = "relay"
	if err := cfg2.Validate(); err != nil {
		t.Fatalf("stream_mode=relay 应合法：%v", err)
	}
	cfg2.StreamMode = "websocket"
	if err := cfg2.Validate(); err == nil {
		t.Fatal("未知 stream_mode 应校验失败")
	}
}

// DLNA 投屏转码开关：缺省（nil）= 中继；显式 false = 设备直连原始 URL。
func TestDLNARelayDefault(t *testing.T) {
	cfg := validBase()
	if !cfg.DLNARelay() {
		t.Fatal("无 DLNA 块时应为中继（默认开）")
	}
	cfg.DLNA = &DLNAConfig{}
	if !cfg.DLNARelay() {
		t.Fatal("relay 缺省应为开")
	}
	off := false
	cfg.DLNA.Relay = &off
	if cfg.DLNARelay() {
		t.Fatal("显式 relay=false 应为直连")
	}
}
