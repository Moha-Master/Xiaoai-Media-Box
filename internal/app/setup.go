package app

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/xiaomi"
)

// 配置向导（首次启动）。
//
// 判据只有一条：**启动时配置文件是否存在**（main 里 stat 一次，SetInitialized）。
// 运行期不再 stat——否则用户手工删掉 config.json 会让向导凭空弹出来，而进程里的
// cfg 其实没变，两边对不上。
//
// 向导本身不维护草稿：前端把整份配置攒到最后一步，一次 POST /api/setup/finish。
// 这样中途退出不会在磁盘上留下半成品配置（半成品比没有更难诊断）。
// 两处例外是凭据（网易云二维码 / 小米授权），它们本来就是独立文件，扫完即落盘。

// SetInitialized 告诉 App 这次启动时是否已经有配置文件（main 调用）。
func (a *App) SetInitialized(v bool) { a.initialized = v }

func (a *App) registerSetup(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/setup/state", a.hSetupState)
	mux.HandleFunc("POST /api/setup/probe", a.hSetupProbe)
	mux.HandleFunc("POST /api/setup/finish", a.hSetupFinish)
}

// hSetupState 给向导首页：当前是否已初始化、从浏览器视角看应该填什么地址、
// 两个账号的登录态。都是只读、幂等，随时可以轮询。
func (a *App) hSetupState(w http.ResponseWriter, r *http.Request) {
	// 回给前端的默认值不含 speakers：向导从「一台都没有」开始，
	// 不能把未初始化时自动升级出来的 noop 占位音箱当成用户配的。
	defaults := a.cfg
	defaults.Player = nil
	defaults.Speakers = nil

	ncmIn := a.jar != nil && a.jar.Has("music.163.com", "MUSIC_U")
	xiaomiIn := false
	if st, ok, err := xiaomi.LoadState(a.cfg.Xiaomi.TokenFile, a.cfg.Xiaomi.KeyFile); err == nil && ok {
		xiaomiIn = st.PassToken != "" || st.ServiceToken != ""
	}

	writeJSON(w, 200, map[string]any{
		"ok":                    true,
		"initialized":           a.initialized,
		"work_dir":              a.cfg.BaseDir,
		"config_path":           a.cfg.ConfigPath,
		"listen":                a.cfg.Listen,
		"public_base":           a.cfg.PublicBase,
		"suggested_public_base": suggestPublicBase(r, a.cfg.Listen),
		"defaults":              defaults,
		"ncm_logged_in":         ncmIn,
		"xiaomi_logged_in":      xiaomiIn,
	})
}

// hSetupProbe 试绑一次端口，回答「这个 listen 能不能用」。
// 用 200 + available 表达结果，而不是 HTTP 错误——「端口被占」是正常答案。
func (a *App) hSetupProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Listen string `json:"listen"`
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	_ = json.Unmarshal(body, &req)

	addr := strings.TrimSpace(req.Listen)
	if addr == "" {
		addr = a.cfg.Listen
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		writeJSON(w, 200, map[string]any{
			"ok": true, "available": false,
			"error": "地址格式应为 host:port，例如 0.0.0.0:8088",
		})
		return
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		out := map[string]any{"ok": true, "available": false, "error": err.Error()}
		if addr == a.cfg.Listen {
			// 当前进程正占着这个端口：这是正常状态，不是「端口不可用」。
			out["current"] = true
			out["hint"] = "这是当前服务正在使用的端口，保持不变即可"
		}
		writeJSON(w, 200, out)
		return
	}
	_ = ln.Close()
	writeJSON(w, 200, map[string]any{"ok": true, "available": true})
}

