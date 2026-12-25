package app

import (
	"context"
	"sync"
	"time"
)

// 高频「设到某个值」类命令的时间维度合并（音量 / 进度跳转）。
//
// 旧实现只有两维：同值去重与并发串行。HA 滑块拖动发的是**一串不同的值**，
// 同值去重一个都拦不住；串行只是把它们排队逐个下发。这里补第三维：一批请求
// 只把最后的目标交给 apply 执行一次。
//
// 规则与 intentQueue 一致：
//   - 静默 quiet 后执行（拖动停顿即收敛到最新值）；
//   - 持续拖动时最长攒 maxDelay，之后强制取当前最新值执行，避免永远不落地；
//   - 同一时刻只有一批在执行，前一批完成后才取下一批，保证值不会乱序；
//   - 被新目标覆盖的调用方不会提前返回：整批等最终值执行完一起拿到结果，
//     这样最后一个请求仍能如实返回设备错误（HTTP 502）。

type coalesceResult[T any] struct {
	target T
	err    error
}

type coalesceBatch[T any] struct {
	target  T
	firstAt time.Time
	lastAt  time.Time
	waiters []chan coalesceResult[T]
}

type coalescer[T any] struct {
	mu       sync.Mutex
	quiet    time.Duration
	maxDelay time.Duration
	timeout  time.Duration
	apply    func(ctx context.Context, target T) error

	pending     *coalesceBatch[T]
	applying    *T
	applyingEnd chan struct{}
	running     bool
}

func (c *coalescer[T]) init(quiet, maxDelay, timeout time.Duration, apply func(context.Context, T) error) {
	c.quiet = quiet
	c.maxDelay = maxDelay
	c.timeout = timeout
	c.apply = apply
}

// submit 并入当前待执行的批次并等待结果。ctx 只约束调用方等待，
// 不取消已入队的目标（用户松手后的最终值必须落地）。
func (c *coalescer[T]) submit(ctx context.Context, target T) coalesceResult[T] {
	ch := make(chan coalesceResult[T], 1)
	c.mu.Lock()
	now := time.Now()
	if c.pending == nil {
		c.pending = &coalesceBatch[T]{target: target, firstAt: now, lastAt: now}
	} else {
		c.pending.target = target
		c.pending.lastAt = now
	}
	c.pending.waiters = append(c.pending.waiters, ch)
	if !c.running {
		c.running = true
		go c.loop()
	}
	c.mu.Unlock()

	select {
	case r := <-ch:
		return r
	case <-ctx.Done():
		return coalesceResult[T]{target: target, err: ctx.Err()}
	}
}

// latest 返回尚未被设备确认的目标（待执行或正在执行），用于把增量请求
// （如音量 delta）接在最新目标上，而不是接在已落地的旧值上。
func (c *coalescer[T]) latest() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != nil {
		return c.pending.target, true
	}
	if c.applying != nil {
		return *c.applying, true
	}
	var zero T
	return zero, false
}

// cancelAndWait 丢弃尚未执行的目标并等待正在执行的一批结束。
// 静音切换前调用：否则一条还没落地的音量目标会在静音之后把声音又改回去。
func (c *coalescer[T]) cancelAndWait() {
	c.mu.Lock()
	p := c.pending
	c.pending = nil
	wait := c.applyingEnd
	c.mu.Unlock()

	if p != nil {
		res := coalesceResult[T]{target: p.target}
		for _, w := range p.waiters {
			w <- res
		}
	}
	if wait != nil {
		<-wait
	}
}

func (c *coalescer[T]) loop() {
	for {
		c.mu.Lock()
		p := c.pending
		if p == nil {
			c.running = false
			c.mu.Unlock()
			return
		}
		now := time.Now()
		wait := c.quiet - now.Sub(p.lastAt)
		if remain := c.maxDelay - now.Sub(p.firstAt); wait > remain {
			wait = remain
		}
		if wait > 0 {
			c.mu.Unlock()
			time.Sleep(wait)
			continue
		}
		c.pending = nil
		target := p.target
		done := make(chan struct{})
		c.applying = &target
		c.applyingEnd = done
		c.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
		err := c.apply(ctx, target)
		cancel()

		c.mu.Lock()
		c.applying = nil
		c.applyingEnd = nil
		close(done)
		c.mu.Unlock()

		res := coalesceResult[T]{target: target, err: err}
		for _, w := range p.waiters {
			w <- res
		}
	}
}
