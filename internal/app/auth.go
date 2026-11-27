package app

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// WebUI / HTTP 接口的访问密码。
//
// 规则（2026-11 引入）：
//   - 没设置密码时，只有 WebUI 静态资源、/api/auth/* 和 /s/<id> 可用；
//     其余接口一律 403 password_required，由前端引导设置密码。
//   - 设置之后，所有 /api/* 与 /healthz 需要会话 cookie（WebUI）或
//     `Authorization: Bearer <密码>`（HA / 设备 daemon）。
//   - /s/<id> 永远匿名：音箱取流时不会带 cookie，也没有地方填密码。
//   - `-no-password` 直接旁路整套检查（单机调试/被反代保护时使用）。
//
// 密码存储与会话签名见 internal/webauth。

const sessionCookie = "xmb_session"

func (a *App) registerAuth(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/status", a.hAuthStatus)
	mux.HandleFunc("POST /api/auth/login", a.hAuthLogin)
	mux.HandleFunc("POST /api/auth/logout", a.hAuthLogout)
	mux.HandleFunc("POST /api/auth/password", a.hAuthPassword)
}

// SetNoPassword 由 main 根据 -no-password 调用。
func (a *App) SetNoPassword(v bool) {
	if a.auth != nil {
		a.auth.SetNoPassword(v)
	}
}

// gate 是所有请求的总闸门：只有它放行，后面的 mux/handler 才会执行。
//
// 静态资源必须匿名可访问——登录页本身就在 SPA 里；真正受保护的是数据接口。
func (a *App) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.auth == nil || a.auth.NoPassword() {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		// WebUI 静态资源、SPA 路由、/s/<id> 取流：放行。
		if !strings.HasPrefix(p, "/api/") && p != "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// 登录相关端点必须匿名可用；改密码在「尚未设置」时也是引导流程的一部分。
		switch p {
		case "/api/auth/status", "/api/auth/login", "/api/auth/logout":
			next.ServeHTTP(w, r)
			return
		case "/api/auth/password":
			if !a.auth.PasswordSet() {
				next.ServeHTTP(w, r)
				return
			}
		}

		if !a.auth.PasswordSet() {
			writeJSON(w, 403, map[string]any{
				"ok":                false,
				"error":             "还没有设置访问密码：请先在 WebUI 设置密码，其它接口之后才可用",
				"password_required": true,
			})
			return
		}
		if a.authOK(r) || a.deviceQueryTokenOK(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, 401, map[string]any{
			"ok":            false,
			"error":         "需要登录：请先在 WebUI 输入访问密码",
			"auth_required": true,
		})
	})
}

// PasswordSet 报告是否已经设置访问密码（给启动日志用）。
func (a *App) PasswordSet() bool {
	return a.auth != nil && a.auth.PasswordSet()
}

func (a *App) authOK(r *http.Request) bool {
	if a.auth == nil || a.auth.NoPassword() {
		return true
	}
	if c, err := r.Cookie(sessionCookie); err == nil && a.auth.ValidSession(c.Value) {
		return true
	}
	if tok, ok := bearerToken(r); ok && a.auth.VerifyCredential(tok) {
		return true
	}
	return false
}

// deviceQueryTokenOK 只给「设备状态上报」端点用 query 里的 token。
//
// 为什么允许 query：部分固件的 rootfs 是只读 squashfs，daemon 脚本烧在镜像里，
// 现场无法给它加 Authorization 头；而 state_reporter.conf 在 /data（可写）。
// 这样只改一行 URL 就能让老脚本通过认证，重启也不会丢。
//
// 安全边界：只在 /api/device/state 与 /api/device-state 上生效，别的接口
// 仍必须 cookie / Bearer——避免把 token 留在普通页面 URL 里。
//
// 这是**临时兼容**：设备镜像里换成带 `auth_token`（Bearer）的 state_reporter.sh
// 之后，就可以删掉本函数和 gate 里的那一行调用。
func (a *App) deviceQueryTokenOK(r *http.Request) bool {
	if a.auth == nil {
		return false
	}
	switch r.URL.Path {
	case "/api/device/state", "/api/device-state":
	default:
		return false
	}
	tok := r.URL.Query().Get("token")
	return tok != "" && a.auth.VerifyCredential(tok)
}

