package app

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// 设备命令 Intent Queue。
//
// 目的：把高频控制意图（连点上一首/下一首/跳播/切频道）在**解析媒体之前**合并，
// 一批只走一次「resolve → 下发 → 回读」的重路径。详见 docs/COMMAND-GATEWAY.md。
//
// 边界：
//   - 只收 play / next / prev / jump / 直播起播 / 直播换台；
//   - pause/resume/stop 仍直接执行，但和 worker 共用 Session.execMu，保证顺序；
//   - volume/seek 有各自的合并机制，不进这个队列；
//   - enqueue 不合并（每一条都有语义）。

type intentKind int

const (
	intentPlay intentKind = iota
	intentNext
	intentPrev
	intentJump
	intentLivePlay
	intentLiveStep
)

const (
	// intentQuiet：最后一条意图之后静默多久才开始执行。
	// 60ms 对单次点击无感，却能把一阵连点聚成一批。
	intentQuiet = 60 * time.Millisecond
	// intentMaxDelay：持续连点时的最长攒批时间，避免一直不执行。
	intentMaxDelay = 300 * time.Millisecond
)

type intent struct {
	kind     intentKind
	play     *playReq
	jump     *int
	liveKey  string
	liveLine *int
	delta    int // next/prev（±1）或 liveStep（±1）
	seq      uint64
	done     chan intentResult
}

type intentResult struct {
	status    string // applied / superseded / error
	err       error
	seq       uint64
	predicted map[string]any
	queue     any // queue.QueueView（避免 import 循环/类型别名噪音）
}

type pendingIntent struct {
	play      *playReq
	liveKey   string
	liveLine  *int
	liveDelta int
	jump      *int
	delta     int
	waiters   []*intent
	maxSeq    uint64
	firstAt   time.Time
	lastAt    time.Time
}

type intentQueue struct {
	s       *Session
	mu      sync.Mutex
	pending *pendingIntent
	running bool
	nextSeq uint64

	// apply 仅测试注入：非 nil 时替代真实执行（避免测试解析媒体/碰设备）。
	apply func(*pendingIntent) intentResult
}

// submit 把一条意图并入当前批次，并等待它所在批次执行完（被覆盖时立即返回）。
func (q *intentQueue) submit(ctx context.Context, it *intent) intentResult {
	it.done = make(chan intentResult, 1)

	q.mu.Lock()
	q.nextSeq++
	it.seq = q.nextSeq
	if q.pending == nil {
		q.pending = &pendingIntent{firstAt: time.Now()}
	}
	p := q.pending

	superseded := mergeIntent(p, it)
	p.waiters = append(p.waiters, it)
	p.lastAt = time.Now()
	if it.seq > p.maxSeq {
		p.maxSeq = it.seq
	}

	// 被新 play/live 覆盖的旧意图立即返回，不让调用方白等一整个批次。
	if len(superseded) > 0 {
		pred := q.s.predictPendingLocked(p)
		for _, w := range superseded {
			w.done <- intentResult{status: "superseded", seq: p.maxSeq, predicted: pred}
		}
	}

	if !q.running {
		q.running = true
		go q.loop()
	}
	q.mu.Unlock()

	select {
	case r := <-it.done:
		return r
	case <-ctx.Done():
		return intentResult{status: "error", err: ctx.Err(), seq: it.seq}
	}
}

// mergeIntent 把一条新意图并入批次；返回被它作废的旧等待者。
// 规则见 docs/COMMAND-GATEWAY.md §4.3。
func mergeIntent(p *pendingIntent, it *intent) (superseded []*intent) {
	switch it.kind {
	case intentPlay:
		// 新 play 会重建队列：之前的导航/直播意图全部作废。
		superseded = p.waiters
		p.waiters = nil
		p.play = it.play
		p.liveKey, p.liveLine, p.liveDelta = "", nil, 0
		p.jump, p.delta = nil, 0
	case intentLivePlay:
		superseded = p.waiters
		p.waiters = nil
		p.liveKey, p.liveLine = it.liveKey, it.liveLine
		p.liveDelta = 0
		p.play, p.jump, p.delta = nil, nil, 0
	case intentNext, intentPrev:
		d := 1
		if it.kind == intentPrev {
			d = -1
		}
		if p.jump != nil {
			*p.jump += d
		} else {
			p.delta += d
		}
	case intentJump:
		idx := *it.jump
		p.jump = &idx
		p.delta = 0
	case intentLiveStep:
		p.liveDelta += it.delta
	}
	return superseded
}

