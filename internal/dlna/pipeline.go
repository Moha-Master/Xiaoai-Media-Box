// Package dlna 把 xiaoai-mb 变成 DLNA/UPnP MediaRenderer。
//
// 负责两件事：
//   - 媒体面：把控制点给的直接 URL 用 ffmpeg 转成 audio-only HLS 短分片，
//     服务端只把 LAN 上稳定的 locator 交给音箱，避免设备解封装 321MB 单 MP4
//     时 RSS 暴涨被 OOM（2026-12-21 实机结论，见 device/mediaplayer-shell/README.md）。
//   - 控制面：SSDP 发现 + AVTransport/RenderingControl/ConnectionManager SOAP。
//
// 所有端点只接受 LAN 来源的请求；经反代过来的 loopback 请求一律拒绝。
package dlna

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Mode 决定 HLS  playlist 是否有终点。
type Mode string

const (
	ModeBounded   Mode = "bounded"   // 有限长：-t maxSeconds，playlist 不滚动，播完即止
	ModeUnbounded Mode = "unbounded" // 无限长：滚动窗口 + delete_segments（直播型投屏）
)

// Stream 是一次投屏对应的转码管线。
type Stream struct {
	ID      string
	Speaker string
	URI     string // 控制点给的原始 URI（可能带签名，绝不能进日志）
	Mode    Mode
	Locator string // http://<lan-ip>:<port>/dm/<id>/index.m3u8
	Dir     string

	// probedMs 是 ffprobe 探测出的流时长（毫秒），由异步探测协程写入
	// （0 = 未探出）。控制点的 DIDL 元数据经常不带 duration（B站实测），
	// 其它渲染器靠自行探测；探测不阻塞起播，见 Start。
	probedMs atomic.Int64
	// probeCancel 取消在飞的探测协程：流被替换/停止时探测不该继续打 CDN
	// （并发探测挤同一个签名 URL 会互相拖慢，B站实测全部超时）。
	probeCancel context.CancelFunc

	mu       sync.Mutex
	cmd      *exec.Cmd
	done     chan struct{}
	doneErr  error
	started  time.Time
	offsetMs int
}

func (s *Stream) StartedAt() time.Time { return s.started }

// ProbedDuration 返回 ffprobe 探测出的流时长；0 = 未探出或探测失败。
// 探测是异步的：起播后几秒才可用，GetPositionInfo 的每秒轮询会自然捡到。
func (s *Stream) ProbedDuration() time.Duration {
	if s == nil {
		return 0
	}
	return time.Duration(s.probedMs.Load()) * time.Millisecond
}

func (s *Stream) Running() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// PipelineConfig 是转码管线的运行参数（已由 config.DLNAConfig 归一化）。
type PipelineConfig struct {
	FFMpeg string
	// FFProbe 缺省 = 从 FFMpeg 路径推导（同目录 ffprobe），再缺省 = PATH 里的 ffprobe。
	FFProbe        string
	WorkDir        string
	BaseURL        string // locators 的 http://<lan-ip>:<port>
	Mode           string
	MaxSeconds     int
	SegmentSeconds int
	WindowSize     int
	AllowPrivate   bool
	// AllowLoopback 仅供单测使用（测试 HTTP server 绑 127.0.0.1）；生产恒 false。
	AllowLoopback bool
	// OnBoundedTruncated：有界流的 ffmpeg 干净退出、但 playlist 覆盖远小于
	// 探测时长时回调（上游 CDN 提前掐断长连接，B站实测）。参数：音箱、流 id、
	// 起点 offset（ms）、playlist 覆盖（ms）。由 app 层决定是否断点续转。
	OnBoundedTruncated func(speaker, streamID string, offsetMs, coverageMs int)
}

