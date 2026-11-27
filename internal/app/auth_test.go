package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
)

// newAuthTestApp 返回一个**没有**旁路鉴权的 App（auth.json 不存在 = 已锁）。
func newAuthTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:18998"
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
	a.SetInitialized(true)
	return a
}

func authDo(a *App, method, path string, body any, cookie *http.Cookie, bearer string) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	a.Routes().ServeHTTP(rec, req)
	return rec
}

func sessionCookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatalf("响应没有 Set-Cookie %s：%s", sessionCookie, rec.Body.String())
	return nil
}

func assertAuthError(t *testing.T, rec *httptest.ResponseRecorder, code int, marker string) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("应 %d，实际 %d %s", code, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), marker) {
		t.Fatalf("响应缺少 %q：%s", marker, rec.Body.String())
	}
}

// 没设置密码时：数据接口全锁，但 WebUI 静态页、鉴权端点与 /s/ 要放行。
func TestGateLocksUntilPasswordSet(t *testing.T) {
	a := newAuthTestApp(t)

	assertAuthError(t, authDo(a, "GET", "/api/state", nil, nil, ""), 403, "password_required")
	assertAuthError(t, authDo(a, "GET", "/api/setup/state", nil, nil, ""), 403, "password_required")
	assertAuthError(t, authDo(a, "GET", "/healthz", nil, nil, ""), 403, "password_required")

	// WebUI 入口（静态资源）必须匿名可访问，否则没法显示设置密码页
	if rec := authDo(a, "GET", "/", nil, nil, ""); rec.Code != 200 {
		t.Fatalf("WebUI 入口应 200，实际 %d", rec.Code)
	}
	// 鉴权状态本身是公开的
	rec := authDo(a, "GET", "/api/auth/status", nil, nil, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"password_set":false`) {
		t.Fatalf("status 应公开且 password_set=false：%d %s", rec.Code, rec.Body.String())
	}
}

// 音箱取流必须匿名：设备不会带 cookie，也没有地方填密码。
func TestStreamIsPublicEvenWithPassword(t *testing.T) {
	a := newAuthTestApp(t)
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("设置密码失败：%d %s", rec.Code, rec.Body.String())
	}
	a.urlFn = func(id int64) (string, int, error) { return "http://upstream/audio.mp3", 1200, nil }
	rec = authDo(a, "GET", "/s/123", nil, nil, "")
	if rec.Code != http.StatusFound {
		t.Fatalf("/s/ 应匿名放行并 302，实际 %d %s", rec.Code, rec.Body.String())
	}
}

func TestPasswordSetupAndLogin(t *testing.T) {
	a := newAuthTestApp(t)

	// 太短：拒绝，且不写盘
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "short"}, nil, "")
	if rec.Code != 400 {
		t.Fatalf("短密码应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(a.cfg.AuthFile); !os.IsNotExist(err) {
		t.Fatalf("校验失败不应写 auth.json：%v", err)
	}

	rec = authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"password_set":true`) {
		t.Fatalf("设置密码失败：%d %s", rec.Code, rec.Body.String())
	}
	cookie := sessionCookieOf(t, rec)
	if !cookie.HttpOnly || cookie.Path != "/" {
		t.Fatalf("cookie 属性不对：%+v", cookie)
	}

	// 设置成功后同一个会话直接可用（向导不需要再登录一次）
	if rec := authDo(a, "GET", "/api/state", nil, cookie, ""); rec.Code != 200 {
		t.Fatalf("带 cookie 应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 没有凭据 → 401
	assertAuthError(t, authDo(a, "GET", "/api/state", nil, nil, ""), 401, "auth_required")

	// 退出后 cookie 清掉
	rec = authDo(a, "POST", "/api/auth/logout", nil, cookie, "")
	if rec.Code != 200 {
		t.Fatalf("logout 失败：%d", rec.Code)
	}

	// 正确密码登录
	rec = authDo(a, "POST", "/api/auth/login", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("登录失败：%d %s", rec.Code, rec.Body.String())
	}
	cookie = sessionCookieOf(t, rec)
	if rec := authDo(a, "GET", "/api/speakers", nil, cookie, ""); rec.Code != 200 {
		t.Fatalf("登录后应可用：%d %s", rec.Code, rec.Body.String())
	}
}

func TestBearerPasswordForHAAndDevice(t *testing.T) {
	a := newAuthTestApp(t)
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("设置密码失败：%d %s", rec.Code, rec.Body.String())
	}

	// HA / 设备 daemon：Authorization: Bearer <密码>
	if rec := authDo(a, "GET", "/api/state", nil, nil, "hunter2!!"); rec.Code != 200 {
		t.Fatalf("Bearer 密码应放行：%d %s", rec.Code, rec.Body.String())
	}
	assertAuthError(t, authDo(a, "GET", "/api/state", nil, nil, "wrong-password"), 401, "auth_required")

	// 登录拿到的会话令牌也可以当 Bearer（脚本可以省掉 cookie）
	rec = authDo(a, "POST", "/api/auth/login", map[string]any{"password": "hunter2!!"}, nil, "")
	tok := sessionCookieOf(t, rec).Value
	if rec := authDo(a, "GET", "/api/state", nil, nil, tok); rec.Code != 200 {
		t.Fatalf("Bearer 会话令牌应放行：%d %s", rec.Code, rec.Body.String())
	}
}

func TestPasswordChangeRotatesSessions(t *testing.T) {
	a := newAuthTestApp(t)
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	oldCookie := sessionCookieOf(t, rec)

	// 改密码必须带当前密码（哪怕会话有效）
	rec = authDo(a, "POST", "/api/auth/password", map[string]any{"password": "newpass123"}, oldCookie, "")
	assertAuthError(t, rec, 401, "当前密码不正确")

	rec = authDo(a, "POST", "/api/auth/password", map[string]any{
		"password": "newpass123", "current_password": "hunter2!!",
	}, oldCookie, "")
	if rec.Code != 200 {
		t.Fatalf("改密码失败：%d %s", rec.Code, rec.Body.String())
	}
	// 轮换 session_key：旧 cookie 立即失效
	assertAuthError(t, authDo(a, "GET", "/api/state", nil, oldCookie, ""), 401, "auth_required")
	if rec := authDo(a, "GET", "/api/state", nil, sessionCookieOf(t, rec), ""); rec.Code != 200 {
		t.Fatalf("新会话应可用：%d %s", rec.Code, rec.Body.String())
	}
}

func TestLoginRateLimit(t *testing.T) {
	a := newAuthTestApp(t)
	if rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, ""); rec.Code != 200 {
		t.Fatalf("设置密码失败：%d", rec.Code)
	}
	for i := 0; i < 5; i++ {
		rec := authDo(a, "POST", "/api/auth/login", map[string]any{"password": "nope"}, nil, "")
		if rec.Code != 401 {
			t.Fatalf("第 %d 次错误密码应 401，实际 %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := authDo(a, "POST", "/api/auth/login", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("连续失败后应 429 + Retry-After，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 清掉限速后正确密码仍可登录（证明锁的是来源不是账号）
	a.auth.NoteSuccess(clientIP(httptest.NewRequest("GET", "/", nil)))
	rec = authDo(a, "POST", "/api/auth/login", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("清限速后应能登录：%d %s", rec.Code, rec.Body.String())
	}
}

func TestNoPasswordModeBypassesEverything(t *testing.T) {
	a := newAuthTestApp(t)
	a.SetNoPassword(true)

	if rec := authDo(a, "GET", "/api/state", nil, nil, ""); rec.Code != 200 {
		t.Fatalf("-no-password 应放行：%d %s", rec.Code, rec.Body.String())
	}
	rec := authDo(a, "GET", "/api/auth/status", nil, nil, "")
	if !strings.Contains(rec.Body.String(), `"no_password":true`) ||
		!strings.Contains(rec.Body.String(), `"authenticated":true`) {
		t.Fatalf("status 应报告 no_password：%s", rec.Body.String())
	}
}

func TestAuthFileIsEncryptedAndPrivate(t *testing.T) {
	a := newAuthTestApp(t)
	if rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, ""); rec.Code != 200 {
		t.Fatalf("设置密码失败：%d", rec.Code)
	}
	raw, err := os.ReadFile(a.cfg.AuthFile)
	if err != nil {
		t.Fatalf("应写出 auth.json：%v", err)
	}
	if bytes.Contains(raw, []byte("hunter2")) || bytes.Contains(raw, []byte("$2a$")) ||
		bytes.Contains(raw, []byte("$2b$")) {
		t.Fatalf("auth.json 里出现了明文密码或散列：%s", raw)
	}
	st, err := os.Stat(a.cfg.AuthFile)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json 权限应为 0600，实际 %o", st.Mode().Perm())
	}
	// 重启后密码仍有效：用同一份配置重新 Load 一个 App（auth.json 从磁盘读）
	a2, err := NewApp(a.cfg, a.jar, nil)
	if err != nil {
		t.Fatalf("重新加载 App 失败：%v", err)
	}
	rec := authDo(a2, "POST", "/api/auth/login", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("重新加载后登录失败：%d %s", rec.Code, rec.Body.String())
	}
}

// 已初始化但没密码（升级场景）：设置密码后 setup 端点仍应可用，
// 同时 finish 仍然只对未初始化的用户开放。
func TestPasswordUnlocksSetupEndpoints(t *testing.T) {
	a := newAuthTestApp(t)
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	cookie := sessionCookieOf(t, rec)

	if rec := authDo(a, "GET", "/api/setup/state", nil, cookie, ""); rec.Code != 200 {
		t.Fatalf("设置密码后 setup/state 应可用：%d %s", rec.Code, rec.Body.String())
	}
	if rec := authDo(a, "POST", "/api/setup/finish", map[string]any{"speakers": []any{}}, cookie, ""); rec.Code != 403 {
		t.Fatalf("已初始化时 finish 仍应 403，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 只读 rootfs 的老 daemon 无法加 Authorization 头：允许它在设备状态端点的
// query 里带 token；其它端点不行。
func TestDeviceQueryTokenOnlyForDeviceState(t *testing.T) {
	a := newAuthTestApp(t)
	if rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, ""); rec.Code != 200 {
		t.Fatalf("设置密码失败：%d", rec.Code)
	}
	body := map[string]any{"status": 1, "volume": 20, "position": 1000, "duration": 200000}
	rec := authDo(a, "POST", "/api/device/state?speaker=%s&token=hunter2!!", body, nil, "")
	if rec.Code == 401 || rec.Code == 403 {
		t.Fatalf("设备端点应接受 query token，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 普通接口不接受 query token
	rec = authDo(a, "GET", "/api/state?token=hunter2!!", nil, nil, "")
	assertAuthError(t, rec, 401, "auth_required")
	// 错误 token 也不行
	rec = authDo(a, "POST", "/api/device/state?speaker=%s&token=wrong", body, nil, "")
	assertAuthError(t, rec, 401, "auth_required")
}
