package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
)

// deviceURL 必须给设备一个稳定 locator，而不是会过期的直链。
func TestDeviceURLIsStableLocator(t *testing.T) {
	a := &App{cfg: config.Config{PublicBase: "http://nas:8088/"}}
	const song = 2657613721
	if got, want := a.deviceURL(song), "http://nas:8088/s/2657613721"; got != want {
		t.Fatalf("deviceURL=%q，期望 %q", got, want)
	}
}

// winPlayer 只记录下发，不碰设备；同时实现 WindowAppender 供增量入队测试。
type winPlayer struct {
	mu      sync.Mutex
	windows [][]player.WindowTrack
	appends [][]player.WindowTrack
	inserts [][]player.WindowTrack
}

func (p *winPlayer) calls() (int, int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.windows), len(p.appends), len(p.inserts)
}

func (p *winPlayer) Play(context.Context, string, netease.Track) error { return nil }
func (p *winPlayer) Pause(context.Context) error                       { return nil }
func (p *winPlayer) Resume(context.Context) error                      { return nil }
func (p *winPlayer) Next(context.Context) error                        { return nil }
func (p *winPlayer) Prev(context.Context) error                        { return nil }
func (p *winPlayer) Stop(context.Context) error                        { return nil }
func (p *winPlayer) Seek(context.Context, int) error                   { return nil }
func (p *winPlayer) Volume(context.Context, int) error                 { return nil }
func (p *winPlayer) Describe() string                                  { return "window-test" }
func (p *winPlayer) PlayWindow(_ context.Context, items []player.WindowTrack, _ int) error {
	p.mu.Lock()
	p.windows = append(p.windows, append([]player.WindowTrack(nil), items...))
	p.mu.Unlock()
	return nil
}
func (p *winPlayer) AppendWindow(_ context.Context, items []player.WindowTrack) error {
	p.mu.Lock()
	p.appends = append(p.appends, append([]player.WindowTrack(nil), items...))
	p.mu.Unlock()
	return nil
}
func (p *winPlayer) InsertFrontWindow(_ context.Context, items []player.WindowTrack) error {
	p.mu.Lock()
	p.inserts = append(p.inserts, append([]player.WindowTrack(nil), items...))
	p.mu.Unlock()
	return nil
}

// 造一台整窗模式的音箱，曲目 id = 1..n，并预热直链缓存（不连网易云）。
func newWindowTestSession(t *testing.T, n int, loop queue.LoopMode, window int) (*App, *Session, *winPlayer) {
	t.Helper()
	dir := t.TempDir()
	a := &App{cfg: config.Config{
		PublicBase: "http://nas:8088/", Window: window, QueuePersist: true,
		BaseDir: dir, ConfigPath: filepath.Join(dir, "config.json"),
	}}
	tracks := make([]netease.Track, n)
	for i := range tracks {
		tracks[i] = netease.Track{ID: int64(i + 1), Name: "t" + strconv.Itoa(i+1),
			Artists: "artist", Duration: 200000}
		a.urls.Store(tracks[i].ID, urlEntry{info: netease.PlayInfo{URL: "http://tmp", ClipMs: 200000, Expi: 3600},
			exp: time.Now().Add(time.Hour)})
	}
	q := queue.NewQueue(loop)
	q.Replace(tracks, "test", 0)
	q.MarkPlaying()
	p := &winPlayer{}
	s := &Session{
		app: a, speaker: config.SpeakerConfig{ID: "living", Name: "living", Control: "ssh",
			StatusMode: "push", Runtime: "enhanced"},
		player: p, q: q, windowMode: true, pushedTo: -1, winFrom: -1,
		probeEvery: 5 * time.Second,
	}
	a.sessions, a.order = map[string]*Session{"living": s}, []string{"living"}
	return a, s, p
}

func windowIDsOf(s *Session) []int64 {
	s.hotMu.Lock()
	defer s.hotMu.Unlock()
	return append([]int64(nil), s.winIDs...)
}

func audioIDsOf(items []windowPullItem) []int64 {
	out := make([]int64, 0, len(items))
	for _, it := range items {
		id, _ := strconv.ParseInt(it.AudioID, 10, 64)
		out = append(out, id)
	}
	return out
}

