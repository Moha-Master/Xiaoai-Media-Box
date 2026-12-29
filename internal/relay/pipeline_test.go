package relay

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafeIP(t *testing.T) {
	cases := []struct {
		ip      string
		private bool
		want    bool
	}{
		{"127.0.0.1", false, false},
		{"169.254.169.254", true, false}, // 云元数据：即使允许私网也必须挡
		{"192.168.1.1", false, false},
		{"192.168.1.1", true, true},
		{"10.0.0.1", true, true},
		{"100.64.0.1", true, false}, // CGNAT
		{"8.8.8.8", false, true},
		{"::1", false, false},
		{"fe80::1", true, false},
	}
	for _, c := range cases {
		if got := safeIP(net.ParseIP(c.ip), c.private, false); got != c.want {
			t.Errorf("safeIP(%s,private=%v)=%v want %v", c.ip, c.private, got, c.want)
		}
	}
}

// TestPipelineHLSTranscode 用本地音视频文件验证：输出 audio-only HLS、
// 分片可用、playlist 可被 HTTP  serve。这是 M0 的核心假设回归。
func TestPipelineHLSTranscode(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败：%v %s", err, out)
	}
	httpSrv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer httpSrv.Close()

	p := NewPipeline(PipelineConfig{FFMpeg: ffmpeg, WorkDir: t.TempDir(),
		BaseURL: "http://127.0.0.1:8907", Mode: "bounded", MaxSeconds: 30,
		SegmentSeconds: 2, WindowSize: 4, AllowPrivate: true, AllowLoopback: true})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, err := p.Start(ctx, "speaker1", httpSrv.URL+"/src.mp4", "bounded", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Stop()
	if !strings.HasSuffix(s.Locator, "/dm/"+s.ID+"/index.m3u8") {
		t.Fatalf("locator=%q", s.Locator)
	}
	body, err := os.ReadFile(filepath.Join(s.Dir, "index.m3u8"))
	if err != nil || !strings.Contains(string(body), "seg-000000.ts") {
		t.Fatalf("playlist 异常：%v %s", err, body)
	}
	// 用真实 HTTP 请求走一遍 ServeFile（含 Range）。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/dm/"+s.ID+"/index.m3u8", nil)
	p.ServeFile(rec, req, s.ID, "index.m3u8")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "#EXTM3U") {
		t.Fatalf("ServeFile code=%d body=%q", rec.Code, rec.Body.String())
	}
	if n := p.Count(); n != 1 {
		t.Fatalf("pipeline count=%d", n)
	}
	p.StopOwner("speaker1")
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
		t.Fatalf("停止后临时目录还在：%v", err)
	}
}

func TestParsePlaylistLocateSegment(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n" +
		"#EXTINF:6.0,\nseg-000000.ts\n#EXTINF:6.0,\nseg-000001.ts\n" +
		"#EXTINF:5.5,\nseg-000002.ts\n#EXT-X-ENDLIST\n"
	head, segs, endlist := parsePlaylist([]byte(playlist))
	if len(head) != 3 || head[0] != "#EXTM3U" || head[2] != "#EXT-X-TARGETDURATION:6" {
		t.Fatalf("head = %v", head)
	}
	if !endlist || len(segs) != 3 {
		t.Fatalf("endlist=%v segs=%v", endlist, segs)
	}
	if segs[2].Name != "seg-000002.ts" || segs[2].Dur != 5.5 {
		t.Fatalf("segs[2] = %+v", segs[2])
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(playlist), 0600); err != nil {
		t.Fatal(err)
	}
	st := &Stream{Dir: dir}
	cases := []struct {
		target  time.Duration
		wantSeg int
		wantOff int
		wantOK  bool
	}{
		{0, 0, 0, true},
		{6 * time.Second, 1, 6000, true},
		{11900 * time.Millisecond, 1, 6000, true},
		{12 * time.Second, 2, 12000, true},
		{17400 * time.Millisecond, 2, 12000, true},
		{17500 * time.Millisecond, 0, 0, false}, // 恰好 EOF：没有分片包含它
		{18 * time.Second, 0, 0, false},         // 超出已转范围（总覆盖 17.5s）
		{-time.Second, 0, 0, true},              // 负目标钳到首片
	}
	for _, c := range cases {
		seg, off, ok := st.LocateSegment(c.target)
		if ok != c.wantOK || (ok && (seg != c.wantSeg || off != c.wantOff)) {
			t.Errorf("LocateSegment(%v) = (%d,%d,%v)，want (%d,%d,%v)",
				c.target, seg, off, ok, c.wantSeg, c.wantOff, c.wantOK)
		}
	}
}

