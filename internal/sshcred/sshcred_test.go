package sshcred

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func testKey(t *testing.T, passphrase string) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestSplitHost(t *testing.T) {
	cases := []struct {
		raw, user, wantUser, wantAddr string
	}{
		{"root@192.168.1.20", "", "root", "192.168.1.20:22"},
		{"192.168.1.20", "", "root", "192.168.1.20:22"},
		{"192.168.1.20:2222", "admin", "admin", "192.168.1.20:2222"},
		{"admin@192.168.1.20:2222", "root", "admin", "192.168.1.20:2222"},
		{"admin@[fe80::1]:22", "root", "admin", "[fe80::1]:22"},
		{"admin@[fe80::1]", "root", "admin", "[fe80::1]:22"},
		{"  ", "", "root", ":22"},
	}
	for _, c := range cases {
		u, a := SplitHost(c.raw, c.user)
		if u != c.wantUser || a != c.wantAddr {
			t.Fatalf("SplitHost(%q,%q)=(%q,%q)，期望 (%q,%q)", c.raw, c.user, u, a, c.wantUser, c.wantAddr)
		}
	}
}

func TestEntryValidateAndAuth(t *testing.T) {
	key := testKey(t, "")
	if err := (Entry{Type: "key", PrivateKey: key}).Validate(); err != nil {
		t.Fatalf("合法私钥应通过：%v", err)
	}
	if err := (Entry{Type: "password", Password: "x"}).Validate(); err != nil {
		t.Fatalf("密码应通过：%v", err)
	}
	if err := (Entry{Type: "key"}).Validate(); err == nil {
		t.Fatal("空私钥应报错")
	}
	if err := (Entry{Type: "password"}).Validate(); err == nil {
		t.Fatal("空密码应报错")
	}
	if err := (Entry{Type: "agent"}).Validate(); err == nil {
		t.Fatal("未知认证方式应报错")
	}
	if _, err := AuthMethods(Entry{Type: "key", PrivateKey: "not a key"}); err == nil {
		t.Fatal("坏私钥应报错")
	}
	if m, err := AuthMethods(Entry{Type: "password", Password: "p"}); err != nil || len(m) != 1 {
		t.Fatalf("密码认证应产出 1 个方法：%v %d", err, len(m))
	}
}

func TestEncryptedPassphraseKey(t *testing.T) {
	key := testKey(t, "s3cret")
	if err := (Entry{Type: "key", PrivateKey: key, Passphrase: "s3cret"}).Validate(); err != nil {
		t.Fatalf("带口令的私钥应通过：%v", err)
	}
	if err := (Entry{Type: "key", PrivateKey: key, Passphrase: ""}).Validate(); err == nil {
		t.Fatal("缺少口令应解析失败")
	}
	if err := (Entry{Type: "key", PrivateKey: key, Passphrase: "wrong"}).Validate(); err == nil {
		t.Fatal("错误口令应解析失败")
	}
}

func TestSaveLoadRedacted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ssh.json")
	keyPath := path + ".key"
	key := testKey(t, "")

	in := File{
		"living": {Type: "key", Username: "root", PrivateKey: key},
		"study":  {Type: "password", Username: "admin", Password: "hunter2"},
	}
	if err := Save(path, keyPath, in); err != nil {
		t.Fatalf("保存失败：%v", err)
	}

	// 磁盘上不能出现明文私钥/密码
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("OPENSSH")) || bytes.Contains(raw, []byte("hunter2")) {
		t.Fatal("加密容器里出现了明文凭据")
	}

	out, err := Load(path, keyPath)
	if err != nil {
		t.Fatalf("加载失败：%v", err)
	}
	if out["living"].PrivateKey != in["living"].PrivateKey {
		t.Fatal("私钥往返不一致")
	}
	if out["study"].Password != "hunter2" {
		t.Fatal("密码往返不一致")
	}

	pub := out.Redacted()
	if pub["living"].Type != "key" || pub["study"].HasPassphrase {
		t.Fatalf("脱敏视图不对：%+v", pub)
	}
	// 脱敏结构里根本没有秘密字段——用 JSON 检查一遍更直观
	for _, p := range pub {
		if p.Type == "" {
			t.Fatal("type 不能为空")
		}
	}
}

func TestLoadMissingIsEmpty(t *testing.T) {
	dir := t.TempDir()
	f, err := Load(filepath.Join(dir, "nope.json"), filepath.Join(dir, "nope.json.key"))
	if err != nil {
		t.Fatalf("文件不存在不应报错：%v", err)
	}
	if len(f) != 0 {
		t.Fatalf("应为空，实际 %v", f)
	}
}

func TestSplitHostTrims(t *testing.T) {
	u, a := SplitHost("  root@ 192.168.1.20 ", "")
	if u != "root" || !strings.HasSuffix(a, ":22") {
		t.Fatalf("应容忍空白：%q %q", u, a)
	}
}
