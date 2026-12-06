package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// editPlayer 记录设备侧收到过什么，用来断言“什么时候该重推整窗、什么时候该静音”。
type editPlayer struct {
	pushes     [][]player.WindowTrack
	plays      []int64
	resumes    int
	stops      int
	seeks      []int
	nexts      int
	wantWindow bool
}

func (p *editPlayer) Play(ctx context.Context, url string, t netease.Track) error {
	p.plays = append(p.plays, t.ID)
	return nil
}
func (p *editPlayer) Pause(ctx context.Context) error { return nil }
func (p *editPlayer) Resume(ctx context.Context) error {
	p.resumes++
	return nil
}
func (p *editPlayer) Next(ctx context.Context) error {
	p.nexts++
	return nil
}
func (p *editPlayer) Prev(ctx context.Context) error { return nil }
func (p *editPlayer) Stop(ctx context.Context) error {
	p.stops++
	return nil
}
func (p *editPlayer) Seek(ctx context.Context, ms int) error {
	p.seeks = append(p.seeks, ms)
	return nil
}
func (p *editPlayer) Volume(ctx context.Context, v int) error { return nil }
func (p *editPlayer) Describe() string                        { return "editPlayer" }

// PlayWindow 只有 windowMode 才会被调到；不实现它也能验证单曲路径。
func (p *editPlayer) PlayWindow(ctx context.Context, items []player.WindowTrack, start int) error {
	p.pushes = append(p.pushes, items)
	return nil
}

func editSession(t *testing.T, n int, windowMode bool) (*App, *Session, *editPlayer) {
	t.Helper()
	tracks := make([]netease.Track, n)
	for i := range tracks {
		tracks[i] = netease.Track{ID: int64(100 + i), Name: "曲" + string(rune('A'+i)), Duration: 200_000}
	}
	p := &editPlayer{wantWindow: windowMode}
	a := &App{cfg: config.Config{PublicBase: "http://nas:8088", Window: 4, QueuePersist: true}}
	// 单曲模式下 startCurrent 要解析直链：给个假解析器，测试不碰网易云
	a.urlFn = func(id int64) (string, int, error) {
		return "http://cdn/" + strconv.FormatInt(id, 10), 300, nil
	}
	q := queue.NewQueue(queue.LoopList)
	q.Replace(tracks, "test", 0)
	s := &Session{
		app:        a,
		speaker:    config.SpeakerConfig{ID: "living", Name: "客厅", Control: "noop"},
		q:          q,
		player:     p,
		windowMode: windowMode,
	}
	a.sessions = map[string]*Session{"living": s}
	a.order = []string{"living"}
	return a, s, p
}

func post(t *testing.T, h http.Handler, path string, body any) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest("POST", path, nil)
	} else {
		raw, _ := json.Marshal(body)
		r = httptest.NewRequest("POST", path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	out := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s 返回非法 JSON（%d）：%s", path, w.Code, w.Body)
	}
	return w.Code, out
}

// 播放中删除“后面的歌”：只标脏，不再立即重推整窗（否则当前曲会被打断）。
// 推送模式在曲尾前换窗，新窗从下一首开始。
func TestQueueRemoveUpcomingDefersRepush(t *testing.T) {
	a, s, p := editSession(t, 6, true)
	s.speaker.StatusMode = "push"
	s.q.Jump(2)
	s.q.MarkPlaying()
	s.q.SyncPosition(30000, true)

	code, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 4})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("删除后面的歌不该立即重推：pushes=%d", len(p.pushes))
	}
	if !s.windowDirtyState() {
		t.Fatal("应标脏，等曲尾换窗")
	}
	if got := resp["index"]; got != float64(2) {
		t.Fatalf("当前下标不该变：%v", got)
	}
	if got := resp["total"]; got != float64(5) {
		t.Fatalf("总数应为 5：%v", got)
	}
	if s.q.PositionMs() < 29000 {
		t.Fatalf("编辑不该动进度：%d", s.q.PositionMs())
	}

	// 曲尾：换窗应从下一首开始（102 → 103），而不是重播当前曲。
	s.q.SyncPosition(199_700, true)
	s.windowEditTick(context.Background())
	if len(p.pushes) != 1 {
		t.Fatalf("曲尾应换窗一次，pushes=%d", len(p.pushes))
	}
	if got := p.pushes[0][0].SongID; got != 103 {
		t.Fatalf("新窗应从下一首 103 开始，得到 %d", got)
	}
	if s.windowDirtyState() {
		t.Fatal("换窗后脏标记应清掉")
	}
	if len(p.seeks) != 0 {
		t.Fatalf("曲尾换窗不该再 seek：%v", p.seeks)
	}
}