func idsRange(from, to int) []int64 {
	out := make([]int64, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, int64(i))
	}
	return out
}

func doWindowRequest(h http.Handler, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/device/window?"+query, nil))
	return rec
}

func parseWindowResult(t *testing.T, rec *httptest.ResponseRecorder) windowResult {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var out windowResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败 %v：%s", err, rec.Body.String())
	}
	return out
}

// §1 的现存缺口被钉死：pushWindow 之后立刻拉，必须从第 21 首开始。
func TestWindowPullAfterPushStartsAt21(t *testing.T) {
	a, s, p := newWindowTestSession(t, 141, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got := windowIDsOf(s); len(got) != 20 || got[19] != 20 {
		t.Fatalf("pushWindow 应记下 1..20，实际 %v", got)
	}
	out := parseWindowResult(t, doWindowRequest(a.Routes(), "speaker=living&after=20&n=20"))
	if got := audioIDsOf(out.Items); len(got) != 20 || got[0] != 21 || got[19] != 40 {
		t.Fatalf("应给 21..40，实际 %v", got)
	}
	if !out.HasMore || out.Reason != "" {
		t.Fatalf("应还有后续且 reason 为空：%+v", out)
	}
	_, pushedTo, _ := s.windowBounds()
	if pushedTo != 39 {
		t.Fatalf("pushedTo 应推进到 39，实际 %d", pushedTo)
	}
	// 拉取只追加设备列表，不能触发整窗 REPLACE_ALL。
	if n, _, _ := p.calls(); n != 1 {
		t.Fatalf("拉取不该重推整窗，实际推窗 %d 次", n)
	}
}

// 同一个 after 重试必须返回同一批：没有 cursor 也幂等。
func TestWindowPullIdempotent(t *testing.T) {
	a, s, p := newWindowTestSession(t, 60, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	first := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=20&n=20"))
	second := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=20&n=20"))
	f, s2 := audioIDsOf(first.Items), audioIDsOf(second.Items)
	if len(f) != 20 || len(s2) != 20 {
		t.Fatalf("两次都该给 20 首，实际 %d/%d", len(f), len(s2))
	}
	for i := range f {
		if f[i] != s2[i] {
			t.Fatalf("重试给了不同批次：%v / %v", f, s2)
		}
	}
	// 已给出一段的中间位置也按 winIDs 回放，不再现算。
	mid := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=25&n=4"))
	got, want := audioIDsOf(mid.Items), idsRange(26, 29)
	if len(got) != len(want) {
		t.Fatalf("中间 after 应回放 winIDs 剩余段，实际 %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("中间 after 顺序不对：%v，期望 %v", got, want)
		}
	}
}

// 定位不到一律空数组 + reason，HTTP 仍 200，壳据此退回整窗重取。
func TestWindowPullUnknownAfter(t *testing.T) {
	a, s, p := newWindowTestSession(t, 30, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	for _, q := range []string{"speaker=living&after=9999&n=5", "speaker=living&after=abc&n=5", "speaker=living&n=5"} {
		out := parseWindowResult(t, doWindowRequest(h, q))
		if len(out.Items) != 0 || out.HasMore || out.Reason != reasonUnknownAfter {
			t.Fatalf("%s 应 unknown_after，实际 %+v", q, out)
		}
	}
	// 空队列有单独的 reason。
	s.q.Reset()
	s.hotMu.Lock()
	s.winIDs = nil
	s.hotMu.Unlock()
	out := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=1&n=5"))
	if len(out.Items) != 0 || out.Reason != reasonEmpty {
		t.Fatalf("空队列应 empty，实际 %+v", out)
	}
}

func TestWindowPullLoopNoneStopsAtEnd(t *testing.T) {
	a, s, p := newWindowTestSession(t, 25, queue.LoopNone, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	out := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=20&n=20"))
	if got := audioIDsOf(out.Items); len(got) != 5 || got[0] != 21 || got[4] != 25 || out.HasMore {
		t.Fatalf("不循环应给 21..25 且 has_more=false，实际 %v / %v", got, out.HasMore)
	}
	out = parseWindowResult(t, doWindowRequest(h, "speaker=living&after=25&n=20"))
	if len(out.Items) != 0 || out.HasMore || out.Reason != reasonQueueEnd {
		t.Fatalf("到队尾应 queue_end，实际 %+v", out)
	}
}

func TestWindowPullLoopListWrapsToHead(t *testing.T) {
	a, s, p := newWindowTestSession(t, 25, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	first := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=20&n=5"))
	if got := audioIDsOf(first.Items); len(got) != 5 || got[0] != 21 || got[4] != 25 {
		t.Fatalf("第一批应 21..25，实际 %v", got)
	}
	second := parseWindowResult(t, doWindowRequest(h, "speaker=living&after=25&n=10"))
	if got := audioIDsOf(second.Items); len(got) != 10 || got[0] != 1 || got[9] != 10 || !second.HasMore {
		t.Fatalf("绕回应给 1..10，实际 %v / %v", got, second.HasMore)
	}
}

// 随机模式的顺序必须写进 winIDs：重试稳定，且与已给出的不重复。
func TestWindowPullShuffleKeepsOrderAndSkipsGiven(t *testing.T) {
	a, s, p := newWindowTestSession(t, 40, queue.LoopList, 10)
	s.q.SetShuffle(true)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	given := windowIDsOf(s)
	if len(given) != 10 {
		t.Fatalf("初始窗口应有 10 首，实际 %v", given)
	}
	h := a.Routes()
	after := strconv.FormatInt(given[9], 10)
	first := parseWindowResult(t, doWindowRequest(h, "speaker=living&after="+after+"&n=5"))
	second := parseWindowResult(t, doWindowRequest(h, "speaker=living&after="+after+"&n=5"))
	f, s2 := audioIDsOf(first.Items), audioIDsOf(second.Items)
	if len(f) != 5 || len(s2) != 5 {
		t.Fatalf("应给 5 首，实际 %d/%d", len(f), len(s2))
	}
	for i := range f {
		if f[i] != s2[i] {
			t.Fatalf("随机顺序未稳定：%v / %v", f, s2)
		}
	}
	seen := map[int64]bool{}
	for _, id := range given {
		seen[id] = true
	}
	for _, id := range f {
		if seen[id] {
			t.Fatalf("随机续页不该重发已给出的 %d", id)
		}
	}
}

// 心动见底时现场生成候选；不能退化成列表循环，也不能推设备窗口。
func TestWindowPullHotmodeRefillsCandidates(t *testing.T) {
	a, s, p := newWindowTestSession(t, 10, queue.LoopList, 10)
	a.hotmodeFn = func(seed int64, pid string) ([]netease.Track, error) {
		if pid != "pid" {
			t.Fatalf("pid=%q", pid)
		}
		out := make([]netease.Track, 5)
		for i := range out {
			out[i] = netease.Track{ID: int64(101 + i), Name: "hot", Artists: "artist", Duration: 200000}
			a.urls.Store(out[i].ID, urlEntry{info: netease.PlayInfo{URL: "http://tmp", ClipMs: 200000, Expi: 3600},
				exp: time.Now().Add(time.Hour)})
		}
		return out, nil
	}
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s.StartHotmode("pid")
	out := parseWindowResult(t, doWindowRequest(a.Routes(), "speaker=living&after=10&n=5"))
	got := audioIDsOf(out.Items)
	if len(got) != 5 || got[0] != 101 || got[4] != 105 {
		t.Fatalf("心动应补候选 101..105，实际 %v", got)
	}
	if !out.HasMore {
		t.Fatal("心动开启时应 has_more=true")
	}
	if n, _, _ := p.calls(); n != 1 {
		t.Fatalf("拉取不该推整窗，实际 %d 次", n)
	}
	if s.q.Len() != 15 {
		t.Fatalf("候选应追加进权威队列，实际 %d 首", s.q.Len())
	}
}

// winIDs 从头部淘汰后仍能按尾部的 id 定位（对齐壳的 QT_MAX 淘汰）。
func TestWindowPullHeadTrimKeepsLocating(t *testing.T) {
	a, s, p := newWindowTestSession(t, 300, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	after := int64(20)
	for i := 0; i < 11; i++ { // 20 + 11*20 = 240 > 200，触发头部裁剪
		out := parseWindowResult(t, doWindowRequest(h, "speaker=living&after="+strconv.FormatInt(after, 10)+"&n=20"))
		ids := audioIDsOf(out.Items)
		if len(ids) != 20 {
			t.Fatalf("第 %d 批应给 20 首，实际 %d", i, len(ids))
		}
		after = ids[19]
	}
	ids := windowIDsOf(s)
	if len(ids) != windowIDCap(20) {
		t.Fatalf("winIDs 应裁到 %d，实际 %d", windowIDCap(20), len(ids))
	}
	out := parseWindowResult(t, doWindowRequest(h, "speaker=living&after="+strconv.FormatInt(after, 10)+"&n=5"))
	if len(audioIDsOf(out.Items)) != 5 || out.Reason != "" {
		t.Fatalf("头部裁剪后仍应能定位，实际 %+v", out)
	}
}

// duration_ms 必须是设备真正拿到的片段文件长度，url 必须是稳定 locator。
func TestWindowPullUsesClipMsAndLocator(t *testing.T) {
	a, s, p := newWindowTestSession(t, 1, queue.LoopList, 1)
	tID, q := int64(1), s.q
	tr := netease.Track{ID: tID, Name: "clip", Artists: "artist", Duration: 200000,
		TrialStartMs: 60000, TrialEndMs: 92000}
	q.Replace([]netease.Track{tr}, "test", 0)
	q.MarkPlaying()
	a.urls.Store(tID, urlEntry{info: netease.PlayInfo{URL: "http://netease/expire", ClipMs: 32000, Expi: 3600},
		exp: time.Now().Add(time.Hour)})
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	out := parseWindowResult(t, doWindowRequest(a.Routes(), "speaker=living&after=1&n=1"))
	if len(out.Items) != 1 {
		t.Fatalf("应给一首，实际 %+v", out)
	}
	it := out.Items[0]
	if it.DurationMs != 32000 {
		t.Fatalf("duration_ms 应为片段长度 32000，实际 %d", it.DurationMs)
	}
	if it.URL != "http://nas:8088/s/1" || strings.Contains(it.URL, "netease") {
		t.Fatalf("url 必须是稳定 locator，实际 %q", it.URL)
	}
	if it.Name != "clip" || it.Artist != "artist" || it.AudioID != "1" || it.OffsetMs != 0 {
		t.Fatalf("其余字段不对：%+v", it)
	}
}

// winIDs 跟着队列快照落盘/恢复；重启后设备手里的列表没变，不该全走 unknown_after。
func TestWindowIDsPersistAndRestore(t *testing.T) {
	_, s, p := newWindowTestSession(t, 30, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s.writeState()
	var f stateFile
	ok, err := util.ReadJSONFile(s.statePath(), &f)
	if !ok || err != nil {
		t.Fatalf("快照没写出来：%v", err)
	}
	if len(f.Hotmode.WinIDs) != 20 || f.Hotmode.WinIDs[19] != 20 {
		t.Fatalf("快照应带 winIDs，实际 %v", f.Hotmode.WinIDs)
	}
	restored := &Session{app: s.app, speaker: s.speaker, q: queue.NewQueue(queue.LoopList),
		windowMode: true, pushedTo: -1, winFrom: -1}
	restored.q.FromState(f.Queue)
	restored.loadState()
	if got := windowIDsOf(restored); len(got) != 20 || got[19] != 20 {
		t.Fatalf("恢复后的 winIDs 不对：%v", got)
	}
}

// window_pull=true 的设备不该被服务端自动续窗；false（含没上报）仍推。
func TestWindowTickRouteByPullCapability(t *testing.T) {
	_, s, p := newWindowTestSession(t, 141, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// 设备已经走过窗口开头，现在停在窗口最后一首刚起播的位置。
	s.q.Jump(19)
	s.markWinAdvanced()
	s.q.SyncPosition(1000, true)
	s.devWindowPull.Store(true)
	s.windowTick(context.Background())
	if n, _, _ := p.calls(); n != 1 {
		t.Fatalf("有拉取能力时服务端不该自动续窗，实际推窗 %d 次", n)
	}
	s.devWindowPull.Store(false)
	s.lastRepush = time.Time{}
	s.windowTick(context.Background())
	if n, _, _ := p.calls(); n != 2 {
		t.Fatalf("没有拉取能力时应在窗口尾部续推，实际推窗 %d 次", n)
	}
}

// 增量 APPEND / INSERT_FRONT 也改设备列表，拉取记账必须同步跟上。
func TestWindowIDsTrackIncrementalAppend(t *testing.T) {
	_, s, p := newWindowTestSession(t, 20, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	extra := []netease.Track{{ID: 999, Name: "extra", Duration: 100000}}
	s.app.urls.Store(int64(999), urlEntry{info: netease.PlayInfo{URL: "http://tmp", ClipMs: 100000, Expi: 3600},
		exp: time.Now().Add(time.Hour)})
	if err := s.Enqueue(context.Background(), extra, false); err != nil {
		t.Fatal(err)
	}
	if got := windowIDsOf(s); len(got) != 21 || got[20] != 999 {
		t.Fatalf("APPEND 后 winIDs 应带 999，实际 %v", got)
	}
	insert := []netease.Track{{ID: 998, Name: "insert", Duration: 100000}}
	s.app.urls.Store(int64(998), urlEntry{info: netease.PlayInfo{URL: "http://tmp", ClipMs: 100000, Expi: 3600},
		exp: time.Now().Add(time.Hour)})
	if err := s.Enqueue(context.Background(), insert, true); err != nil {
		t.Fatal(err)
	}
	got := windowIDsOf(s)
	if len(got) != 22 || got[1] != 998 {
		t.Fatalf("INSERT_FRONT 应插到当前曲之后，实际 %v", got)
	}
}

// 门禁：Bearer 可用，但 ?token= 只属于 /api/device/state，不能扩大到本端点。
func TestWindowPullAuthGate(t *testing.T) {
	authApp := newAuthTestApp(t)
	r := authDo(authApp, "POST", "/api/auth/password", map[string]string{"password": "password123"}, nil, "")
	if r.Code != 200 {
		t.Fatalf("设密失败：%d %s", r.Code, r.Body.String())
	}
	a, s, p := newWindowTestSession(t, 30, queue.LoopList, 20)
	a.auth = authApp.auth // 只借鉴权容器，队列/直链缓存仍用本测试自己的 App
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/device/window?speaker=living&after=20&n=5", nil)
	req.Header.Set("Authorization", "Bearer password123")
	rec := httptest.NewRecorder()
	a.Routes().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("Bearer 应放行，实际 %d %s", rec.Code, rec.Body.String())
	}
	rec = doWindowRequest(a.Routes(), "speaker=living&after=20&n=5&token=password123")
	if rec.Code != 401 {
		t.Fatalf("?token= 不该放行本端点，实际 %d %s", rec.Code, rec.Body.String())
	}
}

// 列表循环到队尾必须续推：pushWindow 的 Wrap 会把队首那 120 首重新带进窗口，
// 否则设备绕回最后 20 首的开头后一直重推同一窗，前 120 首永远回不去。
func TestPlainWindowTickWrapsAtListTail(t *testing.T) {
	_, s, p := newWindowTestSession(t, 141, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// 设备已经走到队列最后一首（id=141），且刚起播。
	s.q.Jump(140)
	s.hotMu.Lock()
	s.pushedTo = 140
	s.hotMu.Unlock()
	s.q.SyncPosition(1000, true)

	s.plainWindowTick(context.Background())
	if n, _, _ := p.calls(); n != 2 {
		t.Fatalf("队尾应续推一次，实际推窗 %d 次", n)
	}
	got := windowIDsOf(s)
	want := append([]int64{141}, idsRange(1, 19)...)
	if len(got) != len(want) {
		t.Fatalf("续窗长度应 20，实际 %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("应从队尾绕回队首，实际 %v，期望 %v", got, want)
		}
	}
}

// 心动“暂时给不出”必须回 busy + has_more=true，不能让壳当成 queue_end 停掉。
func TestWindowPullHotmodeBusyAndBackoff(t *testing.T) {
	a, s, p := newWindowTestSession(t, 10, queue.LoopList, 10)
	a.hotmodeFn = func(seed int64, pid string) ([]netease.Track, error) {
		return []netease.Track{{ID: 101, Name: "hot", Duration: 100000}}, nil
	}
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s.StartHotmode("pid")
	h := a.Routes()
	query := "speaker=living&after=10&n=5"

	// 调度器正在取歌：这次拉取拿不到候选。
	s.hotMu.Lock()
	s.hotBusy = true
	s.hotMu.Unlock()
	out := parseWindowResult(t, doWindowRequest(h, query))
	if len(out.Items) != 0 || !out.HasMore || out.Reason != reasonBusy {
		t.Fatalf("hotBusy 应 busy+has_more，实际 %+v", out)
	}

	// 退避期内同理。
	s.hotMu.Lock()
	s.hotBusy = false
	s.hotLastTry = time.Now()
	s.hotMu.Unlock()
	out = parseWindowResult(t, doWindowRequest(h, query))
	if len(out.Items) != 0 || !out.HasMore || out.Reason != reasonBusy {
		t.Fatalf("退避期应 busy+has_more，实际 %+v", out)
	}
}

// 真正到头的 LoopNone 仍然是 queue_end，不能被 busy 兜底吞掉。
func TestWindowPullHotmodeQueueEndAtTail(t *testing.T) {
	a, s, p := newWindowTestSession(t, 10, queue.LoopNone, 10)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	s.StartHotmode("pid")
	s.hotMu.Lock()
	s.hotBusy = true // 不让这次真的取到候选
	s.hotMu.Unlock()
	out := parseWindowResult(t, doWindowRequest(a.Routes(), "speaker=living&after=10&n=5"))
	if len(out.Items) != 0 || out.HasMore || out.Reason != reasonQueueEnd {
		t.Fatalf("真到队尾应 queue_end，实际 %+v", out)
	}
}

// winIDs 是按给出顺序追加的日志，绕回后同一个 song id 会出现多次。
// after 必须按“最后一次出现”定位，否则第三轮起会回放旧批次，winIDs 永不再增长。
func TestWindowPullLoopListMultipleWraps(t *testing.T) {
	a, s, p := newWindowTestSession(t, 42, queue.LoopList, 20)
	if err := s.pushWindow(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h := a.Routes()
	after, prevLen := int64(20), 20 // 初始窗口 1..20
	var batches [][]int64
	for i := 0; i < 4; i++ {
		out := parseWindowResult(t, doWindowRequest(h, "speaker=living&after="+strconv.FormatInt(after, 10)+"&n=20"))
		ids := audioIDsOf(out.Items)
		if len(ids) != 20 {
			t.Fatalf("第 %d 批应给 20 首，实际 %v", i+1, ids)
		}
		// 相邻两批不能有重叠：出现重叠就说明回放了旧的一段。
		if i > 0 {
			seen := map[int64]bool{}
			for _, id := range batches[i-1] {
				seen[id] = true
			}
			for _, id := range ids {
				if seen[id] {
					t.Fatalf("第 %d 批与上一批重叠（id=%d）：上一批 %v，本批 %v", i+1, id, batches[i-1], ids)
				}
			}
		}
		winIDs := windowIDsOf(s)
		if len(winIDs) != prevLen+20 {
			t.Fatalf("第 %d 批后 winIDs 应增长到 %d，实际 %d（%v）", i+1, prevLen+20, len(winIDs), winIDs)
		}
		for j, id := range ids {
			if winIDs[prevLen+j] != id {
				t.Fatalf("第 %d 批应追加到 winIDs 尾部，实际尾巴 %v，本批 %v", i+1, winIDs[prevLen:], ids)
			}
		}
		batches = append(batches, ids)
		prevLen = len(winIDs)
		after = ids[len(ids)-1]
	}
	// 42 首 / window 20：第 2、4 批跨过队尾绕回队首。
	if batches[1][2] != 1 || batches[3][4] != 1 {
		t.Fatalf("绕回批应包含从 idx0 开始的那段，实际第2批 %v，第4批 %v", batches[1], batches[3])
	}
}