// Pipeline 管理所有正在跑的转码。
type Pipeline struct {
	cfg PipelineConfig

	mu      sync.Mutex
	streams map[string]*Stream
	// probedByURI 按上游 URI 缓存探测出的时长：seek/断点续转复用同一内容时
	// 不再重新探测（并发探测会被 CDN 限速，实测全部超时被杀），分母也不会
	// 随「哪条流活着」闪烁。probedOrder 做 FIFO 淘汰（上限 8 条）。
	probedByURI map[string]time.Duration
	probedOrder []string
}

func NewPipeline(cfg PipelineConfig) *Pipeline {
	return &Pipeline{cfg: cfg, streams: make(map[string]*Stream),
		probedByURI: make(map[string]time.Duration)}
}

// cacheProbed 记录探测结果并做 FIFO 淘汰。
func (p *Pipeline) cacheProbed(uri string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.probedByURI[uri]; !ok {
		p.probedOrder = append(p.probedOrder, uri)
	}
	p.probedByURI[uri] = d
	for len(p.probedOrder) > 8 {
		old := p.probedOrder[0]
		p.probedOrder = p.probedOrder[1:]
		delete(p.probedByURI, old)
	}
}

func (p *Pipeline) cachedProbed(uri string) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.probedByURI[uri]
	return d, ok
}

var streamFileRE = regexp.MustCompile(`^(index\.m3u8|seg-\d+\.ts)$`)

// probeDuration 用 ffprobe 探测流时长（秒）。VOD（mp4/m4s/HLS-VOD）能拿到；
// 直播流（HLS 无 END 标签）拿不到或超时，返回 0。
// 20s 超时：B站 CDN 实测要 ~8s 才回（5s 会全部被杀），且探测是异步的，
// 超时只推迟时长显示、不阻塞起播。
func probeDuration(ctx context.Context, ffprobe, rawURI string) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// 注意：不要加 UA/Referer——B站 tvproj 签名 URL 收到浏览器头会直接断连
	// （实测 End of file）；ffmpeg 读同一条 URL 也不发任何头，ffprobe 保持一致。
	cmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "csv=p=0",
		rawURI)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		log.Printf("[dlna] ffprobe 失败（%s）：%v stderr=%s", ffprobe, err, strings.TrimSpace(stderr.String()))
		return 0
	}
	trimmed := strings.TrimSpace(string(out))
	sec, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || sec <= 0 || sec != sec { // NaN
		log.Printf("[dlna] ffprobe 无有效时长：out=%q err=%v", trimmed, err)
		return 0
	}
	return time.Duration(sec * float64(time.Second))
}

