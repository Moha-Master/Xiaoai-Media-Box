// Package webauth 是 WebUI 与 HTTP 接口的访问密码。
//
// 存储：AES-256-GCM 容器 auth.json + auth.json.key（0600），与 cookie.json /
// ssh.json 同级同规则。配置文件里**不放**密码或散列，判据是「auth.json 里有没有
// password_hash」——这样手工翻 config.json 看不到任何密码痕迹。
//
// 会话：HMAC-SHA256 签名的 cookie，密钥是 auth.json 里的随机 session_key，
// 所以服务重启（包括向导完成后的 syscall.Exec）不会把用户踢下线；改密码会轮换
// session_key，旧 cookie 立即作废。
//
// 设备/HA：接口同时接受 `Authorization: Bearer <密码>`。bcrypt 校验较慢
// （cost 12 ≈ 250ms），这里缓存最近一次成功校验的明文摘要，避免每个请求都算一次。
package webauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
)

const (
	// MinPasswordLen 是密码的最小长度（按字符计，不是字节）。
	MinPasswordLen = 8
	// MaxPasswordLen 防止拿超长输入喂 bcrypt（bcrypt 本身也只取前 72 字节）。
	MaxPasswordLen = 256
	// SessionTTL 是登录 cookie 的有效期。
	SessionTTL = 30 * 24 * time.Hour

	bcryptCost = 12

	// 登录失败限速：连续失败 5 次开始锁，30s 起步、每次翻倍，最长 5 分钟。
	maxLoginFailures = 5
	baseLockout      = 30 * time.Second
	maxLockout       = 5 * time.Minute

	// 最近一次 bcrypt 校验成功的缓存时长（给 Bearer 用）。
	verifyCacheTTL = 10 * time.Minute
)

