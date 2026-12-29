package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/live"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/relay"
)

// relayTestApp 起一个真实 ffmpeg 的中继管线（ffmpeg 不存在则跳过）。
func relayTestApp(t *testing.T) *App {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	a := &App{cfg: config.Config{Window: 5}}
	a.relayP = relay.NewPipeline(relay.PipelineConfig{
		FFMpeg: ffmpeg, WorkDir: t.TempDir(),
		BaseURL: "http://127.0.0.1:8907", URLPrefix: "sr", Mode: "auto",
		SegmentSeconds: 2, WindowSize: 4, AllowPrivate: true, AllowLoopback: true,
	})
	t.Cleanup(a.relayP.Close)
	return a
}

// relayTestLiveApp 在 relayTestApp 基础上配置直播订阅（m3u 是订阅源内容）。
func relayTestLiveApp(t *testing.T, m3u string) (*App, *live.Channel) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(m3u))
	}))
	t.Cleanup(srv.Close)
	a := relayTestApp(t)
	a.liveSvc = live.NewService([]live.Subscription{{Name: "测试源", URL: srv.URL + "/sub.m3u"}})
	if err := a.liveSvc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a, a.liveSvc.Snapshot().Channels()[0]
}

// 中继模式下 StartLive/ResumeLive/live-sources 只下发确定性 /sr/ locator，
// 绝不携带源站直连 URL（中继的意义就是不暴露源站、不依赖设备直连能力）。
func TestLiveStartAllRelayLocators(t *testing.T) {
	a, ch := relayTestLiveApp(t,
		"#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1.m3u8\n"+
			"#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1-b.m3u8\n")
	if a.cfg.PublicBase == "" {
		a.cfg.PublicBase = "https://music.example.com"
	}
	s := newSessionForRelay(t, a)
	if err := s.StartLive(context.Background(), ch, 1); err != nil {
		t.Fatal(err)
	}
	sources := s.player.(*livePlayer).liveSources[0]
	if len(sources) != 2 {
		t.Fatalf("应下发整组线路：%v", sources)
	}
	for i, u := range sources {
		if !strings.HasPrefix(u, a.cfg.PublicBase+"/sr/") || !strings.HasSuffix(u, "/index.m3u8") {
			t.Fatalf("线路 %d 应是确定性 locator：%q", i, u)
		}
		if strings.Contains(u, "https://x/") {
			t.Fatalf("locator 里混进了源站直连 URL：%q", u)
		}
	}
	// owner 形状 = Key#线路，路径可还原（locator 里的 %23 经 mux PathValue 解码）
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sr/{id}/{file}", func(w http.ResponseWriter, r *http.Request) {
		got, _ := relayOwnerFromPath(r.PathValue("id"))
		// 每条线路的 owner 后缀应与它的下标一致
		want := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/sr/"), "/"), "/index.m3u8")
		if got != want {
			t.Errorf("owner 编码应可逆：%q 解码为 %q", r.URL.Path, got)
		}
	})
	for _, u := range sources {
		path := strings.TrimPrefix(u, a.cfg.PublicBase)
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	// 起播 URL 是指定线路（线路 1）
	if got := s.player.(*livePlayer).plays[0]; got != sources[1] {
		t.Fatalf("起播应为指定线路：%q != %q", got, sources[1])
	}
}

// ResumeLive 同样走确定性 locator（旧实现发源站直连 URL，绕过了中继）。
func TestLiveResumeUsesRelayLocators(t *testing.T) {
	a, ch := relayTestLiveApp(t,
		"#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1.m3u8\n"+
			"#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1-b.m3u8\n")
	a.cfg.PublicBase = "https://music.example.com"
	s := newSessionForRelay(t, a)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	lp := s.player.(*livePlayer)
	lp.mu.Lock()
	lp.plays, lp.liveSources = nil, nil
	lp.mu.Unlock()
	if err := s.ResumeLive(context.Background()); err != nil {
		t.Fatal(err)
	}
	lp.mu.Lock()
	defer lp.mu.Unlock()
	if len(lp.plays) != 1 || !strings.HasPrefix(lp.plays[0], a.cfg.PublicBase+"/sr/") {
		t.Fatalf("恢复直播应下发中继 locator：%v", lp.plays)
	}
	for _, u := range lp.liveSources[0] {
		if strings.Contains(u, "https://x/") {
			t.Fatalf("恢复时混进了直连 URL：%v", lp.liveSources[0])
		}
	}
}

