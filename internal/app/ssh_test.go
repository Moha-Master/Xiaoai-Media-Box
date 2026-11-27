package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/sshcred"
)

func testPEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

// 老配置的 ssh_key 要能一次性迁移进加密容器，并从配置里消失。
func TestMigrateSSHKeys(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	keyPath := filepath.Join(dir, "id_ed25519")
	key := testPEM(t)
	if err := os.WriteFile(keyPath, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Player = nil
	cfg.Speakers = []config.SpeakerConfig{{
		ID: "living", Name: "客厅", Control: "ssh",
		SSHHost: "root@192.168.1.201", SSHKey: keyPath,
	}}
	if err := config.Normalize(&cfg, cfgPath); err != nil {
		t.Fatal(err)
	}
	if cfg.SSHCredFile == "" {
		t.Fatal("Normalize 应填好凭据容器路径")
	}

	MigrateSSHKeys(&cfg)

	if cfg.Speakers[0].SSHKey != "" {
		t.Fatal("迁移后 ssh_key 应被清空")
	}
	creds, err := sshcred.Load(cfg.SSHCredFile, cfg.SSHCredKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := creds["living"]
	if !ok || e.Type != "key" || e.PrivateKey != key {
		t.Fatalf("凭据未正确迁移：%+v", e)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("迁移应写回配置文件：%v", err)
	}
	if strings.Contains(string(raw), "ssh_key") {
		t.Fatalf("配置里不该再有 ssh_key：%s", raw)
	}

	// 幂等：再跑一次不应改动任何东西
	MigrateSSHKeys(&cfg)
	if cfg.Speakers[0].SSHKey != "" {
		t.Fatal("第二次迁移不应有副作用")
	}
}

func TestSSHCredentialAPI(t *testing.T) {
	a := newSetupTestApp(t)
	id := a.cfg.Speakers[0].ID
	path := "/api/admin/ssh/credential/" + id

	// 空私钥 → 400
	rec := setupDo(a, "PUT", path, map[string]any{"type": "key", "private_key": ""})
	if rec.Code != 400 {
		t.Fatalf("空私钥应 400，实际 %d %s", rec.Code, rec.Body.String())
	}

	key := testPEM(t)
	rec = setupDo(a, "PUT", path, map[string]any{
		"type": "key", "username": "root", "private_key": key,
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "requires_restart") {
		t.Fatalf("保存失败：%d %s", rec.Code, rec.Body.String())
	}

	// 列表只能回脱敏信息，绝不能带私钥
	rec = setupDo(a, "GET", "/api/admin/ssh/credentials", nil)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `"type":"key"`) {
		t.Fatalf("列表不对：%d %s", rec.Code, body)
	}
	if strings.Contains(body, "BEGIN") || strings.Contains(body, "private_key") {
		t.Fatalf("列表泄漏了私钥：%s", body)
	}

	// 测试接口：host 缺失时给 ok:false 而不是 HTTP 错误
	rec = setupDo(a, "POST", "/api/admin/ssh/test", map[string]any{"speaker": id})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("缺 host 应 200+ok:false，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 删除
	rec = setupDo(a, "DELETE", path, nil)
	if rec.Code != 200 {
		t.Fatalf("删除失败：%d %s", rec.Code, rec.Body.String())
	}
	creds, _ := sshcred.Load(a.cfg.SSHCredFile, a.cfg.SSHCredKeyFile)
	if _, ok := creds[id]; ok {
		t.Fatal("删除后凭据还在")
	}
}