// 删除已播部分不影响设备未来要播的序列，连脏标记都不该有。
func TestQueueRemovePlayedPartDoesNotDirty(t *testing.T) {
	a, s, p := editSession(t, 5, true)
	s.q.Jump(2)
	s.q.MarkPlaying()
	s.q.SyncPosition(30000, true)

	code, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 0})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("不该推窗：%d", len(p.pushes))
	}
	if s.windowDirtyState() {
		t.Fatal("删已播部分不该标脏")
	}
	if got := resp["index"]; got != float64(1) {
		t.Fatalf("当前下标应左移：%v", got)
	}
	if s.q.PositionMs() < 29000 {
		t.Fatalf("进度不该被重置：%d", s.q.PositionMs())
	}
}

func TestQueueRemoveCurrentAdvances(t *testing.T) {
	a, s, p := editSession(t, 4, true)
	s.q.Jump(1)
	s.q.MarkPlaying()
	s.q.SyncPosition(10000, true)

	code, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 1})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if resp["current"] != true {
		t.Fatalf("应报告删掉的是当前曲：%v", resp)
	}
	cur, _, _ := s.q.Current()
	if cur.ID != 102 { // 原来的下一首顶上来
		t.Fatalf("当前曲应为 102，得到 %d", cur.ID)
	}
	if len(p.seeks) != 0 {
		t.Fatalf("换了当前曲不该 seek 回旧进度：%v", p.seeks)
	}
	// 新当前曲从 0 开始（RemoveAt 重置了计时，允许毫秒级误差）
	if s.q.PositionMs() > 50 {
		t.Fatalf("新当前曲应从 0 开始：%d", s.q.PositionMs())
	}
}

func TestQueueRemoveLastTrackWhilePlayingStops(t *testing.T) {
	a, s, p := editSession(t, 2, true)
	s.q.Jump(1) // 最后一首
	s.q.MarkPlaying()

	code, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 1})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if p.stops != 1 {
		t.Fatalf("删掉正在播的最后一首应停设备，stops=%d", p.stops)
	}
	if v := s.q.View(0); v.Playing {
		t.Fatal("队列应转为暂停")
	}
	if len(p.pushes) != 0 {
		t.Fatal("停下来就够了，不该再推窗")
	}
}

func TestQueueRemoveEverythingStops(t *testing.T) {
	a, s, p := editSession(t, 1, true)
	s.q.MarkPlaying()
	code, resp := post(t, a.Routes(), "/api/queue/remove", map[string]any{"index": 0})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if p.stops != 1 || s.q.Len() != 0 || resp["total"] != float64(0) {
		t.Fatalf("应停下并返回空队列：stops=%d len=%d resp=%v", p.stops, s.q.Len(), resp)
	}
	if s.q.View(0).Playing {
		t.Fatal("队列空了不该还在播")
	}
}