func deriveFFProbe(ffmpeg string) string {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	dir := filepath.Dir(ffmpeg)
	if dir != "." && dir != "/" {
		cand := filepath.Join(dir, "ffprobe")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "ffprobe"
}

// Start 校验上游、启动 ffmpeg、等第一个分片就绪后返回。
//
// 关键：**绝不让设备拿到原始 URL**。音箱只拿本服务的 locator。
func (p *Pipeline) Start(ctx context.Context, speaker, rawURI, modeOverride string, offsetMs int) (*Stream, error) {
	finalURI, err := p.resolveUpstream(ctx, rawURI)
	if err != nil {
		return nil, err
	}
	ffprobe := p.cfg.FFProbe
	if ffprobe == "" {
		ffprobe = deriveFFProbe(p.cfg.FFMpeg)
	}
	mode := p.decideMode(rawURI, modeOverride)
	if offsetMs < 0 {
		offsetMs = 0
	}

	id, err := randomID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(p.cfg.WorkDir, "dlna", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("建转码目录失败：%w", err)
	}

	seg := p.cfg.SegmentSeconds
	if seg <= 0 {
		seg = 6
	}
	window := p.cfg.WindowSize
	if window <= 0 {
		window = 20
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "warning", "-y"}
	u, _ := url.Parse(finalURI)
	if u != nil && (u.Scheme == "http" || u.Scheme == "https") && mode == ModeUnbounded {
		args = append(args, "-reconnect", "1", "-reconnect_streamed", "1",
			"-reconnect_delay_max", "5")
	}
	if offsetMs > 0 {
		args = append(args, "-ss", strconv.FormatFloat(float64(offsetMs)/1000, 'f', 3, 64))
	}
	args = append(args, "-i", finalURI, "-map", "0:a:0?", "-vn", "-sn", "-dn",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "44100",
		"-f", "hls", "-hls_time", strconv.Itoa(seg))
	if mode == ModeBounded {
		// 有界 = 有限文件：ffmpeg 到 EOF 自然停，-t 只是 runaway 保险丝
		// （防被误判成有界的无限流跑飞），缺省 24h。旧缺省 1800 会把
		// 99 分钟的视频砍成 30 分钟（B站实测）；时长显示靠异步 ffprobe 探测。
		max := p.cfg.MaxSeconds
		if max <= 0 {
			max = 86400
		}
		if offsetMs > 0 {
			max += offsetMs / 1000
		}
		args = append(args, "-t", strconv.Itoa(max), "-hls_list_size", "0")
	} else {
		args = append(args, "-hls_list_size", strconv.Itoa(window),
			"-hls_flags", "delete_segments+independent_segments+atomic_writing")
	}
	args = append(args, "-hls_segment_filename", filepath.Join(dir, "seg-%06d.ts"),
		filepath.Join(dir, "index.m3u8"))

	cmd := exec.CommandContext(ctx, p.cfg.FFMpeg, args...)
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("启动 ffmpeg 失败：%w", err)
	}
	s := &Stream{
		ID: id, Speaker: speaker, URI: rawURI, Mode: mode,
		Locator: strings.TrimRight(p.cfg.BaseURL, "/") + "/dm/" + id + "/index.m3u8",
		Dir:     dir, cmd: cmd, done: make(chan struct{}), started: time.Now(), offsetMs: offsetMs,
	}
	// 时长探测异步跑：同步等它会把 SetAVTransportURI/Seek 拖到 15~25s
	// （B站 CDN 实测 ~8s），控制点会超时、拖动显得无效。探测完成后写
	// probedMs；它同时是「截断检测」的基准（见 done handler）。
	// 同一 URI 已探过就直接继承：seek/断点续转不再打 CDN，分母不闪烁。
	if d, ok := p.cachedProbed(rawURI); ok && d > 0 {
		s.probedMs.Store(int64(d / time.Millisecond))
	} else {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		s.mu.Lock()
		s.probeCancel = cancel
		s.mu.Unlock()
		go func() {
			defer cancel()
			if d := probeDuration(pctx, ffprobe, finalURI); d > 0 {
				s.probedMs.Store(int64(d / time.Millisecond))
				p.cacheProbed(rawURI, d)
				log.Printf("[dlna] ffprobe 探测时长：%v（%s）", d, speaker)
			}
		}()
	}
	go func() {
		err := cmd.Wait()
		s.mu.Lock()
		s.doneErr = err
		s.mu.Unlock()
		close(s.done)
		// 正常播完/异常退出后别把分片目录永久留在盘上：给设备 2 分钟把
		// 缓冲里的分片播完，之后由这里收尾（提前 Stop 会删除目录，幂等）。
		time.AfterFunc(2*time.Minute, func() { p.Stop(id) })
		if err != nil && !errors.Is(err, context.Canceled) {
			// stderr 里可能出现上游 URL：只打前 200 字节且剥掉 query，避免签名泄露。
			log.Printf("[dlna/%s] ffmpeg 退出：%v（%s）", shortSpeaker(speaker), err,
				sanitizeLog(stderr.String()))
		} else if err == nil && s.Mode == ModeBounded && p.cfg.OnBoundedTruncated != nil {
			// 干净退出但 playlist 覆盖远小于探测时长 = 上游提前掐断
			// （B站 CDN 会掐长连接，ffmpeg 把截断当 EOF 正常收尾）。
			// 探测失败（exp=0）时无从判断，不续转；真播完（覆盖≈期望）也不续。
			if exp := s.ProbedDuration(); exp > 0 {
				expSec := int(exp.Seconds()) - s.offsetMs/1000
				covSec := playlistSeconds(dir)
				if expSec > 60 && covSec < expSec-30 {
					log.Printf("[dlna/%s] 转码被上游提前截断：playlist %ds < 期望 %ds，请求断点续转",
						shortSpeaker(speaker), covSec, expSec)
					p.cfg.OnBoundedTruncated(speaker, id, s.offsetMs, covSec*1000)
				}
			}
		}
	}()

	// 第一个分片出来才算可用：否则设备拿到空 playlist 会直接判起播失败。
	deadline := time.Now().Add(30 * time.Second)
	for {
		if readyForPlay(dir) {
			break
		}
		select {
		case <-s.done:
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("ffmpeg 未能生成音频分片：%s", sanitizeLog(stderr.String()))
		case <-ctx.Done():
			s.Stop()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			s.Stop()
			return nil, fmt.Errorf("等待音频分片超时（30s）")
		}
	}

	p.mu.Lock()
	old := p.streams[id]
	p.streams[id] = s
	p.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	log.Printf("[dlna/%s] 转码已就绪：%s 分片=%ds 缓冲=%d", speaker, mode, seg, window)
	return s, nil
}

