package app

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
)

func newSetupTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:18999"
	cfg.PublicBase = "http://192.168.1.10:8088"
	cfg.Player = nil
	cfg.Speakers = []config.SpeakerConfig{{Name: "客厅", Control: "noop", StatusPoll: -1}}
	if err := config.Normalize(&cfg, cfgPath); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	jar := auth.NewJar(filepath.Join(dir, "cookie.json"), filepath.Join(dir, "cookie.json.key"))
	a, err := NewApp(cfg, jar, nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	// 测试 App 直接打接口，不关心登录态；鉴权本身在 auth_test.go 里单独覆盖。
	a.SetNoPassword(true)
	return a
}

func setupDo(a *App, method, path string, body any) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	rec := httptest.NewRecorder()
	a.Routes().ServeHTTP(rec, req)
	return rec
}

func TestSetupStateInitializedFlag(t *testing.T) {
	a := newSetupTestApp(t)
	a.SetInitialized(false)

	rec := setupDo(a, "GET", "/api/setup/state", nil)
	if rec.Code != 200 {
		t.Fatalf("应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Initialized bool   `json:"initialized"`
		Suggested   string `json:"suggested_public_base"`
		ConfigPath  string `json:"config_path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if got.Initialized {
		t.Fatal("未初始化时 initialized 应为 false")
	}
	// 请求 Host 是 example.com（httptest 默认），应当被当成「局域网可达」直接采用
	if !strings.HasPrefix(got.Suggested, "http://example.com") {
		t.Fatalf("建议地址应由请求 Host 推出，实际 %q", got.Suggested)
	}
	if got.ConfigPath == "" {
		t.Fatal("config_path 不能为空：保存要靠它")
	}

	a.SetInitialized(true)
	rec = setupDo(a, "GET", "/api/setup/state", nil)
	if !strings.Contains(rec.Body.String(), `"initialized":true`) {
		t.Fatalf("初始化后应为 true，实际 %s", rec.Body.String())
	}
}

func TestSetupFinishClosedAfterInit(t *testing.T) {
	a := newSetupTestApp(t)
	a.SetInitialized(true)
	rec := setupDo(a, "POST", "/api/setup/finish", map[string]any{
		"public_base": "http://192.168.1.10:8088",
		"speakers":    []map[string]any{{"name": "客厅", "control": "cloud", "device_id": "dev-1"}},
	})
	if rec.Code != 403 {
		t.Fatalf("已初始化时应 403，实际 %d %s", rec.Code, rec.Body.String())
	}
}

func TestSetupFinishRejectsEmptySpeakers(t *testing.T) {
	a := newSetupTestApp(t)
	rec := setupDo(a, "POST", "/api/setup/finish", map[string]any{
		"public_base": "http://192.168.1.10:8088",
		"speakers":    []any{},
	})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "至少配置一台音箱") {
		t.Fatalf("空音箱应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
}

func TestSetupFinishRejectsLoopbackPublicBase(t *testing.T) {
	a := newSetupTestApp(t)
	rec := setupDo(a, "POST", "/api/setup/finish", map[string]any{
		"public_base": "http://127.0.0.1:8088",
		"speakers":    []map[string]any{{"name": "客厅", "control": "cloud", "device_id": "dev-1"}},
	})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "回环地址") {
		t.Fatalf("回环 public_base 应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 不能写盘：失败的保存绝不留半成品配置
	if _, err := os.Stat(a.cfg.ConfigPath); err == nil {
		t.Fatal("校验失败时不应写出配置文件")
	}
}

func TestSetupFinishSavesAndRestarts(t *testing.T) {
	a := newSetupTestApp(t)

	done := make(chan struct{})
	a.restartFn = func() error { close(done); return nil }
	old := restartGrace
	restartGrace = 0
	t.Cleanup(func() { restartGrace = old })

	rec := setupDo(a, "POST", "/api/setup/finish", map[string]any{
		"public_base": "http://192.168.1.10:8088",
		"quality":     "exhigh",
		"speakers": []map[string]any{
			{"name": "客厅", "control": "cloud", "device_id": "dev-1"},
			{"name": "卧室", "control": "cloud", "device_id": "dev-2"},
		},
	})
	if rec.Code != 200 {
		t.Fatalf("应 200，实际 %d %s", rec.Code, rec.Body.String())
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("完成后应触发自重启")
	}

	saved, err := config.Load(a.cfg.ConfigPath)
	if err != nil {
		t.Fatalf("重新加载刚写的配置失败：%v", err)
	}
	if len(saved.Speakers) != 2 {
		t.Fatalf("应写入 2 台音箱，实际 %d", len(saved.Speakers))
	}
	for _, sp := range saved.Speakers {
		if len(sp.ID) != 12 {
			t.Fatalf("自动 id 应是 12 位随机串，实际 %q", sp.ID)
		}
		if strings.HasPrefix(sp.ID, "spk") {
			t.Fatalf("不应再用 spk1 这类序号：%q", sp.ID)
		}
		if sp.Name == "" {
			t.Fatal("name 不能丢")
		}
	}
	if saved.Speakers[0].ID == saved.Speakers[1].ID {
		t.Fatal("两台音箱的自动 id 不能相同")
	}
}

func TestSetupProbe(t *testing.T) {
	a := newSetupTestApp(t)

	// 空闲端口（让内核挑一个再放开）
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free := ln.Addr().String()
	_ = ln.Close()

	rec := setupDo(a, "POST", "/api/setup/probe", map[string]any{"listen": free})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":true`) {
		t.Fatalf("空闲端口应可用，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 占用端口
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	rec = setupDo(a, "POST", "/api/setup/probe", map[string]any{"listen": ln2.Addr().String()})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":false`) {
		t.Fatalf("占用端口应报不可用，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 格式错误：给 200 + 说明，而不是 500
	rec = setupDo(a, "POST", "/api/setup/probe", map[string]any{"listen": "8088"})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "host:port") {
		t.Fatalf("格式错误应 200 并说明格式，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 当前正在使用的端口应当被识别出来，而不是报「不可用」——否则用户在向导里
// 什么都不改、点检测，反而以为自己配错了。
func TestSetupProbeCurrentPort(t *testing.T) {
	a := newSetupTestApp(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.Listen = ln.Addr().String() // 让 App 认为这个端口就是当前端口

	rec := setupDo(a, "POST", "/api/setup/probe", map[string]any{"listen": a.cfg.Listen})
	if !strings.Contains(rec.Body.String(), `"current":true`) {
		t.Fatalf("应标记为当前端口，实际 %s", rec.Body.String())
	}
	_ = ln.Close()
}

// 首次启动时没有任何音箱是合法状态：服务要先起来，用户才能打开向导。
// 这条以前是 noop 占位在兜（config.Default 预置了一个 Player 块）。
func TestNewAppAllowsZeroSpeakers(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.Speakers = nil
	cfg.Player = nil
	if err := config.Normalize(&cfg, filepath.Join(dir, "config.json")); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Speakers) != 0 {
		t.Fatalf("全新配置不该凭空造出音箱：%+v", cfg.Speakers)
	}
	a, err := NewApp(cfg, nil, nil)
	if err != nil {
		t.Fatalf("0 台音箱时应允许启动：%v", err)
	}
	a.SetNoPassword(true)
	rec := setupDo(a, "GET", "/api/speakers", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"speakers":[]`) {
		t.Fatalf("空列表应返回 200 + []：%d %s", rec.Code, rec.Body.String())
	}
}
