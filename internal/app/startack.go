package app

// 起播确认（start-ack）：治「服务端以为在播、音箱其实没响」。
//
// 为什么要它：调度器认的播放态来自队列，而队列的 playing 是**下发即置位**的乐观值
// ——player.Play/PlayWindow 返回 nil 只代表指令发出去了，不代表设备真的在放。
// 设备唯一的"认领"证据是回报里对得上的 audio_id/track_id。以前两边从不对账：
//
//   - 2026-12-02 早上 bedroom 被旧版静默降级成 noop：下发永远"成功"，设备每 30s
//     报一帧 status=0 / audio_id 空，syncWithDevice 把「设备空闲」翻译成
//     「这首播完了」→ 切下一首 → 又立刻 MarkPlaying。UI 一路显示在播，
//     网易云被刷了 75 条「播了 29 秒」的假记录。
//   - cloud 通道撞上版权/VIP 取不到直链是同一形状（实测）：设备起播失败、界面仍在播、
//     服务端每 10 秒无限重推。
//
// 现在每次下发登记一个待确认项（曲目 id + 截止时刻）。**判据是「audio_id 对得上
// 且 有进度」**（position>0 或 duration>0）：2026-12-02 实测版权/VIP 取不到直链时，
// 设备照样把这首歌写进 audio_id 并报 status=1，而 position/duration 恒为 0——
// 只认 audio_id 会被这种"设备自己以为在播"骗过去，进度才是真出声的证据。
//   - 窗口内确认 → 一切照旧；
//   - 超时未确认 → 先补发一次；补发还不认 → 判**起播失败**：队列停在这首歌
//     （不推进、不切歌）、这一笔不计播放时长、对外给出 play_error。
//   - 之后任何一帧带进度的真值认领了这首歌，失败标记自动解除。
//
// 只在拿得到设备真相的通道上判（有探针，或 status_mode=push）。
// `status_mode: none` 那种纯本地推算没有对账依据，不设这个检查。

import (
	"context"
	"log"
	"time"
)

// startAckTries 是判失败之前的下发次数：首推 + 一次补发。
const startAckTries = 2

type pendingStart struct {
	songID int64
	label  string
	sentAt time.Time
	due    time.Time
	tries  int // 已下发次数
}

type startFault struct {
	songID int64
	label  string
	at     time.Time
}

// hasDeviceTruth 报告这台音箱有没有"问得到设备真相"的通道。
func (s *Session) hasDeviceTruth() bool { return s.probe != nil || s.pushMode() }

// startAckWindow 是等设备认领这首歌的时限。
//
// 它是**采样节奏**的函数而不是常数：推送模式最快要等 daemon 下一拍采样（默认 5s），
// 拉取模式最快是 burst 间隔（默认 5s）。取「3 拍 + 8 秒」，既能在设备压根没动时
// 十几秒内发现问题，也容得下云端 2~5 秒的起播延迟与整窗下发后的首拍。
func (s *Session) startAckWindow() time.Duration {
	interval := 5 * time.Second
	switch {
	case s.pushMode():
		if d := s.pushTiming().sample; d > 0 {
			interval = d
		}
	case s.probe != nil && s.pol.burst > 0:
		interval = s.pol.burst
	}
	if w := 3*interval + 8*time.Second; w > 12*time.Second {
		return w
	}
	return 12 * time.Second
}

// expectStart 登记「刚把这首歌推下去了，等设备认领」。
//
// 同一首重复登记（补发）顺延窗口并累加次数，换歌则重新计数——所以补发路径
// 直接复用 startCurrent，不用额外传状态。
func (s *Session) expectStart(id int64, label string) {
	if id == 0 || !s.hasDeviceTruth() {
		return
	}
	now := time.Now()
	window := s.startAckWindow()
	s.ackMu.Lock()
	if p := s.pendStart; p != nil && p.songID == id {
		p.tries++
		p.sentAt = now
		p.due = now.Add(window)
	} else {
		s.pendStart = &pendingStart{songID: id, label: label, sentAt: now, due: now.Add(window), tries: 1}
	}
	// 重新下发就重新给机会：上一次的失败标记不再挂着
	s.startFault = nil
	s.ackMu.Unlock()
}