func (p *Pipeline) decideMode(rawURI, override string) Mode {
	switch strings.ToLower(override) {
	case "bounded":
		return ModeBounded
	case "unbounded":
		return ModeUnbounded
	}
	lower := strings.ToLower(rawURI)
	if strings.Contains(lower, ".m3u8") || strings.Contains(lower, ".ts?") || strings.HasSuffix(lower, ".ts") {
		return ModeUnbounded
	}
	return ModeBounded
}

// ServeFile 把 HLS playlist / 分片交给设备。Range 由 http.ServeFile 处理
// （与 /s/<id> 的 proxyStream 同一套语义）。
func (p *Pipeline) ServeFile(w http.ResponseWriter, r *http.Request, id, file string) {
	if !streamFileRE.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	p.mu.Lock()
	s := p.streams[id]
	p.mu.Unlock()
	if s == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	isM3u8 := strings.HasSuffix(file, ".m3u8")
	w.Header().Set("Content-Type", map[bool]string{true: "application/vnd.apple.mpegurl", false: "video/mp2t"}[isM3u8])
	// instant seek 视图：?from=N 只列出第 N 个分片起的条目。转码管线继续
	// 在后台写分片，设备每几秒重拉 playlist 就会跟着增长；转完出现 ENDLIST。
	if isM3u8 && r.URL.Query().Get("from") != "" {
		n, err := strconv.Atoi(r.URL.Query().Get("from"))
		if err != nil || n < 0 {
			http.NotFound(w, r)
			return
		}
		b, err := os.ReadFile(filepath.Join(s.Dir, file))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		head, segs, endlist := parsePlaylist(b)
		if n >= len(segs) {
			http.NotFound(w, r)
			return
		}
		var buf strings.Builder
		for _, h := range head {
			buf.WriteString(h)
			buf.WriteString("\n")
		}
		for _, sg := range segs[n:] {
			fmt.Fprintf(&buf, "#EXTINF:%.6f,\n%s\n", sg.Dur, sg.Name)
		}
		if endlist {
			buf.WriteString("#EXT-X-ENDLIST\n")
		}
		_, _ = w.Write([]byte(buf.String()))
		return
	}
	path := filepath.Join(s.Dir, file)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}

// Stop 结束一条转码并删掉它的临时文件。可重复调用。
func (s *Stream) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cmd := s.cmd
	if s.probeCancel != nil {
		s.probeCancel()
		s.probeCancel = nil
	}
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	}
	_ = os.RemoveAll(s.Dir)
}

// StopSpeaker 停掉某台音箱的所有转码（切换来源、停播、音箱被删时调用）。
func (p *Pipeline) StopSpeaker(speaker string) {
	p.mu.Lock()
	var ids []string
	for id, s := range p.streams {
		if s.Speaker == speaker {
			ids = append(ids, id)
		}
	}
	p.mu.Unlock()
	for _, id := range ids {
		p.Stop(id)
	}
}