func TestServeFileFromView(t *testing.T) {
	dir := t.TempDir()
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n" +
		"#EXTINF:6.0,\nseg-000000.ts\n#EXTINF:6.0,\nseg-000001.ts\n" +
		"#EXTINF:6.0,\nseg-000002.ts\n#EXTINF:6.0,\nseg-000003.ts\n"
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(playlist), 0600); err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(PipelineConfig{WorkDir: t.TempDir(), BaseURL: "http://x"})
	p.streams["abc"] = &Stream{ID: "abc", Dir: dir}

	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		p.ServeFile(w, httptest.NewRequest("GET", target, nil), "abc", "index.m3u8")
		return w
	}

	// ?from=2：只剩第 2 片起的条目，头部标签保留，无 ENDLIST（还没转完）
	w := get("/dm/abc/index.m3u8?from=2")
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "seg-000002.ts") || !strings.Contains(body, "seg-000003.ts") {
		t.Fatalf("from=2 body = %q", body)
	}
	if strings.Contains(body, "seg-000001.ts") || strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Fatalf("from=2 不应包含旧分片/ENDLIST：%q", body)
	}
	if !strings.Contains(body, "#EXT-X-TARGETDURATION:6") {
		t.Fatalf("头部标签应保留：%q", body)
	}

	// 不带 from：原样服务（含全部分片）
	w = get("/dm/abc/index.m3u8")
	if !strings.Contains(w.Body.String(), "seg-000000.ts") {
		t.Fatalf("无 from 应服务原 playlist：%q", w.Body.String())
	}

	// 越界 / 非法 from：404
	if w := get("/dm/abc/index.m3u8?from=99"); w.Code != 404 {
		t.Errorf("from=99 应 404，got %d", w.Code)
	}
	if w := get("/dm/abc/index.m3u8?from=x"); w.Code != 404 {
		t.Errorf("from=x 应 404，got %d", w.Code)
	}
}

// TestPipelineLivePlaylistShape 是 2026-12-27/28 直播崩溃事故的回归：
// 设备 VLC 2.2 对「VERSION:6（independent_segments）+ 滚动窗口」的处理会走到
// INT32_MAX 相关运算后 SIGSEGV；MEDIA-SEQUENCE 长时间不滚又让它播完初始窗口后
// 拿不到新分片而卡死。无界流的 playlist 必须：VERSION:3、无 INDEPENDENT-SEGMENTS、
// 窗口被钳到 liveWindowMax（sequence 尽快滚动）、temp_file 原子写。
func TestPipelineLivePlaylistShape(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.m3u8")
	// 上游做成一个真实可读的 HLS（ffmpeg 起一路本地转码再 serve 太重；
	// 直接生成 media playlist 文件，分片用相对路径指向同目录生成的 ts）
	segSrc := filepath.Join(dir, "seg.ts")
	out := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "20", "-c:a", "aac", "-f", "mpegts", segSrc)
	if o, err := out.CombinedOutput(); err != nil {
		t.Fatalf("生成分片失败：%v %s", err, o)
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := 0; i < 3; i++ {
		b.WriteString("#EXTINF:6.0,\nseg.ts\n")
	}
	if err := os.WriteFile(src, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer httpSrv.Close()

	p := NewPipeline(PipelineConfig{FFMpeg: ffmpeg, WorkDir: t.TempDir(),
		BaseURL: "http://127.0.0.1:8907", Mode: "auto",
		SegmentSeconds: 2, WindowSize: 20, AllowPrivate: true, AllowLoopback: true})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, err := p.Start(ctx, "live-owner", httpSrv.URL+"/src.m3u8", "unbounded", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Stop()
	body, err := os.ReadFile(filepath.Join(s.Dir, "index.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	txt := string(body)
	if strings.Contains(txt, "#EXT-X-INDEPENDENT-SEGMENTS") {
		t.Fatalf("无界流 playlist 不应含 INDEPENDENT-SEGMENTS（VLC 2.2 崩溃触发器）：%q", txt)
	}
	if !strings.Contains(txt, "#EXT-X-VERSION:3") {
		t.Fatalf("应为 VERSION:3：%q", txt)
	}
}
