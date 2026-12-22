package app

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// overlayPlayer 记录覆盖层下发；其余方法走 noop。
type overlayPlayer struct {
	player.Player
	mu    sync.Mutex
	urls  []string
	durs  []int
	calls int
}

func (p *overlayPlayer) PlayOverlay(ctx context.Context, url string, durationMs int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.urls = append(p.urls, url)
	p.durs = append(p.durs, durationMs)
	p.calls++
	return nil
}

func (p *overlayPlayer) snapshot() ([]string, []int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.urls...), append([]int(nil), p.durs...), p.calls
}

// newOverlaySession 造一个「两首队列、正在播第 1 首」的会话（不碰真实设备）。
func newOverlaySession(p player.Player) *Session {
	app := &App{cfg: config.Config{Window: 5}}
	q := queue.NewQueue(queue.LoopList)
	q.Replace([]netease.Track{
		{ID: 1, Name: "a", Duration: 200000},
		{ID: 2, Name: "b", Duration: 200000},
	}, "test", 0)
	q.MarkPlaying()
	s := &Session{
		app:        app,
		speaker:    config.SpeakerConfig{ID: "living", Name: "客厅"},
		player:     p,
		q:          q,
		probeEvery: 5 * time.Second,
		volume:     30,
	}
	app.sessions = map[string]*Session{"living": s}
	app.order = []string{"living"}
	return s
}

// 下发成功：设备收到一次 PlayOverlay，闸门置位，队列真值一个字不改，
// 对外视图位置冻结（本地插值不走）。
func TestPlayTTSDispatchAndFreeze(t *testing.T) {
	op := &overlayPlayer{Player: player.NewNoop()}
	s := newOverlaySession(op)
	s.q.SyncPosition(60_000, true)

	if err := s.PlayTTS(context.Background(), "https://ha/api/tts_proxy/x.mp3", 8000); err != nil {
		t.Fatalf("PlayTTS: %v", err)
	}
	urls, durs, calls := op.snapshot()
	if calls != 1 || urls[0] != "https://ha/api/tts_proxy/x.mp3" || durs[0] != 8000 {
		t.Fatalf("下发不符：%v %v calls=%d", urls, durs, calls)
	}
	if !s.overlayActive() {
		t.Fatal("下发后闸门应置位")
	}
	// 队列真值：曲目/下标/播放态都没动
	v := s.q.View(0)
	if !v.Playing || v.Index != 0 || v.Current == nil || v.Current.ID != 1 {
		t.Fatalf("队列真值被改了：%+v", v)
	}
	// 对外视图：位置冻结在覆盖层开始那一刻，不随本地插值前进
	frozen := s.view(0).PositionMs
	time.Sleep(80 * time.Millisecond)
	if got := s.view(0).PositionMs; got != frozen {
		t.Fatalf("覆盖层期间视图位置应冻结：%d → %d", frozen, got)
	}
	// 原始队列（内部真值）仍在插值——冻结只盖在对外视图上
	if s.q.PositionMs() <= frozen {
		t.Fatal("队列内部位置应继续（冻结只在视图层）")
	}
}

// noop 播放器：明确报不支持，不置闸门、不下发。
func TestPlayTTSCloudNoop(t *testing.T) {
	s := newOverlaySession(player.NewNoop())
	err := s.PlayTTS(context.Background(), "https://ha/x.mp3", 0)
	if !errors.Is(err, ErrOverlayUnsupported) {
		t.Fatalf("应报 ErrOverlayUnsupported，得到 %v", err)
	}
	if s.overlayFlagged() {
		t.Fatal("noop 不应置位闸门")
	}
}

// 设备原生覆盖层（整点报时/闹钟）：overlay=1 帧置位闸门；
// 最小保持时间内的普通帧按旧帧丢弃；之后 overlay=0 帧解除并对账。
func TestOverlayFrameLifecycle(t *testing.T) {
	s := newOverlaySession(&overlayPlayer{Player: player.NewNoop()})
	s.q.SyncPosition(30_000, true)
	ctx := context.Background()

	// overlay=1 帧 → 置位（冻结位置 = 当时的队列位置）
	s.consumeDeviceFrame(ctx, player.DeviceStatus{
		Status: 1, Source: "tts", AudioType: "TTS", Overlay: true,
		AudioID: "1", Position: 30_000, Duration: 200_000,
	})
	if !s.overlayActive() {
		t.Fatal("overlay=1 帧应置位闸门")
	}
	if pos, ok := s.overlayFreezePos(); !ok || pos < 30_000 {
		t.Fatalf("冻结位置不对：%d ok=%v", pos, ok)
	}

	// 最小保持时间内的普通帧（可能是 dispatch 前在途的旧帧）：不解除、不对账
	s.consumeDeviceFrame(ctx, player.DeviceStatus{
		Status: 1, Source: "music", AudioID: "1", Position: 10_000, Duration: 200_000,
	})
	if !s.overlayFlagged() {
		t.Fatal("最小保持时间内的旧帧不应解除闸门")
	}
	if pos := s.q.PositionMs(); pos < 25_000 {
		t.Fatalf("旧帧不应被对账（位置被锚回 10s）：%d", pos)
	}

	// 保持时间过后：
	s.overlayMu.Lock()
	s.overlaySince = time.Now().Add(-2 * time.Second)
	s.overlayMu.Unlock()

	// 恢复中的过渡帧（status=3、无曲目数据）：闸门保留，等带数据的帧
	// （否则视图提前解冻会把覆盖层期间的本地插值漏出来，恢复后回跳）
	s.consumeDeviceFrame(ctx, player.DeviceStatus{Status: 3, Source: "music"})
	if !s.overlayFlagged() {
		t.Fatal("过渡帧（status=3 无曲目）不应解除闸门")
	}
	if pos := s.q.PositionMs(); pos < 25_000 {
		t.Fatalf("过渡帧不应被对账：%d", pos)
	}

	// overlay=0 带数据帧 → 解除闸门，并用这一帧把主曲位置锚回来
	s.consumeDeviceFrame(ctx, player.DeviceStatus{
		Status: 1, Source: "music", AudioID: "1", Position: 25_000, Duration: 200_000,
	})
	if s.overlayFlagged() {
		t.Fatal("overlay=0 帧应解除闸门")
	}
	if pos := s.q.PositionMs(); pos < 25_000 {
		t.Fatalf("恢复帧应把主曲位置锚回 25s：%d", pos)
	}
}

