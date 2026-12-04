package live

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Subscription 是一条直播订阅（配置里的 live.subscriptions[] 项）。
type Subscription struct {
	Name string
	URL  string
}

// Service 管理订阅的拉取、解析与缓存：内存一份最新快照，失败保留旧副本。
//
// 并发约定：Reload/Refresh 可以在任意 goroutine 调；读侧（Snapshot/NowNext）
// 只拿锁读指针，永不阻塞在网络上——调度器每 500ms 会查节目单，
// 绝不能被一次上游抖动卡住。
type Service struct {
	client *http.Client

	mu     sync.RWMutex
	subs   []Subscription
	pl     *Playlist // nil = 从未成功拉取
	epg    *EPG
	err    string // 最近一次刷新失败的原因（完全成功则清空）
	at     time.Time
	loaded bool // 首次 Refresh 是否已经跑过（不管成败）
}

func NewService(subs []Subscription) *Service {
	return &Service{
		// 30s 超时：拉订阅/EPG 发生在后台 goroutine 或点「刷新」时，
		// 上游经常是家宽代理，慢的时候 10s+ 常见，不能掐太死。
		client: &http.Client{Timeout: 30 * time.Second},
		subs:   append([]Subscription(nil), subs...),
	}
}

// Reload 替换订阅列表（配置页保存后热生效，不需要重启）。
// 不会立刻拉取——由调用方决定是同步 Refresh 还是等下一个周期。
func (s *Service) Reload(subs []Subscription) {
	s.mu.Lock()
	s.subs = append([]Subscription(nil), subs...)
	s.mu.Unlock()
}

// Subscriptions 返回当前订阅列表（给配置页回显）。
func (s *Service) Subscriptions() []Subscription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Subscription(nil), s.subs...)
}

// Status 是快照概览（给 /api/live/channels 的 meta 用）。
type Status struct {
	Channels int    `json:"channels"`
	Groups   int    `json:"groups"`
	EPGOK    bool   `json:"epg_ok"`
	At       int64  `json:"at"` // unix 秒；0 = 从未成功
	Err      string `json:"err,omitempty"`
	Loaded   bool   `json:"loaded"`
}

func (s *Service) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{At: s.at.Unix(), Err: s.err, Loaded: s.loaded}
	if s.pl != nil {
		st.Channels, st.Groups = s.pl.Total, len(s.pl.Groups)
	}
	st.EPGOK = s.epg != nil && s.epg.len() > 0
	return st
}

// Snapshot 返回当前频道表（可能为 nil：从未拉取成功）。
func (s *Service) Snapshot() *Playlist {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pl
}

// NowNext 查频道在当前时刻的节目（不阻塞在网络 I/O）。
func (s *Service) NowNext(ch *Channel, at time.Time) (now, next *Program, ok bool) {
	s.mu.RLock()
	epg := s.epg
	s.mu.RUnlock()
	return epg.NowNext(ch.EPGKeys(), at)
}

// Programs 查频道在 [from,to) 的节目列表（全天节目单接口，全屏播放页消费）。
func (s *Service) Programs(ch *Channel, from, to time.Time) []Program {
	s.mu.RLock()
	epg := s.epg
	s.mu.RUnlock()
	return epg.Programs(ch.EPGKeys(), from, to)
}

// Refresh 拉取全部订阅并解析；EPG 用订阅头行的 x-tvg-url。
// 单个订阅失败保留旧频道表并记录原因；返回的 error 只描述「部分失败」，
// 数据本身可能已经更新——调用方按 Status() 看全貌。
func (s *Service) Refresh(ctx context.Context) error {
	s.mu.RLock()
	subs := append([]Subscription(nil), s.subs...)
	s.mu.RUnlock()

	if len(subs) == 0 {
		s.mu.Lock()
		s.loaded = true
		s.mu.Unlock()
		return nil
	}

	var (
		m       = newMerger()
		epgURLs []string
		errs    []string
		gotOne  bool
	)
	for _, sub := range subs {
		raw, err := s.fetch(ctx, sub.URL, 8<<20)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", sub.Name, err))
			continue
		}
		pl, err := ParseM3U(sub.Name, bytes.NewReader(raw))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", sub.Name, err))
		}
		if pl == nil || pl.Total == 0 {
			continue // 这份订阅没贡献频道；旧数据由「全部失败」分支兜底
		}
		gotOne = true
		epgURLs = append(epgURLs, pl.EPGURLs...)
		for _, ch := range pl.Channels() {
			m.mergeChannel(ch)
		}
	}
	if !gotOne {
		s.mu.Lock()
		s.loaded = true
		s.err = strings.Join(errs, "；")
		hadOld := s.pl != nil
		s.mu.Unlock()
		if hadOld {
			return fmt.Errorf("订阅刷新失败（沿用旧频道表）：%s", strings.Join(errs, "；"))
		}
		return fmt.Errorf("订阅刷新失败：%s", strings.Join(errs, "；"))
	}

	newPL := m.playlist(epgURLs)
	s.mu.Lock()
	s.pl = newPL
	s.loaded = true
	s.err = strings.Join(errs, "；")
	s.at = time.Now()
	s.mu.Unlock()

	// EPG 拉取失败不影响频道表可用：now/next 缺失时前端隐藏节目进度
	if len(epgURLs) > 0 {
		if raw, err := s.fetch(ctx, epgURLs[0], 64<<20); err == nil {
			epg, perr := ParseEPG(bytes.NewReader(raw), time.Now())
			switch {
			case perr != nil:
				log.Printf("[live] 节目单解析异常（保留旧副本）：%v", perr)
			case epg != nil && epg.len() > 0:
				s.mu.Lock()
				s.epg = epg
				s.mu.Unlock()
			}
		} else {
			log.Printf("[live] 节目单拉取失败（保留旧副本）：%v", err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("部分订阅失败：%s", strings.Join(errs, "；"))
	}
	return nil
}

// Run 是后台刷新循环：启动即异步拉一次（不阻塞服务启动），之后按间隔刷新。
// interval <= 0 表示关闭自动刷新（仍可经管理接口手动触发）。
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	go func() {
		c, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if err := s.Refresh(c); err != nil {
			log.Printf("[live] 首次刷新订阅：%v", err)
		}
		if st := s.Status(); st.Channels > 0 {
			log.Printf("[live] 订阅就绪：%d 个分组 / %d 个频道 / EPG=%v", st.Groups, st.Channels, st.EPGOK)
		}
	}()
	if interval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c, cancel := context.WithTimeout(ctx, 120*time.Second)
				if err := s.Refresh(c); err != nil {
					log.Printf("[live] 周期刷新：%v", err)
				}
				cancel()
			}
		}
	}()
}

// liveUA 是拉订阅 / EPG / 源探测共用的 User-Agent（probe.go 也用它）。
const liveUA = "Mozilla/5.0 (xiaoai-mb live)"

func (s *Service) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", liveUA)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("响应体为空")
	}
	return raw, nil
}