func TestQueueClearAll(t *testing.T) {
	a, s, p := editSession(t, 3, true)
	s.q.MarkPlaying()
	code, resp := post(t, a.Routes(), "/api/queue/remove", map[string]any{"all": true})
	if code != 200 || resp["cleared"] != true {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if p.stops != 1 || s.q.Len() != 0 {
		t.Fatalf("应停设备并清空：stops=%d len=%d", p.stops, s.q.Len())
	}
}

// 暂停时编辑队列不该出声：只记标记，等 resume 再重推。
func TestQueueEditWhilePausedDefersRepush(t *testing.T) {
	a, s, p := editSession(t, 5, true)
	s.q.Jump(2)
	s.q.MarkPlaying()
	s.q.SyncPosition(25000, true)
	s.q.MarkPaused() // 停在 25s

	code, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 3})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("暂停中不该推窗：%d 次", len(p.pushes))
	}
	if pend, pos := s.pendingEdit(); !pend || pos < 24_900 || pos > 25_200 {
		t.Fatalf("应留下待同步标记：pend=%v pos=%d", pend, pos)
	}

	// resume：重推整窗 + 跳回 25s，而不是 player.Resume（设备手里是过时的窗）
	code, resp = post(t, a.Routes(), "/api/resume?speaker=living", nil)
	if code != 200 {
		t.Fatalf("resume HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 1 {
		t.Fatalf("resume 应重推整窗，pushes=%d", len(p.pushes))
	}
	if p.resumes != 0 {
		t.Fatal("resume 不该走设备的 player.Resume（窗口已经变了）")
	}
	if len(p.seeks) != 1 || p.seeks[0] != 25000 {
		t.Fatalf("应跳回 25s：%v", p.seeks)
	}
	if pend, _ := s.pendingEdit(); pend {
		t.Fatal("resume 之后标记应清掉")
	}
	if !s.q.View(0).Playing {
		t.Fatal("resume 后应为播放态")
	}
}

func TestQueueMoveKeepsCurrentTrack(t *testing.T) {
	a, s, p := editSession(t, 5, true)
	s.q.Jump(2)
	s.q.MarkPlaying()
	s.q.SyncPosition(8000, true)
	before, _, _ := s.q.Current()

	code, resp := post(t, a.Routes(), "/api/queue/move?speaker=living", map[string]any{"from": 0, "to": 4})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	after, _, _ := s.q.Current()
	if before.ID != after.ID {
		t.Fatalf("移动别的曲目不该换掉当前曲：%d → %d", before.ID, after.ID)
	}
	if got := resp["index"]; got != float64(1) {
		t.Fatalf("当前下标应左移一位：%v", got)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("排序不该立即重推：%v", p.pushes)
	}
	if !s.windowDirtyState() {
		t.Fatal("动到当前曲之后的顺序应标脏")
	}
	if s.q.PositionMs() < 7_000 {
		t.Fatalf("进度不该被重置：%d", s.q.PositionMs())
	}
}

// 只在已播部分内部重排：设备未来序列不变，不标脏。
func TestQueueMovePlayedPartDoesNotDirty(t *testing.T) {
	a, s, p := editSession(t, 5, true)
	s.q.Jump(3)
	s.q.MarkPlaying()
	s.q.SyncPosition(5000, true)

	code, resp := post(t, a.Routes(), "/api/queue/move?speaker=living", map[string]any{"from": 0, "to": 1})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("不该推窗：%v", p.pushes)
	}
	if s.windowDirtyState() {
		t.Fatal("只动已播部分不该标脏")
	}
	if got := resp["index"]; got != float64(3) {
		t.Fatalf("当前下标不变：%v", got)
	}
}

func TestQueueMoveRejectsBadIndex(t *testing.T) {
	a, _, _ := editSession(t, 3, true)
	code, resp := post(t, a.Routes(), "/api/queue/move?speaker=living", map[string]any{"from": 0, "to": 9})
	if code != 400 {
		t.Fatalf("越界应 400：%d %v", code, resp)
	}
	code, resp = post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 7})
	if code != 400 {
		t.Fatalf("越界删除应 400：%d %v", code, resp)
	}
}

// 单曲模式（非整窗）：只有当前曲被删/被换才重新下发。
func TestQueueEditSingleModeOnlyRestartsWhenCurrentChanged(t *testing.T) {
	a, s, p := editSession(t, 4, false)
	s.q.Jump(1)
	s.q.MarkPlaying()

	if _, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 3}); resp["ok"] != true {
		t.Fatalf("删除队尾失败：%v", resp)
	}
	if len(p.plays) != 0 {
		t.Fatalf("没动到当前曲不该重新下发：%v", p.plays)
	}

	if _, resp := post(t, a.Routes(), "/api/queue/remove?speaker=living", map[string]any{"index": 1}); resp["ok"] != true {
		t.Fatalf("删除当前曲失败：%v", resp)
	}
	if len(p.plays) != 1 {
		t.Fatalf("当前曲被删应下发新的当前曲：%v", p.plays)
	}
}

