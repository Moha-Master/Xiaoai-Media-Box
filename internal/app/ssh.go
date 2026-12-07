package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/sshcred"
)

// MigrateSSHKeys 把老配置里的 ssh_key（磁盘文件路径）读进加密容器，然后清空该字段。
//
// 幂等：迁移成功后配置里不再有 ssh_key；某台失败（文件不存在/权限）就保留原字段，
// 下次启动重试，本次启动会因该音箱缺凭据而直接报错（不再降级 noop）。
func MigrateSSHKeys(cfg *config.Config) {
	if cfg == nil {
		return
	}
	creds, err := sshcred.Load(cfg.SSHCredFile, cfg.SSHCredKeyFile)
	if err != nil {
		log.Printf("⚠️ %v", err)
		creds = sshcred.File{}
	}

	changed := 0
	for i := range cfg.Speakers {
		sp := &cfg.Speakers[i]
		ctl := strings.ToLower(sp.Control)
		if (ctl != "ssh" && !strings.EqualFold(sp.StatusMode, "ssh")) || sp.SSHKey == "" {
			continue
		}
		keyPath := sp.SSHKey
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			log.Printf("[%s] ⚠️ 迁移 SSH 私钥失败（%s）：%v —— 请到「设置」页重新上传", sp.Name, keyPath, err)
			continue
		}
		creds[sp.ID] = sshcred.Entry{
			Type:       "key",
			Username:   sp.SSHUser,
			PrivateKey: string(raw),
			UpdatedAt:  time.Now().Unix(),
		}
		sp.SSHKey = ""
		changed++
		log.Printf("[%s] 已把 SSH 私钥从 %s 导入加密容器", sp.Name, keyPath)
	}
	if changed == 0 {
		return
	}
	if err := sshcred.Save(cfg.SSHCredFile, cfg.SSHCredKeyFile, creds); err != nil {
		log.Printf("⚠️ 保存 SSH 凭据失败：%v（下次启动重试）", err)
		return
	}
	if _, err := config.Save(*cfg); err != nil {
		log.Printf("⚠️ 配置写回失败（ssh_key 仍在，下次启动重试）：%v", err)
		return
	}
	log.Printf("✅ 已迁移 %d 台音箱的 SSH 私钥到加密容器：%s", changed, cfg.SSHCredFile)
}

func (a *App) registerSSH(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/ssh/credentials", a.hSSHCredList)
	mux.HandleFunc("PUT /api/admin/ssh/credential/{speaker}", a.hSSHCredPut)
	mux.HandleFunc("DELETE /api/admin/ssh/credential/{speaker}", a.hSSHCredDelete)
	mux.HandleFunc("POST /api/admin/ssh/test", a.hSSHTest)
}

func (a *App) hSSHCredList(w http.ResponseWriter, r *http.Request) {
	a.credMu.Lock()
	list := a.sshCreds.Redacted()
	a.credMu.Unlock()
	writeJSON(w, 200, map[string]any{
		"ok":          true,
		"path":        a.cfg.SSHCredFile,
		"credentials": list,
	})
}

// checkPendingSpeakerID 校验「可能还没进配置」的音箱 id。
// 规则与 config.Validate 保持一致（会进快照文件名和 HA entity_id）。
func checkPendingSpeakerID(id string) error {
	if id == "" {
		return fmt.Errorf("缺少 speaker")
	}
	if len(id) > 64 {
		return fmt.Errorf("speaker id 太长（超过 64 个字符）")
	}
	if strings.ContainsAny(id, "/\\ \t\n") || strings.HasPrefix(id, ".") {
		return fmt.Errorf("speaker id=%q 不能包含斜杠、空白或以点开头", id)
	}
	return nil
}