func (q *intentQueue) loop() {
	for {
		q.mu.Lock()
		if q.pending == nil {
			q.running = false
			q.mu.Unlock()
			return
		}
		p := q.pending
		now := time.Now()
		wait := intentQuiet - now.Sub(p.lastAt)
		if now.Sub(p.firstAt) >= intentMaxDelay {
			wait = 0 // 连续点击也不能无限攒
		}
		if wait > 0 {
			q.mu.Unlock()
			time.Sleep(wait)
			continue
		}
		q.pending = nil
		q.mu.Unlock()

		res := q.execute(p)
		res.seq = p.maxSeq
		if res.err != nil {
			res.status = "error"
		} else {
			res.status = "applied"
			res.queue = q.s.view(5)
		}
		res.predicted = q.s.predictApplied(p)
		for _, w := range p.waiters {
			w.done <- res
		}
	}
}

// execute 在当前 goroutine 内执行一个聚合批次；execMu 保证与 pause/stop/seek 等
// 轻命令互斥（顺序：execMu → transportMu/seekApplyMu → player）。
func (q *intentQueue) execute(p *pendingIntent) intentResult {
	if q.apply != nil {
		return q.apply(p)
	}
	s := q.s
	s.execMu.Lock()
	defer s.execMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch {
	case p.play != nil:
		tracks, source, err := s.app.resolveTracks(*p.play)
		if err != nil {
			return intentResult{err: fmt.Errorf("解析播放内容失败：%w", err)}
		}
		if len(tracks) == 0 {
			return intentResult{err: fmt.Errorf("没有找到可播放的歌曲")}
		}
		s.q.Replace(tracks, source, p.play.Index)
		// 手动换成普通歌单/搜索播放，退出无限心动（原因推给 UI，不静默消失）
		s.StopHotmode("已切换到其他播放来源")
		if err := s.startCurrent(ctx); err != nil {
			return intentResult{err: err}
		}
		if p.delta != 0 {
			if err := s.moveBy(ctx, p.delta); err != nil {
				return intentResult{err: err}
			}
		}
	case p.liveKey != "" || p.liveDelta != 0:
		if p.liveKey != "" {
			ch, ok := s.app.liveChannelByKey(p.liveKey)
			if !ok {
				return intentResult{err: fmt.Errorf("频道不存在（订阅可能刚刷新过，请刷新页面）")}
			}
			line := 0
			if p.liveLine != nil {
				line = *p.liveLine
			}
			if err := s.StartLive(ctx, ch, line); err != nil {
				return intentResult{err: err}
			}
		}
		if p.liveDelta != 0 {
			if err := s.LiveStep(ctx, p.liveDelta); err != nil {
				return intentResult{err: err}
			}
		}
	case p.jump != nil:
		if _, _, ok := s.q.Jump(*p.jump); !ok {
			return intentResult{err: fmt.Errorf("队列为空")}
		}
		if err := s.startCurrent(ctx); err != nil {
			return intentResult{err: err}
		}
	default:
		if p.delta != 0 {
			if err := s.moveBy(ctx, p.delta); err != nil {
				return intentResult{err: err}
			}
		}
	}

	s.intentApplied.Store(p.maxSeq)
	return intentResult{}
}