func bearerToken(r *http.Request) (string, bool) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return "", false
	}
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(h[7:])
	return tok, tok != ""
}

// ---------- handlers ----------

// hAuthStatus 是公开的：前端在启动时先问它，再决定显示登录页 / 设置密码页 / 正常界面。
func (a *App) hAuthStatus(w http.ResponseWriter, r *http.Request) {
	noPass := a.auth == nil || a.auth.NoPassword()
	set := a.auth != nil && a.auth.PasswordSet()
	writeJSON(w, 200, map[string]any{
		"ok":            true,
		"password_set":  set,
		"authenticated": noPass || a.authOK(r),
		"no_password":   noPass,
	})
}

func (a *App) hAuthLogin(w http.ResponseWriter, r *http.Request) {
	if a.auth == nil {
		writeErr(w, 500, fmt.Errorf("访问密码未初始化"))
		return
	}
	if !a.auth.PasswordSet() {
		writeJSON(w, 409, map[string]any{
			"ok": false, "error": "还没有设置访问密码", "password_required": true,
		})
		return
	}

	ip := clientIP(r)
	if ok, wait := a.auth.Allow(ip); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeJSON(w, 429, map[string]any{
			"ok": false, "error": fmt.Sprintf("密码错误次数过多，请 %d 秒后再试", secs),
			"retry_after": secs,
		})
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !a.auth.Verify(req.Password) {
		a.auth.NoteFailure(ip)
		log.Printf("⚠️ 访问密码错误：来源 %s", ip)
		writeJSON(w, 401, map[string]any{
			"ok": false, "error": "密码不正确",
		})
		return
	}
	a.auth.NoteSuccess(ip)

	tok, exp := a.auth.IssueSession()
	setSessionCookie(w, r, tok, exp)
	log.Printf("🔓 WebUI 登录成功：来源 %s", ip)
	writeJSON(w, 200, map[string]any{"ok": true, "expires_at": exp.Unix()})
}

func (a *App) hAuthLogout(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w, r)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// hAuthPassword 有两个用途：
//   - 尚未设置密码时（向导第一步 / 升级后首次进入）：匿名设置，成功后直接登录；
//   - 已设置时：必须携带有效会话 + current_password，等同于改密码。
func (a *App) hAuthPassword(w http.ResponseWriter, r *http.Request) {
	if a.auth == nil {
		writeErr(w, 500, fmt.Errorf("访问密码未初始化"))
		return
	}
	var req struct {
		Password        string `json:"password"`
		CurrentPassword string `json:"current_password"`
	}
	if err := readJSONBody(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}

	if a.auth.PasswordSet() {
		if !a.auth.Verify(req.CurrentPassword) {
			writeJSON(w, 401, map[string]any{
				"ok": false, "error": "当前密码不正确",
			})
			return
		}
	}
	if err := a.auth.SetPassword(req.Password); err != nil {
		writeErr(w, 400, err)
		return
	}

	ip := clientIP(r)
	a.auth.NoteSuccess(ip)
	tok, exp := a.auth.IssueSession()
	setSessionCookie(w, r, tok, exp)
	log.Printf("🔐 已更新访问密码（来源 %s）：所有旧会话已失效", ip)
	writeJSON(w, 200, map[string]any{
		"ok": true, "password_set": true, "expires_at": exp.Unix(),
	})
}

// ---------- 小工具 ----------

func readJSONBody(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("读取请求体失败：%w", err)
	}
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("请求体不是合法 JSON：%w", err)
	}
	return nil
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  exp,
		MaxAge:   int(time.Until(exp).Seconds()),
	}
	// 反代终止 TLS 时也要打 Secure，否则浏览器不会带上（也不会存）Secure cookie
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		c.Secure = true
	}
	http.SetCookie(w, c)
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	}
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		c.Secure = true
	}
	http.SetCookie(w, c)
}