// confirmStart 在设备真值认领了某首歌时调用（我们推的、或设备自己接的下一首）。
// 清掉待确认；如果之前判过失败，同时解除失败标记。
func (s *Session) confirmStart(songID int64, label string) {
	s.ackMu.Lock()
	if s.pendStart == nil && s.startFault == nil {
		s.ackMu.Unlock()
		return
	}
	failed := s.startFault != nil && s.startFault.songID == songID
	s.pendStart = nil
	if s.startFault != nil && s.startFault.songID == songID {
		s.startFault = nil
	}
	s.ackMu.Unlock()
	if failed {
		log.Printf("[%s] ✅ 设备已接上这首歌，起播失败标记解除：%s", s.speaker.Name, label)
	}
}

// clearStartWait 用于「不再期待设备起播」的时刻：暂停、停止、让位给外部内容。
// 失败标记一并清掉——那之后是用户主动操作，旧结论已经作废。
func (s *Session) clearStartWait() {
	s.ackMu.Lock()
	s.pendStart = nil
	s.startFault = nil
	s.ackMu.Unlock()
}

// awaitingStart 报告当前曲是否还没被设备认领。为 true 期间不累计播放时长。
func (s *Session) awaitingStart() bool {
	s.ackMu.Lock()
	defer s.ackMu.Unlock()
	return s.pendStart != nil
}

// startFaultInfo 给 /api/state 与 SSE 用（没有失败时第二返回值为 false）。
//
// 顺带自愈：队列已经换歌 / 被清空之后，这条失败结论描述的是"过去那一首"，
// 继续挂着会让 UI 一直红着。判据只跟当前曲绑定，不是当前曲就地清除。
func (s *Session) startFaultInfo() (map[string]any, bool) {
	s.ackMu.Lock()
	if s.startFault == nil {
		s.ackMu.Unlock()
		return nil, false
	}
	f := *s.startFault
	cur, _, ok := s.q.Current()
	if !ok || cur.ID != f.songID {
		s.startFault = nil
		s.ackMu.Unlock()
		return nil, false
	}
	s.ackMu.Unlock()
	return map[string]any{
		"song_id": f.songID,
		"label":   f.label,
		"at":      f.at.Unix(),
		"reason":  "设备没有真的播这首歌：回报里既没有对得上的 audio_id，位置也毫无前进",
	}, true
}

// checkStartAck 由调度器每拍调用。锁的粒度和 syncWithDevice 的约定一致：
// 判定在锁内、下发在锁外（startCurrent 会回到 expectStart 再拿一次锁）。
func (s *Session) checkStartAck(ctx context.Context) {
	s.ackMu.Lock()
	if s.pendStart == nil || time.Now().Before(s.pendStart.due) {
		s.ackMu.Unlock()
		return
	}
	p := *s.pendStart
	if p.tries < startAckTries {
		s.pendStart.due = time.Now().Add(s.startAckWindow())
		s.ackMu.Unlock()
		// 能力闸门：这条通道从来没报过进度（原厂机 + 云端 player_get_play_status
		// 常见如此），"看不见进度"不等于"没在播"，没有判据就不要下结论。
		if !s.devProgressSeen.Load() {
			if !s.ackSkipped.Swap(true) {
				log.Printf("[%s] ℹ️ 状态回读里没有进度信息，起播确认对本机不适用（跳过对账，只提示一次）",
					s.speaker.Name)
			}
			s.ackMu.Lock()
			s.pendStart = nil
			s.ackMu.Unlock()
			return
		}
		log.Printf("[%s] ⚠️ 设备在 %v 内没真的播 %s（audio_id 对不上或位置不动）→ 补发一次",
			s.speaker.Name, s.startAckWindow(), p.label)
		if err := s.startCurrent(ctx); err != nil {
			log.Printf("[%s] 补发起播失败：%v", s.speaker.Name, err)
		}
		return
	}
	s.pendStart = nil
	s.startFault = &startFault{songID: p.songID, label: p.label, at: time.Now()}
	s.ackMu.Unlock()

	// 停在原地：不推进队列、不切下一首。队列内容一个字都不改，用户点播放就重来。
	// 位置归零：这首歌从头到尾没响过，留着本地插值出来的 20 秒只会让人以为"播过"。
	s.q.SyncPosition(0, false)
	s.tracker.discard()
	log.Printf("[%s] ❌ 起播失败：%s 已下发 %d 次，设备始终没有真的播它（既没报出对应 audio_id，位置也一动不动）；"+
		"队列停在原地，不再自动切歌。检查设备是否在线、这首歌是否有版权/VIP；想继续就再点播放",
		s.speaker.Name, p.label, startAckTries)
}
