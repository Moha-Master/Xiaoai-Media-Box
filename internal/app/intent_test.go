package app

import (
	"context"
	"sync"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// 合并规则：净位移、jump 覆盖、play/live 作废旧意图。
func TestMergeIntentRules(t *testing.T) {
	p := &pendingIntent{}
	mergeIntent(p, &intent{kind: intentNext})
	mergeIntent(p, &intent{kind: intentNext})
	mergeIntent(p, &intent{kind: intentPrev})
	if p.delta != 1 || p.jump != nil {
		t.Fatalf("next×2 + prev 应为 delta=1，实际 delta=%d jump=%v", p.delta, p.jump)
	}

	mergeIntent(p, &intent{kind: intentJump, jump: intPtr(10)})
	if p.jump == nil || *p.jump != 10 || p.delta != 0 {
		t.Fatalf("jump 应覆盖位移：jump=%v delta=%d", p.jump, p.delta)
	}
	// jump 后的 next/prev 作用在绝对目标上
	mergeIntent(p, &intent{kind: intentNext})
	mergeIntent(p, &intent{kind: intentPrev})
	mergeIntent(p, &intent{kind: intentPrev})
	if *p.jump != 9 {
		t.Fatalf("jump(10) 后 next/prev 应得到 9，实际 %d", *p.jump)
	}

	// play 作废之前的导航与直播意图
	old := &intent{}
	p.waiters = append(p.waiters, old)
	sup := mergeIntent(p, &intent{kind: intentPlay, play: &playReq{Query: "x"}})
	if len(sup) != 1 || sup[0] != old {
		t.Fatalf("play 应作废之前的等待者：%v", sup)
	}
	if p.play == nil || p.jump != nil || p.delta != 0 {
		t.Fatalf("play 后应清空导航：%+v", p)
	}

	// 直播起播与换台
	mergeIntent(p, &intent{kind: intentLivePlay, liveKey: "k1", liveLine: intPtr(1)})
	mergeIntent(p, &intent{kind: intentLiveStep, delta: 1})
	mergeIntent(p, &intent{kind: intentLiveStep, delta: 1})
	if p.liveKey != "k1" || p.liveDelta != 2 || p.play != nil {
		t.Fatalf("直播合并不符：%+v", p)
	}
	// 另一个频道：最后一条生效，换台位移清零
	mergeIntent(p, &intent{kind: intentLivePlay, liveKey: "k2", liveLine: intPtr(0)})
	if p.liveKey != "k2" || p.liveDelta != 0 {
		t.Fatalf("新直播起播应清掉旧换台：%+v", p)
	}
}

func TestPredictNav(t *testing.T) {
	q := queue.NewQueue(queue.LoopList)
	q.Replace([]netease.Track{{ID: 1}, {ID: 2}, {ID: 3}}, "test", 0)
	s := &Session{q: q}

	pred := s.predictNav(nil, 1)
	if pred["index"] != 1 || pred["song_id"] != int64(2) {
		t.Fatalf("next 预测应为 index=1/song=2，实际 %v", pred)
	}
	pred = s.predictNav(nil, -1)
	if pred["index"] != 2 {
		t.Fatalf("prev 应绕回末尾：%v", pred)
	}
	pred = s.predictNav(intPtr(99), 0)
	if pred["index"] != 0 {
		t.Fatalf("jump 应按 Wrap：%v", pred)
	}

	q2 := queue.NewQueue(queue.LoopNone)
	q2.Replace([]netease.Track{{ID: 1}, {ID: 2}}, "test", 1)
	s2 := &Session{q: q2}
	if pred := s2.predictNav(nil, 1); pred["stopped"] != true {
		t.Fatalf("不循环越界应预测为停止：%v", pred)
	}
}

func intPtr(v int) *int { return &v }

// 一阵混合连点在一个 quiet window 内只执行一个批次，且净位移正确。
func TestIntentQueueCollapsesBurst(t *testing.T) {
	s, _ := newLiveSession(t)
	q := &intentQueue{s: s}
	var mu sync.Mutex
	var batches []*pendingIntent
	q.apply = func(p *pendingIntent) intentResult {
		mu.Lock()
		batches = append(batches, p)
		mu.Unlock()
		return intentResult{}
	}

	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.submit(context.Background(), &intent{kind: intentNext})
		}()
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.submit(context.Background(), &intent{kind: intentPrev})
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(batches) == 0 || len(batches) > 2 {
		t.Fatalf("应合并成 1（最多 2）个批次，实际 %d", len(batches))
	}
	if batches[0].delta != 10 {
		t.Fatalf("30 next + 20 prev 应合并为净位移 +10，实际 %d", batches[0].delta)
	}
}
