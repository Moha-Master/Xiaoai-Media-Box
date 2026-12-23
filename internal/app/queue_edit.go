package app

import (
	"context"
	"errors"
	"log"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// errQueueEmpty 给 resumePending 用（与其它地方的文案一致）。
var errQueueEmpty = errors.New("队列为空")

// windowEditLeadMs 是推送模式「曲尾换窗」的提前量。
// 调度器 500ms 一拍，所以在 800ms 处触发，实际落点大约还剩 300–800ms；
// 最多把当前曲尾巴切掉不到一秒，换来的是下一首准时不重播当前曲。
const windowEditLeadMs = 800

// 队列编辑（删除 / 重排 / 入队）之后的“设备侧跟随”。
//
// 设备只认我们推过去的那一窗，而且没有“不打断当前曲地改列表”的接口
// （AIVS 的 APPEND 实测也会跳到新追加的第一首）。所以编辑一律**不立即推窗**：
//
//   - 正在播（整窗模式）：只改权威队列并标脏。
//     推送模式在曲尾前换窗——新窗从“下一首”开始，当前曲不会被重播；
//     轮询模式等设备自己换歌后再推（回读太慢，不冒险截当前曲尾巴）。
//   - 暂停 / 停止：不出声，记下位置，等 resume 时重推 + seek。
//   - 删掉当前曲 / 清空队列：当前曲已经不存在，只能立即重推或停设备。
//
// “添加到下一首播放”“拖动排序”因此不再打断正在播的歌，最迟在切歌点生效。
// 进度恢复依赖 seekVerified：设备刚收完新窗口会静默忽略 set_positon，
// 直接调用 Seek 已经自带回读重试，这里不用再兜一层。

// setPendingEdit 记录“恢复播放时需要重推窗口”，并保留当前进度。
func (s *Session) setPendingEdit(pos int) {
	s.qEditMu.Lock()
	defer s.qEditMu.Unlock()
	s.pendEdit = true
	s.pendPos = pos
}

// pendingEdit 读取待同步标记（不清除，由真正推完窗口后 clear）。
func (s *Session) pendingEdit() (bool, int) {
	s.qEditMu.Lock()
	defer s.qEditMu.Unlock()
	return s.pendEdit, s.pendPos
}

func (s *Session) clearPendingEdit() {
	s.qEditMu.Lock()
	defer s.qEditMu.Unlock()
	s.pendEdit = false
	s.pendPos = 0
}

// markWindowDirty 记录“设备手里那窗已经和权威队列不一致”。
// 单曲循环的窗口只有当前一首，队列编辑不影响设备，留到切模式时再说。
func (s *Session) markWindowDirty() {
	if !s.windowMode || s.q.Loop() == queue.LoopSingle {
		return
	}
	s.winMu.Lock()
	defer s.winMu.Unlock()
	s.winDirty = true
}

// windowDirtyState 读取脏标记。
func (s *Session) windowDirtyState() bool {
	s.winMu.Lock()
	defer s.winMu.Unlock()
	return s.winDirty
}

func (s *Session) clearWindowDirty() {
	s.winMu.Lock()
	defer s.winMu.Unlock()
	s.winDirty = false
}

// applyQueueEdit 在队列已经被改动之后调用。
//
// curBefore 是编辑前的当前曲 id（用来判断当前曲本身有没有被删/被换掉），
// posBefore 是编辑前估算的播放位置，wasPlaying 是编辑前的播放态，
// affectsWindow 表示这次编辑动到了“当前曲之后、设备窗口内”的顺序。
func (s *Session) applyQueueEdit(ctx context.Context, curBefore int64, posBefore int, wasPlaying, affectsWindow bool) error {
	if s.q.Len() == 0 {
		s.clearPendingEdit()
		s.clearWindowDirty()
		if wasPlaying && s.player != nil {
			if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
				return err
			}
		}
		s.q.MarkPaused()
		s.probeSoon("队列已清空")
		return nil
	}

	nowPlaying := s.q.View(0).Playing
	cur, _, _ := s.q.Current()
	currentChanged := cur.ID != curBefore

	if !wasPlaying {
		// 暂停中：不出声，等 resume 时统一处理
		s.setPendingEdit(posBefore)
		return nil
	}
	if !nowPlaying {
		// 删掉的正是最后一首正在播的歌：后面没内容了，停设备
		s.clearPendingEdit()
		s.clearWindowDirty()
		if s.player != nil {
			if err := s.dev(func() error { return s.player.Stop(ctx) }); err != nil {
				return err
			}
		}
		s.q.MarkPaused()
		s.probeSoon("删除当前曲")
		return nil
	}

	if s.windowMode {
		if currentChanged {
			// 当前曲被删/被换掉：没法继续放着它，只能立即换窗。
			wp, ok := s.player.(player.WindowPlayer)
			if !ok {
				return nil
			}
			// pushWindow 从当前曲 0 秒开始播
			s.q.SyncPosition(0, true)
			return s.pushWindow(ctx, wp)
		}
		if affectsWindow {
			// 只影响后续曲目：标脏，等曲尾/设备换歌时一次性重推。
			s.markWindowDirty()
		}
		return nil
	}

	// 单曲模式：设备手里是一条 /s/<id> 直链，只有当前曲被换掉时才需要重新下发。
	if currentChanged {
		return s.startCurrent(ctx)
	}
	return nil
}