// hSetupFinish：一次性校验 + 写盘 + 自重启。
//
// 只在未初始化时开放。已初始化的用户改配置走「设置」页（PUT /api/admin/config），
// 那里有变更对比、备份列表和显式重启，向导不该成为绕过它们的后门。
func (a *App) hSetupFinish(w http.ResponseWriter, r *http.Request) {
	if a.initialized {
		writeErr(w, 403, fmt.Errorf("已经完成初始化；修改配置请到「设置」页"))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, 400, fmt.Errorf("读取请求体失败：%w", err))
		return
	}
	// 以默认值为底再覆盖：前端漏传的字段（音质、窗口、推流模式…）保持默认，
	// 而不是被零值覆盖成非法配置。
	cfg := config.Default()
	cfg.Player = nil
	if err := json.Unmarshal(body, &cfg); err != nil {
		writeErr(w, 400, fmt.Errorf("请求体不是合法配置：%w", err))
		return
	}
	cfg.ConfigPath = a.cfg.ConfigPath
	cfg.BaseDir = a.cfg.BaseDir
	if cfg.ConfigPath == "" {
		writeErr(w, 500, fmt.Errorf("服务启动时没有解析到配置文件路径，无法保存"))
		return
	}
	if err := config.Normalize(&cfg, cfg.ConfigPath); err != nil {
		writeErr(w, 400, err)
		return
	}
	if len(cfg.Speakers) == 0 {
		writeErr(w, 400, fmt.Errorf("至少配置一台音箱"))
		return
	}
	// 向导没有「已有配置」的概念：出现 noop 一定是被伪造/误传的。
	if bad := newNoopSpeakers(nil, cfg.Speakers); len(bad) > 0 {
		writeErr(w, 400, fmt.Errorf("control=noop 只允许手工编辑配置文件：%s", strings.Join(bad, "、")))
		return
	}
	if err := checkPublicBaseReachable(cfg.PublicBase); err != nil {
		writeErr(w, 400, err)
		return
	}
	// SSH / 定制音箱缺凭据不能保存：新行为是启动直接报错（不再降级 noop），
	// 别让"看起来配好了"的配置落盘后把服务起不来。
	for _, sp := range cfg.Speakers {
		if sp.Control == "ssh" || sp.StatusMode == "ssh" {
			a.credMu.Lock()
			_, ok := a.sshCreds[sp.ID]
			a.credMu.Unlock()
			if !ok {
				writeErr(w, 400, fmt.Errorf("音箱 %q 缺少 SSH 凭据（控制或状态通道用到 SSH），请先上传私钥或密码", sp.Name))
				return
			}
		}
	}
	// listen 变了就先试绑一次：别让用户保存完、重启后才发现端口被占（那时页面也连不上了）。
	if cfg.Listen != a.cfg.Listen {
		ln, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			writeErr(w, 400, fmt.Errorf("listen=%s 当前不可用：%w", cfg.Listen, err))
			return
		}
		_ = ln.Close()
	}

	if _, err := config.Save(cfg); err != nil {
		writeErr(w, 400, err)
		return
	}
	// 注意 config.Save 的返回值是**备份**路径（原来没有配置文件时为空），
	// 回给前端的 saved 是真正写入的配置文件位置。
	log.Printf("✅ 配置向导完成：已写入 %s（%d 台音箱），即将自重启", cfg.ConfigPath, len(cfg.Speakers))
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"saved":      cfg.ConfigPath,
		"listen":     cfg.Listen,
		"restarting": true,
	})
	a.restartSoon("配置向导完成")
}

// checkPublicBaseReachable 拒绝回环地址。
//
// 校验层只要求 http(s)://host 形式（回环在语法上合法），但向导里填回环等于
// 100% 播放失败——设备拿到 http://127.0.0.1/s/... 只会超时。所以这里硬拦，
// 让错误在向导页就暴露，而不是等用户去音箱前面听「播放失败」。
func checkPublicBaseReachable(base string) error {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("public_base=%q 必须是 http(s)://主机[:端口] 形式", base)
	}
	if isLoopbackHostName(u.Hostname()) {
		return fmt.Errorf("public_base=%s 是回环地址，音箱无法访问；请填这台机器的局域网地址，例如 http://192.168.1.10:8088", base)
	}
	return nil
}

// suggestPublicBase 从浏览器请求本身推断「音箱应该访问哪个地址」。
//
// 用户此刻就是通过 host:port 打开的页面，这个 host 通常正是他填过的局域网 IP，
// 比让用户自己去 ipconfig/ifconfig 找 IP 靠谱得多。只有在用户从本机 127.0.0.1
// 打开时才退化成「猜一块非回环网卡 + 当前监听端口」。
func suggestPublicBase(r *http.Request, listen string) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		if !isLoopbackHostName(h) {
			return scheme + "://" + host
		}
	} else if host != "" && !isLoopbackHostName(host) {
		return scheme + "://" + host
	}

	ip := localIPv4()
	if ip == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		port = "8088"
	}
	return "http://" + net.JoinHostPort(ip, port)
}

func localIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		if ipn, ok := addr.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			return ipn.IP.String()
		}
	}
	return ""
}

func isLoopbackHostName(host string) bool {
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