// 时限到期：闸门失效（音乐逻辑恢复），但要等一帧非覆盖层数据才彻底解除。
func TestOverlayExpiry(t *testing.T) {
	s := newOverlaySession(&overlayPlayer{Player: player.NewNoop()})
	s.q.SyncPosition(5_000, true)
	s.beginOverlay("tts", 0)
	s.overlayMu.Lock()
	s.overlayUntil = time.Now().Add(-time.Millisecond)
	s.overlayMu.Unlock()

	if s.overlayActive() {
		t.Fatal("过时限后应不再 active")
	}
	if !s.overlayFlagged() {
		t.Fatal("到期后闸门标记应仍在（等帧解除）")
	}
	// 视图冻结也随到期解除
	if _, ok := s.overlayFreezePos(); ok {
		t.Fatal("到期后视图不应再冻结")
	}
	s.consumeDeviceFrame(context.Background(), player.DeviceStatus{
		Status: 1, Source: "music", AudioID: "1", Position: 6_000, Duration: 200_000,
	})
	if s.overlayFlagged() {
		t.Fatal("到期后的普通帧应解除闸门")
	}
}

// 新内容接管（startCurrent）解除闸门——设备侧 start_current 同样 overlay_cancel。
func TestStartCurrentClearsOverlay(t *testing.T) {
	op := &overlayPlayer{Player: player.NewNoop()}
	s := newOverlaySession(op)
	s.app.urlFn = func(id int64) (string, int, error) { return "http://up/x.mp3", 1200, nil }
	s.beginOverlay("tts", 0)

	if err := s.startCurrent(context.Background()); err != nil {
		t.Fatalf("startCurrent: %v", err)
	}
	if s.overlayFlagged() {
		t.Fatal("音乐起播应解除覆盖层闸门")
	}
}

// POST /api/tts：正常下发 / 缺 url / 非 http(s) / 未知 speaker。
func TestTTSEndpoint(t *testing.T) {
	op := &overlayPlayer{Player: player.NewNoop()}
	s := newOverlaySession(op)
	app := s.app
	handler := app.Routes()

	do := func(body, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/tts"+query, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// 正常下发（speaker 走 query）
	w := do(`{"url":"https://ha/api/tts_proxy/a.mp3","duration_ms":8000}`, "?speaker=living")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"overlay":true`) {
		t.Fatalf("应 200 + overlay:true，得到 %d %s", w.Code, w.Body.String())
	}
	if !s.overlayActive() {
		t.Fatal("下发后闸门应置位")
	}
	// body 里的 speaker 也认
	s.clearOverlay("test")
	w = do(`{"url":"http://ha/x.mp3","speaker":"living"}`, "")
	if w.Code != 200 {
		t.Fatalf("body speaker 应可用，得到 %d %s", w.Code, w.Body.String())
	}

	// 缺 url / 非法 scheme / 未知 speaker
	if w := do(`{}`, "?speaker=living"); w.Code != 400 {
		t.Fatalf("缺 url 应 400，得到 %d", w.Code)
	}
	if w := do(`{"url":"file:///etc/passwd"}`, "?speaker=living"); w.Code != 400 {
		t.Fatalf("非 http(s) 应 400，得到 %d", w.Code)
	}
	if w := do(`{"url":"http://ha/x.mp3"}`, "?speaker=nope"); w.Code != 400 {
		t.Fatalf("未知 speaker 应 400，得到 %d", w.Code)
	}
	if w := do(`not json`, "?speaker=living"); w.Code != 400 {
		t.Fatalf("非法 JSON 应 400，得到 %d", w.Code)
	}
}

// /api/tts 受访问密码门禁：无凭据 401，?token= 不放行（那是设备状态上报专用）。
func TestTTSEndpointAuth(t *testing.T) {
	a := newAuthTestApp(t)
	rec := authDo(a, "POST", "/api/auth/password", map[string]any{"password": "hunter2!!"}, nil, "")
	if rec.Code != 200 {
		t.Fatalf("设置密码失败：%d %s", rec.Code, rec.Body.String())
	}
	body := map[string]any{"url": "http://ha/x.mp3"}

	// 无凭据 → 401
	assertAuthError(t, authDo(a, "POST", "/api/tts", body, nil, ""), 401, "auth_required")
	// ?token= 只对设备状态端点有效 → /api/tts 仍 401
	assertAuthError(t, authDo(a, "POST", "/api/tts?token=hunter2!!", body, nil, ""), 401, "auth_required")
	// Bearer 放行；noop 音箱 → 501（能力不支持，不是鉴权问题）
	if rec := authDo(a, "POST", "/api/tts", body, nil, "hunter2!!"); rec.Code != 501 {
		t.Fatalf("Bearer 应放行且 noop 报 501，得到 %d %s", rec.Code, rec.Body.String())
	}
}