func (a *App) hSSHCredPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("speaker")
	if err := checkPendingSpeakerID(id); err != nil {
		writeErr(w, 400, err)
		return
	}
	// 允许给「还没落盘/还没重启生效」的音箱预存凭据：配置向导在 finish 前
	// 没有配置文件，管理页新增 ssh 音箱也只写盘不热更新 a.cfg。只查内存会导致
	// 这两条正常流程都 404；按 id 预存没有副作用（只是加密容器里的一个键）。
	sp, known := a.findSpeakerForCreds(id)

	var e sshcred.Entry
	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := json.Unmarshal(body, &e); err != nil {
		writeErr(w, 400, fmt.Errorf("请求体不是合法 JSON：%w", err))
		return
	}
	if e.Username == "" && known {
		e.Username = sp.SSHUser
	}
	if err := e.Validate(); err != nil {
		writeErr(w, 400, err)
		return
	}
	e.UpdatedAt = time.Now().Unix()

	a.credMu.Lock()
	next := make(sshcred.File, len(a.sshCreds)+1)
	for k, v := range a.sshCreds {
		next[k] = v
	}
	next[id] = e
	if err := sshcred.Save(a.cfg.SSHCredFile, a.cfg.SSHCredKeyFile, next); err != nil {
		a.credMu.Unlock()
		writeErr(w, 500, err)
		return
	}
	a.sshCreds = next
	a.credMu.Unlock()

	writeJSON(w, 200, map[string]any{
		"ok": true, "speaker": id, "type": e.Type,
		// 播放器在构造期就拿到了凭据，换凭据必须重启才生效
		"requires_restart": true,
	})
}

func (a *App) hSSHCredDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("speaker")
	if id == "" {
		writeErr(w, 400, fmt.Errorf("缺少 speaker"))
		return
	}
	a.credMu.Lock()
	next := make(sshcred.File, len(a.sshCreds))
	for k, v := range a.sshCreds {
		if k != id {
			next[k] = v
		}
	}
	if err := sshcred.Save(a.cfg.SSHCredFile, a.cfg.SSHCredKeyFile, next); err != nil {
		a.credMu.Unlock()
		writeErr(w, 500, err)
		return
	}
	a.sshCreds = next
	a.credMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "speaker": id, "requires_restart": true})
}

// hSSHTest 用「界面上刚填的内容」真连一次；只有 body 没带凭据时才回收已保存的。
// 失败返回 200 + ok:false（和 setup/probe 一样：连不上是正常答案，不是 HTTP 错误）。
func (a *App) hSSHTest(w http.ResponseWriter, r *http.Request) {
	// 注意不要把 Entry 匿名嵌进一个也有 Username 的结构体：JSON 同名字段会互相
	// 冲突并被整体丢弃（Go 的编码规则），表现为「用户名永远为空」。
	var req struct {
		Speaker string `json:"speaker"`
		Host    string `json:"host"`
		sshcred.Entry
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, fmt.Errorf("请求体不是合法 JSON：%w", err))
		return
	}

	host := strings.TrimSpace(req.Host)
	defaultUser := strings.TrimSpace(req.Username) // Entry.Username 兼具「默认登录用户」
	if req.Speaker != "" {
		// 新加的音箱可能还没进配置/还没重启，只按请求体里的 host 测试即可
		if sp, ok := a.findSpeakerForCreds(req.Speaker); ok {
			if host == "" {
				host = sp.SSHHost
			}
			if defaultUser == "" {
				defaultUser = sp.SSHUser
			}
		}
	}
	if host == "" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "缺少 host（音箱地址）"})
		return
	}

	cred := req.Entry
	if cred.Type == "" && req.Speaker != "" {
		a.credMu.Lock()
		cred = a.sshCreds[req.Speaker]
		a.credMu.Unlock()
	}
	if cred.Type == "" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "没有可用的凭据（先填私钥或密码）"})
		return
	}
	bctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := sshcred.Test(bctx, host, defaultUser, cred)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error(), "output": strings.TrimSpace(out)})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "output": strings.TrimSpace(out),
		"message": "连接成功，已读到设备播放状态",
	})
}

// findSpeakerForCreds 先查运行中的配置，再查磁盘配置。
//
// 为什么需要磁盘：管理页新增一台 ssh 音箱时，配置只写盘、不会热更新到
// a.cfg；这时用户紧接着上传凭据，若只查内存会得到 404，流程就断了。
func (a *App) findSpeakerForCreds(id string) (config.SpeakerConfig, bool) {
	if sp, ok := a.findSpeaker(id); ok {
		return sp, true
	}
	cfg, err := a.diskConfig()
	if err != nil {
		return config.SpeakerConfig{}, false
	}
	for _, sp := range cfg.Speakers {
		if sp.ID == id {
			return sp, true
		}
	}
	return config.SpeakerConfig{}, false
}

func (a *App) findSpeaker(id string) (config.SpeakerConfig, bool) {
	for _, sp := range a.cfg.Speakers {
		if sp.ID == id {
			return sp, true
		}
	}
	return config.SpeakerConfig{}, false
}