func (p *Pipeline) Stop(id string) {
	p.mu.Lock()
	s := p.streams[id]
	delete(p.streams, id)
	p.mu.Unlock()
	if s != nil {
		s.Stop()
	}
}

func (p *Pipeline) Close() {
	p.mu.Lock()
	all := make([]*Stream, 0, len(p.streams))
	for _, s := range p.streams {
		all = append(all, s)
	}
	p.streams = make(map[string]*Stream)
	p.mu.Unlock()
	for _, s := range all {
		s.Stop()
	}
}

// Count 返回当前转码数（管理页/调试用）。
func (p *Pipeline) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.streams)
}

// hlsSegment 是 playlist 里的一项：分片文件名 + 时长（秒）。
type hlsSegment struct {
	Name string
	Dur  float64
}

// parsePlaylist 解析 ffmpeg 生成的 HLS playlist。容忍半行（ffmpeg 边写边被读）。
// head = 第一条 #EXTINF 之前的标签行（#EXTM3U/#EXT-X-VERSION/#EXT-X-TARGETDURATION，
// 重写视图时原样带过）；segs = 分片列表；endlist = 是否已写完。
func parsePlaylist(b []byte) (head []string, segs []hlsSegment, endlist bool) {
	lines := strings.Split(string(b), "\n")
	i := 0
	for ; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], "\r")
		if strings.HasPrefix(l, "#EXTINF:") {
			break
		}
		if l != "" {
			head = append(head, l)
		}
	}
	var pending float64
	have := false
	for ; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], "\r")
		switch {
		case strings.HasPrefix(l, "#EXTINF:"):
			// 标准格式是 "#EXTINF:<时长>[,<标题>]"：时长 token 可能带尾逗号，
			// 先截到逗号再解析（漏掉这步会让覆盖时长恒为 0，截断检测全是误报）。
			if f := strings.Fields(l[8:]); len(f) > 0 {
				tok := f[0]
				if i := strings.Index(tok, ","); i >= 0 {
					tok = tok[:i]
				}
				if v, err := strconv.ParseFloat(tok, 64); err == nil {
					pending, have = v, true
				}
			}
		case strings.HasPrefix(l, "#EXT-X-ENDLIST"):
			endlist = true
		case strings.HasPrefix(l, "#"), l == "":
			// 其它标签 / 空行：跳过
		default:
			if have {
				segs = append(segs, hlsSegment{Name: strings.TrimSpace(l), Dur: pending})
				have = false
			}
		}
	}
	return
}

// playlistSeconds 返回 index.m3u8 里所有 #EXTINF 的总和（秒，向下取整）。
func playlistSeconds(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "index.m3u8"))
	if err != nil {
		return 0
	}
	_, segs, _ := parsePlaylist(b)
	total := 0.0
	for _, sg := range segs {
		total += sg.Dur
	}
	return int(total)
}

// LocateSegment 定位包含目标时刻的第一个分片（instant seek 用）：返回分片序号，
// 及其前面所有分片的累计时长（= 从该分片起播时的显示 offset，毫秒）。
// ok=false = 目标超出已转码范围或 playlist 不可读，调用方应回退整管线重启。
func (s *Stream) LocateSegment(target time.Duration) (segIndex int, offsetMs int, ok bool) {
	if s == nil {
		return 0, 0, false
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, "index.m3u8"))
	if err != nil {
		return 0, 0, false
	}
	_, segs, _ := parsePlaylist(b)
	targetSec := target.Seconds()
	cum := 0.0
	for i, sg := range segs {
		if targetSec < cum+sg.Dur {
			return i, int(cum * 1000), true
		}
		cum += sg.Dur
	}
	return 0, 0, false
}