// windowEditTick 由 500ms 调度器调用：推送模式下，脏窗口在当前曲临近播完时换窗。
//
// 轮询模式不在这里处理——它等 syncWithDevice 看到设备换歌后再推：云端回读
// 可能慢到几十秒，按本地估算截尾巴的风险比“晚一首生效”更不可接受。
func (s *Session) windowEditTick(ctx context.Context) {
	if !s.windowMode || !s.pushMode() || s.isLive() || s.unreachable.Load() {
		return
	}
	if !s.windowDirtyState() {
		return
	}
	v := s.q.View(0)
	if !v.Playing || v.Current == nil || v.DurationMs <= 0 || s.awaitingStart() {
		return
	}
	end := v.Current.PlayableEndMs()
	if end <= 0 || v.PositionMs < end-windowEditLeadMs {
		return
	}
	if err := s.applyDirtyWindow(ctx, v.Current.ID); err != nil {
		log.Printf("[%s] 曲尾换窗失败（下个时机重试）：%v", s.speaker.Name, err)
	}
}

// deviceOnQueueNext 报告设备刚换到的曲目是不是权威队列里的“下一首”。
// 是的话说明这一窗的当前顺序还没坏（例如只是把更后面的歌挪了位置），
// 可以不打断它，等下一次换歌再重建窗口。
func (s *Session) deviceOnQueueNext(fromID, devID int64) bool {
	if s.q.Shuffle() || s.q.Loop() == queue.LoopSingle {
		return false // 下一首不可预测/不存在，交给重推
	}
	idx := s.q.Index()
	if _, i, ok := s.q.FindByID(fromID); ok {
		idx = i
	}
	next := idx + 1
	if s.q.Loop() == queue.LoopNone {
		if next >= s.q.Len() {
			return false
		}
	} else {
		next = queue.Wrap(next, s.q.Len())
	}
	t, ok := s.q.At(next)
	return ok && t.ID == devID
}

// applyDirtyWindow 把脏窗口换成权威队列：从 fromID 的下一首开始重推。
//
// fromID 是标脏时正在播的那首。轮询模式下设备可能已经走进了旧窗口的下一首，
// 这时不能把它认领成当前曲（会跳过新插入的“下一首”），而是回到 fromID 在
// 新队列里的位置，按顺序取下一首。
func (s *Session) applyDirtyWindow(ctx context.Context, fromID int64) error {
	if !s.windowMode {
		s.clearWindowDirty()
		return nil
	}
	if !s.windowDirtyState() {
		return nil
	}
	if s.q.Len() == 0 {
		s.clearWindowDirty()
		return nil
	}
	wp, ok := s.player.(player.WindowPlayer)
	if !ok {
		s.clearWindowDirty()
		return nil
	}
	// 不阻塞调度器：用户命令（play/next/pause…）正在执行时这拍先放过，
	// 曲尾没赶上还有 syncWithDevice 的设备换歌兜底。
	if !s.execMu.TryLock() {
		return nil
	}
	defer s.execMu.Unlock()

	v := s.q.View(0)
	posBefore := v.PositionMs
	fromIdx := s.q.Index()
	if _, idx, ok := s.q.FindByID(fromID); ok {
		fromIdx = idx
	}
	// 先把基准放回“编辑时正在播的那首”，再按队列语义取下一首。
	s.q.Jump(fromIdx)
	if _, _, ok := s.q.Move(1, true); !ok {
		s.clearWindowDirty()
		return s.stopAtEnd()
	}
	s.q.SyncPosition(0, true)
	if err := s.pushWindow(ctx, wp); err != nil {
		// 推送失败：队列指针放回去，脏标记保留，等下一个时机重试。
		s.q.Jump(fromIdx)
		s.q.SyncPosition(posBefore, true)
		return err
	}
	s.clearWindowDirty()
	cur, idx, _ := s.q.Current()
	log.Printf("[%s] 队列编辑生效：曲尾换窗，从 [%d/%d] %s 开始",
		s.speaker.Name, idx+1, s.q.Len(), cur.Label())
	return nil
}

// resumePending 处理“暂停时改过队列”或“设备引擎已空”的恢复：先重推窗口再跳回原进度。
// 返回 handled=true 表示已经自己完成了恢复，调用方不必再走普通 Resume。
func (s *Session) resumePending(ctx context.Context) (bool, error) {
	pend, pos := s.pendingEdit()
	dirty := s.windowDirtyState()
	empty := s.devEmpty.Load()
	if !pend && !dirty && !empty {
		return false, nil
	}
	if s.q.Len() == 0 {
		s.clearPendingEdit()
		s.clearWindowDirty()
		s.devEmpty.Store(false)
		return true, errQueueEmpty
	}

	if s.windowMode {
		wp, ok := s.player.(player.WindowPlayer)
		if !ok {
			s.clearPendingEdit()
			s.clearWindowDirty()
			s.devEmpty.Store(false)
			return false, nil
		}
		if !pend {
			// 播放中被标脏、随后设备自己停了：没有记过位置，就用当前权威位置。
			pos = s.q.PositionMs()
		}
		s.q.SyncPosition(0, true)
		if err := s.pushWindow(ctx, wp); err != nil {
			return true, err
		}
	} else if err := s.startCurrent(ctx); err != nil {
		return true, err
	}
	s.clearWindowDirty()
	s.devEmpty.Store(false)
	if pos > 0 {
		if err := s.Seek(ctx, pos); err != nil {
			// 位置没跳回去不算致命：窗口/曲目已经对了，探针会按设备回报纠偏
			log.Printf("[%s] 队列编辑后恢复进度失败：%v", s.speaker.Name, err)
		}
	}
	if empty {
		log.Printf("[%s] 设备引擎已空（疑似进程/整机重启），resume 改为重新下发", s.speaker.Name)
	}
	s.clearPendingEdit()
	return true, nil
}