// predictPendingLocked 在合并阶段算「最终会落到哪里」，只提供展示用的轻量元数据，
// 不解析任何媒体。调用方持有 q.mu（内部会拿 queue 自己的锁，注意不要反向）。
func (s *Session) predictPendingLocked(p *pendingIntent) map[string]any {
	if p.play != nil {
		return map[string]any{"kind": "play"}
	}
	if p.liveKey != "" || p.liveDelta != 0 {
		return s.predictLive(p.liveKey, p.liveDelta)
	}
	return s.predictNav(p.jump, p.delta)
}

// predictApplied 在批次执行完后取真实落点（队列/直播当前状态）。
func (s *Session) predictApplied(p *pendingIntent) map[string]any {
	if p.liveKey != "" || p.liveDelta != 0 {
		if lv, ok := s.livePayload(); ok {
			return map[string]any{
				"kind":  "live",
				"key":   lv["key"],
				"name":  lv["name"],
				"group": lv["group"],
			}
		}
		return nil
	}
	return s.predictNav(nil, 0)
}

func (s *Session) predictNav(jump *int, delta int) map[string]any {
	v := s.q.View(0)
	if v.Current == nil || v.Total == 0 {
		return map[string]any{"kind": "nav", "empty": true}
	}
	idx := v.Index
	if jump != nil {
		idx = queue.Wrap(*jump, v.Total)
	} else {
		if delta == 0 {
			idx = v.Index
		} else if s.q.Shuffle() {
			// 随机的落点无法预测，只告诉前端“还要跳 N 次”。
			return map[string]any{"kind": "nav", "shuffle": true, "delta": delta}
		} else if s.q.Loop() == queue.LoopNone {
			idx = v.Index + delta
			if idx < 0 || idx >= v.Total {
				return map[string]any{"kind": "nav", "stopped": true}
			}
		} else {
			idx = queue.Wrap(v.Index+delta, v.Total)
		}
	}
	snap := s.q.Snapshot()
	if idx < 0 || idx >= len(snap) {
		return map[string]any{"kind": "nav", "stopped": true}
	}
	t := snap[idx]
	return map[string]any{
		"kind":           "nav",
		"index":          idx,
		"song_id":        t.ID,
		"name":           t.Name,
		"artists":        t.Artists,
		"album":          t.Album,
		"cover":          t.Cover,
		"duration_ms":    t.Duration,
		"trial_start_ms": t.TrialStartMs,
		"trial_end_ms":   t.TrialEndMs,
	}
}

func (s *Session) predictLive(key string, delta int) map[string]any {
	if s.app.liveSvc == nil {
		return map[string]any{"kind": "live"}
	}
	pl := s.app.liveSvc.Snapshot()
	if pl == nil {
		return map[string]any{"kind": "live"}
	}
	if key == "" {
		// 只换台：从当前频道所在分组推算。
		s.liveMu.Lock()
		if s.live != nil {
			key = s.live.ch.Key
		}
		s.liveMu.Unlock()
	}
	ch, ok := pl.Channel(key)
	if !ok {
		return map[string]any{"kind": "live"}
	}
	if delta != 0 {
		for _, g := range pl.Groups {
			for i, c := range g.Channels {
				if c.Key != ch.Key {
					continue
				}
				n := len(g.Channels)
				ch = g.Channels[((i+delta)%n+n)%n]
				break
			}
		}
	}
	return map[string]any{
		"kind":  "live",
		"key":   ch.Key,
		"name":  ch.Name,
		"group": ch.Group,
		"logo":  ch.Logo(),
	}
}

// writeIntent 把意图结果写回 HTTP。被合并/覆盖的意图也是成功（200），
// 只是 status 不同；真正的执行失败才 502。
func (a *App) writeIntent(w http.ResponseWriter, res intentResult) {
	if res.err != nil {
		writeErr(w, 502, res.err)
		return
	}
	out := map[string]any{"ok": true, "status": res.status, "seq": res.seq}
	if res.predicted != nil {
		out["predicted"] = res.predicted
	}
	if res.queue != nil {
		out["queue"] = res.queue
	}
	writeJSON(w, 200, out)
}
