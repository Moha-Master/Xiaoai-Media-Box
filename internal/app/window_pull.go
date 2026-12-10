package app

import (
	"context"
	"log"
	"math/rand"
	"net/http"
	"strconv"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// 设备主动拉取（GET /api/device/window）的服务端记账与端点。
//
// 设计要点（与 §3 最初那版 cursor 设计不同，见交接报告）：
//   - 没有 cursor：服务端记「最近给出去的那一批 id 的有序序列」s.winIDs（hotMu 护住），
//     设备把上次拿到的最后一个 audio_id 作为 after 带回来；同一个 after 重复请求
//     天然命中同一段，不需要游标也不会多送。
//   - winIDs 既是“已给出集合”，也是随机模式抽中顺序的落点，还是队列重建后的
//     失效判据（旧 id 不在新 winIDs 里 → unknown_after）。
//   - 服务端整窗下发统一收口在 pushWindow，增量 APPEND/INSERT_FRONT 收口在
//     recordEnqueuedWindowIDs；写漏一处，拉取就会以为“没给过”。
const (
	// windowIDHardCap 是 winIDs 的长度下限（再乘 n）。按 id 定位，从头部裁是安全的，
	// 也对齐壳未来为 QT_MAX 200 做的头部淘汰。
	windowIDHardCap = 200
	// 单次响应最多给这么多首：ubus 单消息 65536 字节，141 首的 payload 已经 50KB。
	deviceWindowMaxItems = 100

	reasonEmpty        = "empty"
	reasonUnknownAfter = "unknown_after"
	reasonQueueEnd     = "queue_end"
	// busy 只用于心动：调度器正在取歌 / 退避期 / 上游暂时失败。它不是“没有下一批”，
	// 壳必须下次换歌再拉，不能停（否则又是一次静默“心动自杀”）。
	reasonBusy = "busy"

	// hotPullFetchTimeout 是 HTTP 请求内同步补候选的预算：壳在等回复，
	// 不能用调度器那个 90 秒的 hotFetchTimeout。
	hotPullFetchTimeout = 5 * time.Second
)

// windowIDCap 返回 winIDs 的上界：max(200, 4n)。
func windowIDCap(n int) int {
	if n < 1 {
		n = 1
	}
	cap := 4 * n
	if cap < windowIDHardCap {
		cap = windowIDHardCap
	}
	return cap
}

// trimWindowIDs 从头部裁到上界；返回的切片不与入参共用底层数组。
func trimWindowIDs(ids []int64, cap int) []int64 {
	if len(ids) <= cap {
		return append([]int64(nil), ids...)
	}
	return append([]int64(nil), ids[len(ids)-cap:]...)
}

// indexOfWindowID 从尾部反向找：winIDs 是“按给出顺序追加的日志”，
// 列表循环绕回后同一个 song id 必然出现多次，设备带的 after 是**最近一次**
// 给出的那一项。按首次出现定位会回放上一轮旧批次，winIDs 就再也不增长。
func indexOfWindowID(ids []int64, id int64) int {
	for i := len(ids) - 1; i >= 0; i-- {
		if ids[i] == id {
			return i
		}
	}
	return -1
}

func windowIDSet(ids []int64) map[int64]bool {
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id != 0 {
			out[id] = true
		}
	}
	return out
}

// recordEnqueuedWindowIDs 记下增量下发（APPEND / INSERT_FRONT）的曲目。
// 这两条路不经过 pushWindow，但不记的话设备拿新队尾来拉只会得到 unknown_after。
func (s *Session) recordEnqueuedWindowIDs(ids []int64, next bool) {
	if len(ids) == 0 {
		return
	}
	curID := int64(0)
	if cur, _, ok := s.q.Current(); ok {
		curID = cur.ID
	}
	s.hotMu.Lock()
	defer s.hotMu.Unlock()
	cap := windowIDCap(len(ids))
	if !next {
		s.winIDs = trimWindowIDs(append(append([]int64(nil), s.winIDs...), ids...), cap)
		return
	}
	at := len(s.winIDs)
	if curID != 0 {
		if p := indexOfWindowID(s.winIDs, curID); p >= 0 {
			at = p + 1 // INSERT_FRONT 插在当前曲之后
		}
	}
	out := make([]int64, 0, len(s.winIDs)+len(ids))
	out = append(out, s.winIDs[:at]...)
	out = append(out, ids...)
	out = append(out, s.winIDs[at:]...)
	s.winIDs = trimWindowIDs(out, cap)
}

