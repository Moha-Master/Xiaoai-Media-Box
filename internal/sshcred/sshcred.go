// Package sshcred 管理 SSH 凭据（私钥 / 密码）。
//
// 存储复用 internal/auth 的 AES-256-GCM 容器：ssh.json + ssh.json.key（0600），
// 与 cookie.json / .mina_token.json 同级。运行期解密到内存直接交给
// golang.org/x/crypto/ssh，**不落明文私钥文件**——这是从系统 ssh 命令换过来的
// 主要理由：`ssh -i` 必须有一个磁盘上的文件，上传就得写一份明文副本。
package sshcred

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
)

// Entry 是一台音箱的 SSH 认证信息。key 与 password 二选一。
type Entry struct {
	Type       string `json:"type"`                  // key | password
	Username   string `json:"username,omitempty"`    // 为空时用 ssh_user / root
	PrivateKey string `json:"private_key,omitempty"` // OpenSSH 或 PEM 私钥原文
	Passphrase string `json:"passphrase,omitempty"`  // 私钥口令（可选）
	Password   string `json:"password,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

// File 按 speaker id 索引。
type File map[string]Entry

// Public 是给前端的脱敏视图：绝不包含私钥/密码。
type Public struct {
	Type          string `json:"type"`
	Username      string `json:"username,omitempty"`
	HasPassphrase bool   `json:"has_passphrase"`
	UpdatedAt     int64  `json:"updated_at,omitempty"`
}

func Load(path, keyPath string) (File, error) {
	out := File{}
	if path == "" {
		return out, nil
	}
	ok, err := auth.LoadSealedJSON(path, keyPath, &out)
	if err != nil {
		return nil, fmt.Errorf("读取 SSH 凭据失败：%w", err)
	}
	if !ok || out == nil {
		return File{}, nil
	}
	return out, nil
}

func Save(path, keyPath string, f File) error {
	if path == "" {
		return errors.New("SSH 凭据文件路径为空")
	}
	if err := auth.SaveSealedJSON(path, keyPath, f); err != nil {
		return fmt.Errorf("写入 SSH 凭据失败：%w", err)
	}
	return nil
}

// Redacted 返回可直接交给前端的视图（不含任何秘密）。
func (f File) Redacted() map[string]Public {
	out := make(map[string]Public, len(f))
	for id, e := range f {
		out[id] = Public{
			Type:          e.Type,
			Username:      e.Username,
			HasPassphrase: e.Passphrase != "",
			UpdatedAt:     e.UpdatedAt,
		}
	}
	return out
}

// Validate 只做「能不能用」，不碰网络。
func (e Entry) Validate() error {
	switch e.Type {
	case "key":
		if strings.TrimSpace(e.PrivateKey) == "" {
			return errors.New("私钥内容为空")
		}
		if _, err := parseSigner(e); err != nil {
			return fmt.Errorf("私钥无法解析：%w", err)
		}
	case "password":
		if e.Password == "" {
			return errors.New("密码为空")
		}
	default:
		return fmt.Errorf("认证方式 %q 不支持（key | password）", e.Type)
	}
	return nil
}

// AuthMethods 把凭据转成 x/crypto/ssh 的认证方法。
func AuthMethods(e Entry) ([]ssh.AuthMethod, error) {
	switch e.Type {
	case "key":
		signer, err := parseSigner(e)
		if err != nil {
			return nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	case "password":
		if e.Password == "" {
			return nil, errors.New("密码为空")
		}
		return []ssh.AuthMethod{ssh.Password(e.Password)}, nil
	default:
		return nil, fmt.Errorf("认证方式 %q 不支持（key | password）", e.Type)
	}
}

func parseSigner(e Entry) (ssh.Signer, error) {
	pem := []byte(strings.TrimSpace(e.PrivateKey) + "\n")
	if e.Passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(pem, []byte(e.Passphrase))
	}
	return ssh.ParsePrivateKey(pem)
}

// DefaultUser 是 SSH 用户名的缺省值。
func DefaultUser(user string) string {
	if strings.TrimSpace(user) == "" {
		return "root"
	}
	return strings.TrimSpace(user)
}

// SplitHost 把 `root@192.168.1.20:2222` 拆成 (user, "192.168.1.20:2222")。
//
// 用户名优先级：地址里的 user@ > 配置里的 ssh_user > root。
// 端口缺省 22；IPv6 的 [::1] 也能处理。
func SplitHost(raw, defaultUser string) (user, addr string) {
	host := strings.TrimSpace(raw)
	user = DefaultUser(defaultUser)
	if i := strings.LastIndex(host, "@"); i >= 0 {
		if u := strings.TrimSpace(host[:i]); u != "" {
			user = u
		}
		host = host[i+1:]
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return user, host
	}
	host = strings.TrimSpace(host)
	host = strings.Trim(host, "[]")
	return user, net.JoinHostPort(host, "22")
}

// Dial 建立一条一次性 SSH 连接。timeout 同时约束拨号与握手，也**保留**成 conn 的
// deadline——这种连接的语义就是「一次操作一次连接」，上层不需要长连。
func Dial(ctx context.Context, addr, user string, methods []ssh.AuthMethod, timeout time.Duration) (*ssh.Client, error) {
	return dialSSH(ctx, addr, user, methods, timeout, false)
}

// DialPersist 建立一条长连接：握手阶段仍有超时，但**握手完成后清掉 deadline**，
// 否则按一次连接设计的 deadline 会在 8~15s 后把长连接自己掐死。
//
// 长连接的存活依赖调用方的 keepalive（见 internal/player 的 keepaliveLoop）：
// x/crypto 不会自动发心跳，TCP keepalive 的内核探测次数不可控（默认 9×75s）。
func DialPersist(ctx context.Context, addr, user string, methods []ssh.AuthMethod, timeout time.Duration) (*ssh.Client, error) {
	return dialSSH(ctx, addr, user, methods, timeout, true)
}

func dialSSH(ctx context.Context, addr, user string, methods []ssh.AuthMethod, timeout time.Duration, persist bool) (*ssh.Client, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	d := net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接 %s 失败：%w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User: user,
		Auth: methods,
		// 与原来的 `StrictHostKeyChecking=no` 保持一致：局域网内自管设备，
		// 不做 known_hosts 的 TOFU 交互。
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         timeout,
	})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("SSH 握手失败（%s@%s）：%w", user, addr, err)
	}
	if persist {
		_ = conn.SetDeadline(time.Time{})
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// Test 用给定凭据真连一次，并执行一条只读 ubus 命令。
// 向导/设置页在保存前调用它，避免「配完才发现连不上」。
func Test(ctx context.Context, rawHost, defaultUser string, e Entry) (string, error) {
	user, addr := SplitHost(rawHost, defaultUser)
	methods, err := AuthMethods(e)
	if err != nil {
		return "", err
	}
	client, err := Dial(ctx, addr, user, methods, 6*time.Second)
	if err != nil {
		return "", err
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.CombinedOutput("ubus -t 3 call mediaplayer player_get_play_status")
	if err != nil {
		return string(out), fmt.Errorf("已连上，但远端命令失败：%w（输出：%s）", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