// 设备换线拉取端点同样只回 locator。
func TestDeviceLiveSourcesReturnsRelayLocators(t *testing.T) {
	a, ch := relayTestLiveApp(t,
		"#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1.m3u8\n"+
			"#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1-b.m3u8\n")
	a.cfg.PublicBase = "https://music.example.com"
	s := newSessionForRelay(t, a)
	if err := s.StartLive(context.Background(), ch, 0); err != nil {
		t.Fatal(err)
	}
	a.sessions = map[string]*Session{"sp": s}
	a.order = []string{"sp"}
	req := httptest.NewRequest("GET", "/api/device/live-sources?speaker=sp&key="+ch.Key, nil)
	rec := httptest.NewRecorder()
	a.hDeviceLiveSources(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Lines []string `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for i, u := range out.Lines {
		if !strings.HasPrefix(u, a.cfg.PublicBase+"/sr/") {
			t.Fatalf("线路 %d 应是 locator：%q", i, u)
		}
	}
}

// 核心：确定性 locator 的惰性起流。设备拿着旧 locator（订阅刷新过 N 轮）来取
// playlist，服务端按当前订阅快照现解析源站 URL 起转码——上游换址不需要设备知道。
func TestRelayLiveLazyStart(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusGone) // 旧源站 URL 已失效
	}))
	defer upstream.Close()

	var current string                // 当前有效的源站 URL（模拟订阅刷新轮换地址）
	current = upstream.URL + "/x.mp4" // 初始快照指向「已失效」的地址
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV1\n" + current + "\n"))
	}))
	defer srv.Close()

	a := relayTestApp(t)
	a.cfg.PublicBase = "http://127.0.0.1:8907"
	a.liveSvc = live.NewService([]live.Subscription{{Name: "测试源", URL: srv.URL + "/sub.m3u"}})
	if err := a.liveSvc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ch := a.liveSvc.Snapshot().Channels()[0]

	// 生成一段真实可转码的媒体，指向它
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	mp4 := filepath.Join(dir, "src.mp4")
	cmd := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "30", "-c:a", "aac", mp4)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试音频失败：%v %s", err, out)
	}
	media := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer media.Close()
	current = media.URL + "/src.mp4" // 新地址生效
	// 先把订阅快照刷成「新地址」，再模拟设备拿着起播时刻下发的旧 locator 来取流
	// ——这正是生产里订阅刷新后的真实时序。
	if err := a.liveSvc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ch = a.liveSvc.Snapshot().Channels()[0]

	owner := liveRelayOwner(ch.Key, 0)
	loc := a.relayLocatorOf(owner)
	// 设备请求 playlist：此刻才解析上游并惰性起 ffmpeg（走 mux 取 PathValue，
	// 与生产路径一致）
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sr/{id}/{file}", a.hRelayLive)
	req := httptest.NewRequest("GET", strings.TrimPrefix(loc, a.cfg.PublicBase), nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("惰性起流失败：code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "#EXTINF") {
		t.Fatalf("playlist 应有分片：%q", rec.Body.String())
	}
	// 分片经同一 owner 路径可取（相对路径解析在 owner 下）
	st, ok := a.relayP.ByOwner(owner)
	if !ok {
		t.Fatal("owner 应已注册活流")
	}
	defer st.Stop()
	segRec := httptest.NewRecorder()
	body := rec.Body.String()
	seg := body[strings.Index(body, "seg-"):]
	seg = seg[:strings.IndexByte(seg, '\n')]
	segReq := httptest.NewRequest("GET", "/sr/"+url.PathEscape(owner)+"/"+seg, nil)
	mux.ServeHTTP(segRec, segReq)
	if segRec.Code != 200 {
		t.Fatalf("分片应经 owner 路径伺服：code=%d", segRec.Code)
	}
}

// owner 编码往返：mux PathValue 已解码（%23 → #），分片请求与 playlist 请求
// 到达 handler 时 owner 形状一致。
func TestRelayOwnerRoundTrip(t *testing.T) {
	cases := []string{"1738256117351176192#0", "3460352284", "96969ab08602"}
	for _, owner := range cases {
		// 模拟 mux 解码后的 PathValue
		req := httptest.NewRequest("GET", "/sr/"+url.PathEscape(owner)+"/index.m3u8", nil)
		mux := http.NewServeMux()
		var got string
		var ok bool
		mux.HandleFunc("GET /sr/{id}/{file}", func(w http.ResponseWriter, r *http.Request) {
			got, ok = relayOwnerFromPath(r.PathValue("id"))
		})
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if !ok || got != owner {
			t.Fatalf("owner %q 往返失败：%q ok=%v", owner, got, ok)
		}
	}
	// 非法形状直接拒绝
	if _, ok := relayOwnerFromPath(".."); ok {
		t.Fatal(".. 应被拒绝")
	}
	if _, ok := relayOwnerFromPath("a/b"); ok {
		t.Fatal("含斜杠应被拒绝")
	}
}

// resolveRelayOwner：数字 → 网易云（bounded/auto），Key#N → 直播线路（unbounded）。
func TestResolveRelayOwner(t *testing.T) {
	a, ch := relayTestLiveApp(t,
		"#EXTM3U\n#EXTINF:-1 group-title=\"央视\",CCTV1\nhttps://x/cctv1.m3u8\n")
	uri, mode, err := a.resolveRelayOwner(liveRelayOwner(ch.Key, 0))
	if err != nil || uri != "https://x/cctv1.m3u8" || mode != "unbounded" {
		t.Fatalf("直播 owner 解析不符：%q %q %v", uri, mode, err)
	}
	if _, _, err := a.resolveRelayOwner(liveRelayOwner(ch.Key, 5)); err == nil {
		t.Fatal("越界线路应报错")
	}
	if _, _, err := a.resolveRelayOwner("no-hash"); err == nil {
		t.Fatal("无 # 的非数字 owner 应报错")
	}
}