// windowPullItem 是壳侧 APPEND 直接消费的形状。
// cp_id 保留字段：我们自己的队列没有 MiNA 的 cp id（payload 里固定写 wangyiyun），
// 壳侧不要用这个字段做身份，一律按 audio_id + url。
type windowPullItem struct {
	AudioID    string `json:"audio_id"`
	URL        string `json:"url"`
	DurationMs int    `json:"duration_ms"`
	OffsetMs   int    `json:"offset_ms"`
	CpID       string `json:"cp_id"`
	Name       string `json:"name"`
	Artist     string `json:"artist"`
}

// hDeviceWindow 返回 after 之后的下一批曲目。走 a.gate 的 Bearer/cookie 门禁，
// 不接受 /api/device/state 那条 ?token= 老固件兼容路径。
func (a *App) hDeviceWindow(w http.ResponseWriter, r *http.Request) {
	s, err := a.pickSession(r, "")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after <= 0 {
		writeJSON(w, 200, windowResult{OK: true, Speaker: s.speaker.ID, Items: []windowPullItem{},
			Reason: reasonUnknownAfter})
		return
	}
	items, hasMore, reason := s.pullWindow(r.Context(), after, windowRequestN(r.URL.Query().Get("n"), a.cfg.Window))
	writeJSON(w, 200, windowResult{OK: true, Speaker: s.speaker.ID, Items: items, HasMore: hasMore, Reason: reason})
}

type windowResult struct {
	OK      bool             `json:"ok"`
	Speaker string           `json:"speaker"`
	Items   []windowPullItem `json:"items"`
	HasMore bool             `json:"has_more"`
	Reason  string           `json:"reason"`
}

// windowRequestN 缺省跟随 cfg.Window，并夹在 [1, deviceWindowMaxItems]。
func windowRequestN(raw string, cfgWindow int) int {
	n := cfgWindow
	if raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			n = v
		}
	}
	if n < 1 {
		n = 1
	}
	if n > deviceWindowMaxItems {
		n = deviceWindowMaxItems
	}
	return n
}

// pullWindow 是端点主体。快照在 hotMu 内取，resolveMany / 心动推荐等网络调用
// 一律在锁外做；pullMu 保证同一台音箱不会并发算出两批。
func (s *Session) pullWindow(ctx context.Context, after int64, n int) ([]windowPullItem, bool, string) {
	s.pullMu.Lock()
	defer s.pullMu.Unlock()

	tracks := s.q.Snapshot()
	if len(tracks) == 0 {
		return emptyWindow(reasonEmpty)
	}
	s.hotMu.Lock()
	ids := append([]int64(nil), s.winIDs...)
	s.hotMu.Unlock()

	pos := indexOfWindowID(ids, after)
	if pos < 0 {
		return emptyWindow(reasonUnknownAfter)
	}

	// 命中已给出的一段：直接回放剩余部分（最多 n 首）。不发指令、不改任何状态，
	// 所以重试同一个 after 一定得到同一批。
	if pos < len(ids)-1 {
		tail := ids[pos+1:]
		if len(tail) > n {
			tail = tail[:n]
		}
		picked := tracksByWindowIDs(tracks, tail)
		if len(picked) == 0 {
			return emptyWindow(reasonQueueEnd)
		}
		lastIdx, ok := s.anchorIndex(tracks, picked[len(picked)-1].ID)
		more := len(ids)-1-(pos+len(tail)) > 0 || (ok && s.windowHasMore(tracks, lastIdx, s.hotmodeOn()))
		return s.windowItems(picked), more, ""
	}

	// after 是已给出的最后一项：现算下一批。
	hotOn := s.hotmodeOn()
	if hotOn {
		// 候选只能服务端生成；这一步有网络调用，绝不能持 hotMu。
		s.ensureHotmodeCandidates(ctx)
		tracks = s.q.Snapshot()
	}
	anchor, ok := s.anchorIndex(tracks, after)
	if !ok {
		return emptyWindow(reasonUnknownAfter)
	}
	nextIDs, tailIdx := s.planWindowBatch(tracks, anchor, ids, n, hotOn)
	if len(nextIDs) == 0 {
		// 心动“暂时给不出”≠“真的没有”：一次并发取歌 / 退避 / 上游抖动
		// 不能让壳把心动当成播完停掉（AGENTS「没有新歌不计 fail，不许静默消失」）。
		if hotOn && !(s.q.Loop() == queue.LoopNone && anchor == len(tracks)-1) {
			return busyWindow()
		}
		return emptyWindow(reasonQueueEnd)
	}
	s.commitWindowPull(nextIDs, tailIdx)
	picked := tracksByWindowIDs(tracks, nextIDs)
	return s.windowItems(picked), s.windowHasMore(tracks, tailIdx, hotOn), ""
}