// 暂停态 seek 不该把播放态翻成播放（无探针时没有任何机制能纠正回来）。
func TestSeekWhilePausedKeepsPaused(t *testing.T) {
	_, s, _ := editSession(t, 4, true)
	s.q.Jump(1)
	s.q.MarkPlaying()
	s.q.SyncPosition(30_000, true)
	s.q.MarkPaused()

	if err := s.Seek(context.Background(), 60_000); err != nil {
		t.Fatalf("seek 失败：%v", err)
	}
	v := s.q.View(0)
	if v.Playing {
		t.Fatal("暂停态 seek 后不该变成播放")
	}
	if v.PositionMs < 59_000 {
		t.Fatalf("位置没落到目标：%d", v.PositionMs)
	}
}

// 播放中“添加到下一首”：立即生效的是权威队列，设备窗口等曲尾再换。
func TestEnqueueNextDefersAndAppliesAtBoundary(t *testing.T) {
	_, s, p := editSession(t, 4, true)
	s.speaker.StatusMode = "push"
	s.q.Jump(0)
	s.q.MarkPlaying()
	s.q.SyncPosition(10_000, true)

	added := netease.Track{ID: 900, Name: "新下一首", Duration: 200_000}
	if err := s.Enqueue(context.Background(), []netease.Track{added}, true); err != nil {
		t.Fatalf("入队失败：%v", err)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("入队不该立即重推：%d", len(p.pushes))
	}
	if cur, idx, _ := s.q.Current(); cur.ID != 100 || idx != 0 {
		t.Fatalf("当前曲不该变：id=%d idx=%d", cur.ID, idx)
	}
	if next, ok := s.q.At(1); !ok || next.ID != 900 {
		t.Fatalf("队列里下一首应为 900，得到 %+v", next)
	}
	if !s.windowDirtyState() {
		t.Fatal("入队应标脏")
	}

	// 曲尾换窗：新窗第一首就是刚加的歌，当前曲不重播。
	s.q.SyncPosition(199_700, true)
	s.windowEditTick(context.Background())
	if len(p.pushes) != 1 {
		t.Fatalf("曲尾应换窗一次：%d", len(p.pushes))
	}
	if got := p.pushes[0][0].SongID; got != 900 {
		t.Fatalf("新窗第一首应为 900，得到 %d", got)
	}
	if s.windowDirtyState() {
		t.Fatal("换窗后应清脏")
	}
}

// 轮询模式：不按本地估算截曲尾，等设备自己换歌后再重推。
func TestQueueEditPollModeWaitsForTrackChange(t *testing.T) {
	_, s, p := editSession(t, 4, true)
	s.q.Jump(0)
	s.q.MarkPlaying()
	s.q.SyncPosition(10_000, true)

	added := netease.Track{ID: 900, Name: "新下一首", Duration: 200_000}
	if err := s.Enqueue(context.Background(), []netease.Track{added}, true); err != nil {
		t.Fatalf("入队失败：%v", err)
	}
	// 位置已经到曲尾，但轮询模式不主动换窗
	s.q.SyncPosition(199_700, true)
	s.windowEditTick(context.Background())
	if len(p.pushes) != 0 {
		t.Fatalf("轮询模式不该按本地估算推窗：%d", len(p.pushes))
	}

	// 设备走进了旧窗口的下一首（101）：应以队列为准重推，从 900 开始，
	// 不能把 101 认领成当前曲（那样 900 就被跳过了）。
	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 1, AudioID: "101", Position: 500})
	if len(p.pushes) != 1 {
		t.Fatalf("设备换歌后应重推：%d", len(p.pushes))
	}
	if got := p.pushes[0][0].SongID; got != 900 {
		t.Fatalf("应重推到新下一首 900，得到 %d", got)
	}
	if cur, _, _ := s.q.Current(); cur.ID != 900 {
		t.Fatalf("当前曲应切到 900，得到 %d", cur.ID)
	}
	if s.windowDirtyState() {
		t.Fatal("重推后应清脏")
	}
}

