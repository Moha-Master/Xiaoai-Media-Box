package config

import (
	"strings"
	"testing"
)

// 自动生成的 id 必须是「对用户无感」的随机串：不是 spk1/spk2 序号
// （那是 state/queue-<id>.json 的文件名，序号会撞），也不能违反 Validate 的字符集。
func TestSpeakerIDRandomAndUnique(t *testing.T) {
	cfg := Default()
	cfg.Player = nil
	cfg.Speakers = []SpeakerConfig{
		{Name: "客厅", Control: "noop"},
		{Name: "卧室", Control: "noop"},
		{Name: "书房", Control: "noop"},
	}
	if err := Normalize(&cfg, "/tmp/x/config.json"); err != nil {
		t.Fatalf("Normalize: %v", err)
	}

	seen := map[string]bool{}
	for _, sp := range cfg.Speakers {
		if len(sp.ID) != 12 {
			t.Fatalf("id 应为 12 位十六进制随机串，实际 %q", sp.ID)
		}
		if strings.HasPrefix(sp.ID, "spk") {
			t.Fatalf("不应再生成 spk1 这类序号：%q", sp.ID)
		}
		if strings.ContainsAny(sp.ID, "/. ") {
			t.Fatalf("id 不能含 / 、空白或前导点：%q", sp.ID)
		}
		if seen[sp.ID] {
			t.Fatalf("同一批音箱不能撞 id：%q", sp.ID)
		}
		seen[sp.ID] = true
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("自动生成的 id 应能通过校验：%v", err)
	}
}

// 显式给出的 id 必须原样保留（老配置、用户手工指定、HA entity 依赖它）。
func TestSpeakerIDKeepsExplicit(t *testing.T) {
	cfg := Default()
	cfg.Player = nil
	cfg.Speakers = []SpeakerConfig{{ID: "living", Name: "客厅", Control: "noop"}}
	if err := Normalize(&cfg, "/tmp/x/config.json"); err != nil {
		t.Fatal(err)
	}
	if cfg.Speakers[0].ID != "living" {
		t.Fatalf("显式 id 被改掉了：%q", cfg.Speakers[0].ID)
	}
}

// SSH 音箱的用户名缺省是 root；显式给了就不能被覆盖。
func TestSSHUserDefaultsToRoot(t *testing.T) {
	cfg := Default()
	cfg.Player = nil
	cfg.Speakers = []SpeakerConfig{
		{Name: "客厅", Control: "ssh", SSHHost: "192.168.1.20"},
		{Name: "书房", Control: "ssh", SSHHost: "192.168.1.21", SSHUser: "admin"},
	}
	if err := Normalize(&cfg, "/tmp/x/config.json"); err != nil {
		t.Fatal(err)
	}
	if cfg.Speakers[0].SSHUser != "root" {
		t.Fatalf("缺省应为 root，实际 %q", cfg.Speakers[0].SSHUser)
	}
	if cfg.Speakers[1].SSHUser != "admin" {
		t.Fatalf("显式 ssh_user 被覆盖：%q", cfg.Speakers[1].SSHUser)
	}
	if cfg.SSHCredFile == "" || cfg.SSHCredKeyFile == "" {
		t.Fatal("凭据容器路径应由 Normalize 填好")
	}
}