// anchorIndex 找 after 在权威队列里的位置。
// pushedTo 是上次下发/拉取记下的那一项的**下标**，对得上就直接用它——这是最精确的锚点。
// 对不上（队列编辑后下标漂移）时退回按 id 找，但必须取**最后一个**匹配：
// 列表循环绕回后同一 id 会出现多次，首次匹配是上一轮的位置，会让 planWindowBatch
// 从旧位置起算，把已经给的批次再算一遍。最后一个匹配对应最近一次给出的那一项，
// 与 winIDs 的“尾部定位”语义一致。
func (s *Session) anchorIndex(tracks []netease.Track, after int64) (int, bool) {
	s.hotMu.Lock()
	pushedTo := s.pushedTo
	s.hotMu.Unlock()
	if pushedTo >= 0 && pushedTo < len(tracks) && tracks[pushedTo].ID == after {
		return pushedTo, true
	}
	for i := len(tracks) - 1; i >= 0; i-- {
		if tracks[i].ID == after {
			return i, true
		}
	}
	return 0, false
}

func (s *Session) hotmodeOn() bool {
	on, _, _, _ := s.HotmodeState()
	return on
}

func (s *Session) windowHasMore(tracks []netease.Track, tailIdx int, hotOn bool) bool {
	if len(tracks) == 0 {
		return false
	}
	if hotOn || s.q.Loop() == queue.LoopList {
		return true // 列表循环/心动总能从队尾绕回来再给
	}
	return tailIdx >= 0 && tailIdx < len(tracks)-1
}