func readyForPlay(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "index.m3u8"))
	if err != nil {
		return false
	}
	if !strings.Contains(string(b), "#EXTINF") {
		return false
	}
	matches := regexp.MustCompile(`(?:^|\n)(seg-\d+\.ts)`).FindAllSubmatch(b, -1)
	total := int64(0)
	for _, m := range matches {
		if fi, err := os.Stat(filepath.Join(dir, string(m[1]))); err == nil {
			total += fi.Size()
		}
	}
	// 仅看"文件存在"会误把 mpegts 的空壳分片当就绪（frame size not set），
	// 设备拿到后直接起播失败；至少要有 1KB 音频数据。
	return total >= 1024
}

func randomID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type limitedBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.b) < 4096 {
		l.b = append(l.b, p...)
		if len(l.b) > 4096 {
			l.b = l.b[:4096]
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b)
}

// sanitizeLog 去掉 query / userinfo，避免把签名 URL 漏进日志。
func sanitizeLog(s string) string {
	u, err := url.Parse(strings.TrimSpace(s))
	if err == nil && u.Host != "" {
		u.RawQuery = ""
		u.User = nil
		return u.String()
	}
	if i := strings.IndexAny(s, "?\n"); i >= 0 {
		s = s[:i]
	}
	return s
}

// ---------- SSRF 防护 ----------

// resolveUpstream 在把 URL 交给 ffmpeg 之前做两件事：
//  1. 校验每个候选 IP（含 DNS 返回的所有 A/AAAA，防 DNS rebinding 的第一个地址陷阱）；
//  2. 自己跟随重定向并逐跳校验，最后把**最终 URL**交给 ffmpeg。
//
// 这样控制点就没法用「投屏」当 SSRF 跳板打服务端的 127.0.0.1 或云元数据。
func (p *Pipeline) resolveUpstream(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("只支持 http(s):// 的完整 URL")
	}
	if err := validateHost(ctx, u, p.cfg.AllowPrivate, p.cfg.AllowLoopback); err != nil {
		return "", err
	}
	check := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("上游重定向超过 5 次")
		}
		return validateHost(ctx, req.URL, p.cfg.AllowPrivate, p.cfg.AllowLoopback)
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: check}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "xiaoai-mb-dlna/1.0")
	req.Header.Set("Range", "bytes=0-0")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("上游预检失败：%v", err)
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 1)
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("上游返回 HTTP %d", resp.StatusCode)
	}
	final := resp.Request.URL
	if err := validateHost(ctx, final, p.cfg.AllowPrivate, p.cfg.AllowLoopback); err != nil {
		return "", err
	}
	return final.String(), nil
}

func validateHost(ctx context.Context, u *url.URL, allowPrivate, allowLoopback bool) error {
	host := u.Hostname()
	if host == "" {
		return errors.New("上游 URL 缺主机名")
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("解析上游主机 %q 失败：%v", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("上游主机 %q 没有 DNS 记录", host)
	}
	for _, cand := range ips {
		if !safeIP(cand.IP, allowPrivate, allowLoopback) {
			return fmt.Errorf("上游地址 %s 被 SSRF 策略拒绝（回环/链路本地/组播默认禁，%s）",
				cand.IP, map[bool]string{true: "私网已允许", false: "私网未允许"}[allowPrivate])
		}
	}
	return nil
}

func safeIP(ip net.IP, allowPrivate, allowLoopback bool) bool {
	if ip == nil || ip.IsUnspecified() || (ip.IsLoopback() && !allowLoopback) || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	v4 := ip.To4()
	if v4 != nil {
		// 169.254.169.254 与整个 169.254/16 都是 link-local，上面已挡。
		// 100.64/10（运营商 CGNAT）也不放，免得绕过私网判断打运营商内网。
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return false
		}
	}
	if ip.IsLoopback() && allowLoopback {
		return true // 单测专用
	}
	if ip.IsPrivate() {
		return allowPrivate
	}
	return ip.IsGlobalUnicast()
}

func shortSpeaker(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
