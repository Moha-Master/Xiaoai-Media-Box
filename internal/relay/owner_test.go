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
