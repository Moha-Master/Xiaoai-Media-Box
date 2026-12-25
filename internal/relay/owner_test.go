package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 同一 owner 再次 Start 顶掉旧流、ByOwner 复用活流：直播换线/网易云循环重放
// 不该留下并行的 ffmpeg，也不该重启还在用的转码。
func TestPipelineOwnerReuseAndReplace(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "30", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败：%v %s", err, out)
	}
	httpSrv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer httpSrv.Close()

	p := NewPipeline(PipelineConfig{FFMpeg: ffmpeg, WorkDir: t.TempDir(),
		BaseURL: "http://192.168.1.122:8907", URLPrefix: "sr", Mode: "unbounded",
		SegmentSeconds: 2, WindowSize: 4, AllowPrivate: true, AllowLoopback: true})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	s1, err := p.Start(ctx, "ownerA", httpSrv.URL+"/src.mp4", "unbounded", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s1.Stop()
	if !strings.Contains(s1.Locator, "/sr/") {
		t.Fatalf("locator 应带自定义前缀 /sr/：%q", s1.Locator)
	}
	// 复用：同 owner 再问 ByOwner 是同一条流
	got, ok := p.ByOwner("ownerA")
	if !ok || got.ID != s1.ID {
		t.Fatalf("ByOwner 应复用现有流")
	}
	// 顶掉：同 owner 再 Start，旧流退出、新流就位
	s2, err := p.Start(ctx, "ownerA", httpSrv.URL+"/src.mp4", "unbounded", 0)
	if err != nil {
		t.Fatalf("Start2: %v", err)
	}
	defer s2.Stop()
	if s2.ID == s1.ID {
		t.Fatal("同 owner 重新 Start 应生成新流")
	}
	if _, ok := p.ByOwner("ownerA"); !ok || p.Count() != 1 {
		t.Fatalf("旧流应被顶掉，count=%d", p.Count())
	}
	if _, err := os.Stat(s1.Dir); !os.IsNotExist(err) {
		t.Fatalf("被顶掉的流目录应已清理：%v", err)
	}
	_ = s2.Locator
}

// 回归（2026-12-25 直播事故）：ffmpeg 的生命周期不得绑调用方 ctx。
// Start 返回后调用方 cancel / WithTimeout 到期，转码必须仍在跑——
// 旧实现里 relayLive 的 defer cancel 会把刚就绪的 ffmpeg 立刻杀掉，
// 设备拿到指向死流的 locator（signal: killed）。
func TestStreamSurvivesCallerCtxCancel(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=22050",
		"-t", "120", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试视频失败：%v %s", err, out)
	}
	httpSrv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer httpSrv.Close()

	p := NewPipeline(PipelineConfig{FFMpeg: ffmpeg, WorkDir: t.TempDir(),
		BaseURL: "http://127.0.0.1:8907", Mode: "unbounded",
		SegmentSeconds: 2, WindowSize: 4, AllowPrivate: true, AllowLoopback: true})

	// 模拟 relayLive / relaySong：短超时 ctx + defer cancel。
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	s, err := p.Start(ctx, "speakerX", httpSrv.URL+"/src.mp4", "unbounded", 0)
	if err != nil {
		cancel()
		t.Fatalf("Start: %v", err)
	}
	cancel() // Start 已返回，调用方立即放弃 ctx——旧行为在这一刻杀掉 ffmpeg
	if !s.Running() {
		t.Fatal("Start 返回并 cancel 调用方 ctx 后，转码应仍在运行")
	}
	// 再给它一点时间：确认不是「等下一拍才死」。
	time.Sleep(1500 * time.Millisecond)
	if !s.Running() {
		s.mu.Lock()
		de := s.doneErr
		s.mu.Unlock()
		t.Fatalf("cancel 调用方 ctx 1.5s 后转码仍应存活（doneErr=%v）", de)
	}
	// 设备能取到分片（playlist 有内容）。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/dm/"+s.ID+"/index.m3u8", nil)
	p.ServeFile(rec, req, s.ID, "index.m3u8")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "#EXTINF") {
		t.Fatalf("取消调用方 ctx 后分片应可取：code=%d body=%q", rec.Code, rec.Body.String())
	}
	// 显式 Stop 才是结束转码的唯一路径。
	s.Stop()
	if s.Running() {
		t.Fatal("Stop 后转码应已结束")
	}
}

// PrefixFor 按 owner 区分 locator 前缀：DLNA（12 位 hex 音箱 id）走 /dm/，
// 直播（频道 Key#线路）与网易云（纯数字 song id）走 /sr/。
func TestPrefixFor(t *testing.T) {
	cases := []struct{ owner, want string }{
		{"96969ab08602", "dm"}, // 12 位 hex（音箱 id）
		{"b3e9e9dfded2", "dm"}, // 12 位 hex
		{"CCTV1综合#0", "sr"},    // 直播 owner 含中文与 #
		{"3460352284", "sr"},   // 网易云 song id（纯数字，≠12 位）
		{"1234567890", "sr"},   // 纯数字但不足 12 位
	}
	for _, c := range cases {
		if got := PrefixForOwner(c.owner); got != c.want {
			t.Errorf("relayPrefixFor(%q)=%q want %q", c.owner, got, c.want)
		}
	}
}