// File 是 auth.json 解密后的内容。字段少而稳定，方便手工排障。
type File struct {
	PasswordHash string `json:"password_hash"`
	// SessionKey 是 cookie 签名密钥（32 字节 hex）。改密码时轮换 = 全端下线。
	SessionKey string `json:"session_key"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

type failState struct {
	count   int
	until   time.Time
	updated time.Time
}

// Store 是访问密码的运行时状态。所有方法并发安全。
type Store struct {
	mu         sync.Mutex
	path       string
	keyPath    string
	file       File
	noPass     bool
	verified   string // 最近一次校验成功的明文 SHA-256（hex），空 = 无缓存
	verifiedAt time.Time
	fails      map[string]*failState
}

// Load 读取凭据文件；文件不存在返回空 Store（= 还没设置密码），不算错误。
func Load(path, keyPath string) (*Store, error) {
	s := New(path, keyPath)
	if path == "" {
		return s, nil
	}
	var f File
	ok, err := auth.LoadSealedJSON(path, keyPath, &f)
	if err != nil {
		return nil, fmt.Errorf("读取访问密码失败：%w", err)
	}
	if ok {
		s.file = f
	}
	return s, nil
}

// New 返回一个指向给定路径的空 Store（用于凭据文件损坏时重新设置密码）。
func New(path, keyPath string) *Store {
	return &Store{path: path, keyPath: keyPath, fails: map[string]*failState{}}
}

func (s *Store) PasswordSet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.file.PasswordHash != ""
}

func (s *Store) NoPassword() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noPass
}

// SetNoPassword 对应 `-no-password`：整套检查直接旁路。
func (s *Store) SetNoPassword(v bool) {
	s.mu.Lock()
	s.noPass = v
	s.mu.Unlock()
}

// SetPassword 设置/修改密码并立即落盘。
//
// 同时生成新的 session_key：改密码 = 所有已登录设备下线，这是预期行为。
func (s *Store) SetPassword(plain string) error {
	if err := ValidatePassword(plain); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return fmt.Errorf("生成密码散列失败：%w", err)
	}
	key, err := randomHex(32)
	if err != nil {
		return fmt.Errorf("生成会话密钥失败：%w", err)
	}

	s.mu.Lock()
	s.file = File{PasswordHash: string(hash), SessionKey: key, UpdatedAt: time.Now().Unix()}
	s.verified = ""
	s.verifiedAt = time.Time{}
	s.fails = map[string]*failState{}
	snapshot := s.file
	s.mu.Unlock()

	return s.save(snapshot)
}

func (s *Store) save(f File) error {
	if s.path == "" {
		return fmt.Errorf("访问密码文件路径为空")
	}
	if err := auth.SaveSealedJSON(s.path, s.keyPath, f); err != nil {
		return fmt.Errorf("写入访问密码失败：%w", err)
	}
	return nil
}

// ValidatePassword 只检查形式（长度），不碰网络/磁盘。
func ValidatePassword(plain string) error {
	if strings.TrimSpace(plain) == "" {
		return fmt.Errorf("密码不能为空")
	}
	n := utf8.RuneCountInString(plain)
	if n < MinPasswordLen {
		return fmt.Errorf("密码至少 %d 个字符（当前 %d）", MinPasswordLen, n)
	}
	if n > MaxPasswordLen {
		return fmt.Errorf("密码过长（最多 %d 个字符）", MaxPasswordLen)
	}
	return nil
}

// Verify 校验明文密码。成功后缓存摘要，给后续 Bearer 请求省掉 bcrypt。
func (s *Store) Verify(plain string) bool {
	s.mu.Lock()
	hash := s.file.PasswordHash
	if plain != "" && s.verified != "" && time.Since(s.verifiedAt) < verifyCacheTTL &&
		subtle.ConstantTimeCompare([]byte(sumHex(plain)), []byte(s.verified)) == 1 {
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()

	if hash == "" || plain == "" {
		return false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) != nil {
		return false
	}
	s.mu.Lock()
	// 校验期间可能刚改过密码，别把旧密码的摘要写进缓存
	if s.file.PasswordHash == hash {
		s.verified = sumHex(plain)
		s.verifiedAt = time.Now()
	}
	s.mu.Unlock()
	return true
}

// VerifyCredential 接受两种 Bearer 内容：会话令牌或明文密码。
// 会话令牌优先（无 bcrypt 开销），这样脚本/HA 也可以把登录拿到的 cookie 当 token。
func (s *Store) VerifyCredential(token string) bool {
	if token == "" {
		return false
	}
	if s.ValidSession(token) {
		return true
	}
	return s.Verify(token)
}

// ---------- 会话 ----------

// IssueSession 生成一个新 cookie 值（不写响应头，由调用方决定 Cookie 属性）。
func (s *Store) IssueSession() (string, time.Time) {
	exp := time.Now().Add(SessionTTL)
	s.mu.Lock()
	key := s.sessionKeyLocked()
	s.mu.Unlock()
	return signSession(key, exp), exp
}

// ValidSession 检查签名与过期时间。
func (s *Store) ValidSession(token string) bool {
	i := strings.LastIndexByte(token, '.')
	if i <= 0 || i == len(token)-1 {
		return false
	}
	payloadB, err := base64.RawURLEncoding.DecodeString(token[:i])
	if err != nil {
		return false
	}
	sigB, err := base64.RawURLEncoding.DecodeString(token[i+1:])
	if err != nil {
		return false
	}
	payload := string(payloadB)
	if !strings.HasPrefix(payload, "v1:") {
		return false
	}
	exp, err := strconv.ParseInt(payload[3:], 10, 64)
	if err != nil || time.Now().Unix() >= exp {
		return false
	}
	s.mu.Lock()
	key := s.sessionKeyLocked()
	s.mu.Unlock()
	if len(key) == 0 {
		return false
	}
	want := hmacSum(key, payload)
	return hmac.Equal(sigB, want)
}

func (s *Store) sessionKeyLocked() []byte {
	if s.file.SessionKey == "" {
		return nil
	}
	raw, err := hex.DecodeString(s.file.SessionKey)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(append([]byte("xmb-session:"), raw...))
	return sum[:]
}

func signSession(key []byte, exp time.Time) string {
	payload := "v1:" + strconv.FormatInt(exp.Unix(), 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(hmacSum(key, payload))
}

func hmacSum(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(payload))
	return m.Sum(nil)
}

// ---------- 登录失败限速 ----------

// Allow 回答「这个来源现在能不能尝试登录」。被锁时返回剩余等待时间。
func (s *Store) Allow(ip string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fails[ip]
	if f == nil || f.until.IsZero() {
		return true, 0
	}
	if wait := time.Until(f.until); wait > 0 {
		return false, wait
	}
	return true, 0
}

// NoteFailure 记录一次失败；达到阈值后开始指数退避锁定。
func (s *Store) NoteFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fails == nil {
		s.fails = map[string]*failState{}
	}
	cleanupFailures(s.fails)
	f := s.fails[ip]
	if f == nil {
		f = &failState{}
		s.fails[ip] = f
	}
	f.count++
	f.updated = time.Now()
	if f.count < maxLoginFailures {
		return
	}
	shift := f.count - maxLoginFailures
	if shift > 4 {
		shift = 4
	}
	lock := baseLockout << shift
	if lock > maxLockout {
		lock = maxLockout
	}
	f.until = time.Now().Add(lock)
}

// NoteSuccess 登录成功后清掉该来源的失败记录。
func (s *Store) NoteSuccess(ip string) {
	s.mu.Lock()
	delete(s.fails, ip)
	s.mu.Unlock()
}

func cleanupFailures(m map[string]*failState) {
	if len(m) < 512 {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for k, v := range m {
		if v.updated.Before(cutoff) && v.until.Before(time.Now()) {
			delete(m, k)
		}
	}
}

func sumHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