// planWindowBatch 按播放模式决定下一批的 id 顺序（顺序即设备 APPEND 的顺序）。
func (s *Session) planWindowBatch(tracks []netease.Track, anchor int, given []int64, n int, hotOn bool) ([]int64, int) {
	total := len(tracks)
	lastIdx := anchor
	switch {
	case hotOn:
		// 心动候选只从队列里“新长出来”的部分取，跳过已给过的 id。
		// 不绕回：绕回就成了列表循环，会把续杯退化掉。
		taken := windowIDSet(given)
		out := make([]int64, 0, n)
		for step := 1; step <= total && len(out) < n; step++ {
			i := anchor + step
			if i >= total {
				break
			}
			if taken[tracks[i].ID] {
				continue
			}
			out = append(out, tracks[i].ID)
			lastIdx = i
		}
		return out, lastIdx

	case s.q.Shuffle():
		// 排除已给出的 + 最近已播（与 recentSeenIDs 回看窗口同口径，
		// 但不能像它那样把未播部分也排除掉——那正是我们要抽的池子）。
		excluded := windowIDSet(given)
		idx := s.q.Index()
		from := idx - s.hotKeepRecent()
		if from < 0 {
			from = 0
		}
		for i := from; i < idx && i < total; i++ {
			excluded[tracks[i].ID] = true
		}
		pool := make([]int, 0, total)
		chosen := map[int64]bool{}
		out := make([]int64, 0, n)
		for i, t := range tracks {
			if t.ID != 0 && !excluded[t.ID] {
				pool = append(pool, i)
			}
		}
		rand.Shuffle(len(pool), func(a, b int) { pool[a], pool[b] = pool[b], pool[a] })
		if len(pool) > n {
			pool = pool[:n]
		}
		for _, i := range pool {
			out = append(out, tracks[i].ID)
			chosen[tracks[i].ID] = true
			lastIdx = i
		}
		// 池子不够就允许重复入 winIDs（与心动 replay 同规则），
		// 但同一批里不重复吐同一首。
		if len(out) < n {
			rest := make([]int, 0, total)
			for i, t := range tracks {
				if t.ID != 0 && !chosen[t.ID] {
					rest = append(rest, i)
				}
			}
			rand.Shuffle(len(rest), func(a, b int) { rest[a], rest[b] = rest[b], rest[a] })
			for i := 0; i < len(rest) && len(out) < n; i++ {
				out = append(out, tracks[rest[i]].ID)
				chosen[tracks[rest[i]].ID] = true
				lastIdx = rest[i]
			}
		}
		return out, lastIdx

	case s.q.Loop() == queue.LoopNone, s.q.Loop() == queue.LoopSingle:
		// 不循环/单曲：到队尾就没有了，壳照 queue_end 停。
		out := make([]int64, 0, n)
		for i := anchor + 1; i < total && len(out) < n; i++ {
			out = append(out, tracks[i].ID)
			lastIdx = i
		}
		return out, lastIdx

	default:
		// 列表循环：从 after 的下一首继续，到队尾绕回队首。
		out := make([]int64, 0, n)
		for step := 1; step <= total && len(out) < n; step++ {
			i := queue.Wrap(anchor+step, total)
			out = append(out, tracks[i].ID)
			lastIdx = i
		}
		return out, lastIdx
	}
}

// commitWindowPull 把拉取算作窗口尾部前移：winIDs 追加、pushedTo 跟着走，
// persistSig 已包含 pushedTo 与 winIDs 长度，下一拍就会落盘。
func (s *Session) commitWindowPull(nextIDs []int64, tailIdx int) {
	s.hotMu.Lock()
	defer s.hotMu.Unlock()
	s.winIDs = trimWindowIDs(append(append([]int64(nil), s.winIDs...), nextIDs...), windowIDCap(len(nextIDs)))
	s.pushedTo = tailIdx
	if len(nextIDs) > 0 {
		log.Printf("[%s] 📦 窗口拉取：追加 %d 首，已给出 %d 首，窗口尾 [%d]",
			s.speaker.Name, len(nextIDs), len(s.winIDs), tailIdx+1)
	}
}

// tracksByWindowIDs 按给定顺序还原曲目；队列里被删掉的 id 直接跳过。
func tracksByWindowIDs(tracks []netease.Track, ids []int64) []netease.Track {
	byID := make(map[int64]netease.Track, len(tracks))
	for _, t := range tracks {
		if t.ID != 0 {
			if _, exists := byID[t.ID]; !exists {
				byID[t.ID] = t
			}
		}
	}
	out := make([]netease.Track, 0, len(ids))
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			out = append(out, t)
		}
	}
	return out
}

// windowItems 用与推窗相同的 makeWindowTracks 转形状：duration_ms 是设备拿到的
// 片段文件长度（ClipMs），url 是 /s/<songID> 稳定 locator，不是网易云直链。
func (s *Session) windowItems(tracks []netease.Track) []windowPullItem {
	win := s.makeWindowTracks(tracks)
	out := make([]windowPullItem, 0, len(win))
	for i, it := range win {
		t := tracks[i]
		out = append(out, windowPullItem{
			AudioID:    strconv.FormatInt(it.SongID, 10),
			URL:        it.URL,
			DurationMs: it.Duration,
			OffsetMs:   0,
			CpID:       "", // 保留字段：自己的队列没有 MiNA cp id
			Name:       t.Name,
			Artist:     t.Artists,
		})
	}
	return out
}

func emptyWindow(reason string) ([]windowPullItem, bool, string) {
	return []windowPullItem{}, false, reason
}

// busyWindow：items 为空但 has_more=true，壳下次换歌再拉，不要停。
func busyWindow() ([]windowPullItem, bool, string) {
	return []windowPullItem{}, true, reasonBusy
}
