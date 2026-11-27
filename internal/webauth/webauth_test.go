package webauth

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	s, err := Load(path, path+".key")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPasswordLifecycle(t *testing.T) {
	s := testStore(t)
	if s.PasswordSet() {
		t.Fatal("新 Store 不应有密码")
	}
	if err := s.SetPassword("short"); err == nil {
		t.Fatal("短密码应被拒绝")
	}
	if err := s.SetPassword("hunter2!!"); err != nil {
		t.Fatalf("设置密码失败：%v", err)
	}
	if !s.PasswordSet() || !s.Verify("hunter2!!") {
		t.Fatal("设置后应能校验")
	}
	if s.Verify("hunter2!") {
		t.Fatal("错误密码不应通过")
	}

	// 落盘的是密文
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(s.path), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("hunter2")) {
		t.Fatalf("auth.json 出现明文：%s", raw)
	}

	// 重新加载（模拟重启）
	re, err := Load(s.path, s.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !re.Verify("hunter2!!") {
		t.Fatal("重新加载后密码应仍有效")
	}
}

func TestSessionRoundTripAndTamper(t *testing.T) {
	s := testStore(t)
	if err := s.SetPassword("hunter2!!"); err != nil {
		t.Fatal(err)
	}
	tok, exp := s.IssueSession()
	if !exp.After(time.Now()) {
		t.Fatal("过期时间应在未来")
	}
	if !s.ValidSession(tok) {
		t.Fatal("自己签发的会话应有效")
	}
	// 改一个字节就应失效
	b := []byte(tok)
	b[len(b)-2] ^= 0x01
	if s.ValidSession(string(b)) {
		t.Fatal("被篡改的会话不应通过")
	}
	if s.ValidSession("not-a-token") || s.ValidSession("") {
		t.Fatal("非法格式不应通过")
	}

	// 过期令牌
	key := s.sessionKeyLocked()
	past := base64.RawURLEncoding.EncodeToString([]byte("v1:" + "1"))
	forged := past + "." + base64.RawURLEncoding.EncodeToString(hmacSum(key, "v1:1"))
	if s.ValidSession(forged) {
		t.Fatal("过期会话不应通过")
	}

	// 改密码会轮换 session_key，旧令牌作废
	if err := s.SetPassword("newpass123"); err != nil {
		t.Fatal(err)
	}
	if s.ValidSession(tok) {
		t.Fatal("改密码后旧会话应失效")
	}
}

func TestVerifyCredentialAcceptsPasswordAndSession(t *testing.T) {
	s := testStore(t)
	if err := s.SetPassword("hunter2!!"); err != nil {
		t.Fatal(err)
	}
	tok, _ := s.IssueSession()
	if !s.VerifyCredential(tok) {
		t.Fatal("会话令牌应可作 Bearer")
	}
	if !s.VerifyCredential("hunter2!!") {
		t.Fatal("密码应可作 Bearer")
	}
	if s.VerifyCredential("nope") {
		t.Fatal("错误凭据不应通过")
	}
}

func TestRateLimitEscalation(t *testing.T) {
	s := testStore(t)
	ip := "192.168.1.50"
	if ok, _ := s.Allow(ip); !ok {
		t.Fatal("初始应允许")
	}
	for i := 0; i < maxLoginFailures-1; i++ {
		s.NoteFailure(ip)
		if ok, _ := s.Allow(ip); !ok {
			t.Fatalf("第 %d 次失败还不该锁", i+1)
		}
	}
	s.NoteFailure(ip)
	ok, wait := s.Allow(ip)
	if ok || wait <= 0 {
		t.Fatalf("达到阈值应锁定：ok=%v wait=%v", ok, wait)
	}
	// 成功登录清掉记录
	s.NoteSuccess(ip)
	if ok, _ := s.Allow(ip); !ok {
		t.Fatal("成功后应解除锁定")
	}
}

func TestValidatePassword(t *testing.T) {
	cases := []struct {
		in  string
		bad bool
	}{
		{"", true},
		{"   ", true},
		{"1234567", true},
		{"12345678", false},
		{strings.Repeat("a", MaxPasswordLen), false},
		{strings.Repeat("a", MaxPasswordLen+1), true},
	}
	for _, c := range cases {
		err := ValidatePassword(c.in)
		if (err != nil) != c.bad {
			t.Errorf("ValidatePassword(%d 字符) = %v，期望 bad=%v", len(c.in), err, c.bad)
		}
	}
}

func TestNoPasswordFlag(t *testing.T) {
	s := testStore(t)
	if s.NoPassword() {
		t.Fatal("默认应开启密码检查")
	}
	s.SetNoPassword(true)
	if !s.NoPassword() {
		t.Fatal("SetNoPassword(true) 应生效")
	}
}