// 脏状态下点“下一首”：不能用设备 next（会掉进旧窗口），要按新队列重推。
func TestNextWithDirtyRepushesInsteadOfDeviceNext(t *testing.T) {
	_, s, p := editSession(t, 4, true)
	s.q.Jump(0)
	s.q.MarkPlaying()
	s.q.SyncPosition(10_000, true)
	if err := s.Enqueue(context.Background(), []netease.Track{{ID: 900, Name: "新下一首", Duration: 200_000}}, true); err != nil {
		t.Fatalf("入队失败：%v", err)
	}

	if err := s.next(context.Background()); err != nil {
		t.Fatalf("next 失败：%v", err)
	}
	if p.nexts != 0 {
		t.Fatalf("脏窗口下不该走设备 next：%d 次", p.nexts)
	}
	if len(p.pushes) != 1 {
		t.Fatalf("应重推新窗：%d", len(p.pushes))
	}
	if got := p.pushes[0][0].SongID; got != 900 {
		t.Fatalf("应从 900 开始，得到 %d", got)
	}
	if cur, _, _ := s.q.Current(); cur.ID != 900 {
		t.Fatalf("当前曲应为 900，得到 %d", cur.ID)
	}
}

// 暂停中入队 + 恢复：重推窗口并跳回原进度，不能在暂停时就出声。
func TestEnqueueWhilePausedRepushesOnResume(t *testing.T) {
	a, s, p := editSession(t, 3, true)
	s.q.Jump(1)
	s.q.MarkPlaying()
	s.q.SyncPosition(20_000, true)
	s.q.MarkPaused()

	if err := s.Enqueue(context.Background(), []netease.Track{{ID: 900, Name: "新歌", Duration: 200_000}}, true); err != nil {
		t.Fatalf("入队失败：%v", err)
	}
	if len(p.pushes) != 0 {
		t.Fatalf("暂停中不该推窗：%d", len(p.pushes))
	}
	code, resp := post(t, a.Routes(), "/api/resume?speaker=living", nil)
	if code != 200 {
		t.Fatalf("resume HTTP %d：%v", code, resp)
	}
	if len(p.pushes) != 1 {
		t.Fatalf("恢复时应重推：%d", len(p.pushes))
	}
	if len(p.seeks) != 1 || p.seeks[0] != 20_000 {
		t.Fatalf("应跳回 20s：%v", p.seeks)
	}
	if p.resumes != 0 {
		t.Fatal("窗口变了不该走 player.Resume")
	}
}

// 编辑只影响更后面的顺序时，设备恰好走到“正确的下一首”，不该为了重建窗口
// 把它打断（poll 模式更明显：重推会让这首歌从头再放一遍）。
func TestDirtyWindowDefersWhenDeviceOnQueueNext(t *testing.T) {
	a, s, p := editSession(t, 5, true)
	s.q.Jump(0)
	s.q.MarkPlaying()
	s.q.SyncPosition(10_000, true)
	// 把 103 挪到 104 后面：下一首仍是 101，只有更后面变了。
	code, resp := post(t, a.Routes(), "/api/queue/move?speaker=living", map[string]any{"from": 3, "to": 4})
	if code != 200 {
		t.Fatalf("HTTP %d：%v", code, resp)
	}
	if !s.windowDirtyState() {
		t.Fatal("应标脏")
	}

	s.syncWithDevice(context.Background(), player.DeviceStatus{Status: 1, AudioID: "101", Position: 300})
	if len(p.pushes) != 0 {
		t.Fatalf("设备走到的正是下一首，不该重推：%d", len(p.pushes))
	}
	if cur, _, _ := s.q.Current(); cur.ID != 101 {
		t.Fatalf("应正常认领 101，得到 %d", cur.ID)
	}
	if !s.windowDirtyState() {
		t.Fatal("脏标记应保留到下一次换歌")
	}
}
