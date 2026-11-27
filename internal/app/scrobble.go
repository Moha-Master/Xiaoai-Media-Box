package app

// 播放日志上报（写回网易云「最近播放 / 听歌排行」）。
//
// 这里是**播放语义层**：只回答「这首歌真的播了多少秒、该不该记一笔」，
// 协议与加密在 internal/netease/scrobble.go。
//
// 时长口径（用户已确认）：唯一来源是服务端的乐观估计——
// 每个调度 tick 看一次队列位置，只有「位置在前进、且前进量不超过这段时间」
// 才累计。暂停、离线、seek 跳变都不计入；单曲循环从结尾回到开头时，
// 上一轮结算成一笔、重新开始计时。
//
// 为什么不用设备回读做基准：整窗模式下服务端本来就在本地插值，设备回读只是纠偏；
// 云端/推送模式下回读间隔几十秒，拿它当计时会漏掉大量真实播放。累计「观测到的
// 前进量」既简单又不会被一次设备跳变放大。

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

// 单次观测允许的最大前进量（在「距上次观测的墙钟时间」之外再放宽 3 秒）：
// 调度器偶尔被慢请求拖住、或位置被设备小幅纠正时，不该把这几秒丢掉；
// 超过这个量就当作 seek/跳变，不累计。
const scrobbleDeltaSlackMs = 3000

// scrobbleShortSlackMs 是「整首比门槛还短」时判定完整播放的容差。
// 设备位置采样有 500ms 间隔、判结尾还会晚一拍，卡到 100% 会漏掉真实播完。
const scrobbleShortSlackMs = 2000

// scrobbleEndSlackMs 是 end=playend / interrupt 的判定容差（比短歌门槛宽松，
// 只影响记录里的结束方式，不影响是否上报）。
const scrobbleEndSlackMs = 10_000

type playSession struct {
	track      netease.Track
	source     string
	playedMs   int
	lastClipMs int
	lastAt     time.Time
}

type playTracker struct {
	enabled bool
	minMs   int
	quality string
	report  func(netease.PlayReport)
	cur     *playSession
}

func newPlayTracker(cfg config.Config, report func(netease.PlayReport)) playTracker {
	minSec := cfg.ScrobbleMinSeconds
	if minSec <= 0 {
		minSec = config.DefaultScrobbleMinSeconds
	}
	return playTracker{
		enabled: cfg.ScrobbleEnabled() && report != nil,
		minMs:   minSec * 1000,
		quality: cfg.Quality,
		report:  report,
	}
}

// gateMs 是这一笔要累计够多少毫秒才值得上报。
//
// 网易云的口径是「单次播放超过 30 秒才算一次有效播放，整首不足 30 秒的要完整
// 播完」——低于这个线的上报服务端直接丢，发出去只是白跑一趟请求。所以：
//   - 可播长度明显够不着门槛（短曲、20~30 秒的试听切片）：按「基本播完」算，即
//     clip − scrobbleShortSlackMs，再保底一半时长，免得 1 秒的音效随便一响就记账。
//     用「门槛+容差」而不是「门槛」当分界：30 秒的切片如果死卡 30 秒，采样误差
//     会让完整播完也差一点点，永远报不出来。
//
// 长度取 ClipMs()（设备真正拿到的那份文件），不是原曲总长——试听曲拿不到 30 秒
// 以外的内容，拿原曲判门槛会永远报不出来。
func (t *playTracker) gateMs(clipMs int) int {
	if clipMs <= 0 {
		return t.minMs
	}
	full := clipMs - scrobbleShortSlackMs
	if full >= t.minMs {
		return t.minMs
	}
	if half := clipMs / 2; full < half {
		return half
	}
	return full
}

// observe 由 Session 的调度器每 500ms 调一次（只在调度器 goroutine 里跑）。
func (t *playTracker) observe(v queue.QueueView, unreachable bool, now time.Time) {
	if !t.enabled {
		return
	}
	if v.Current == nil {
		t.finish()
		return
	}
	cur := *v.Current
	if t.cur == nil || t.cur.track.ID != cur.ID {
		t.finish()
		t.cur = &playSession{track: cur, source: v.Source, lastAt: now, lastClipMs: clipPosition(cur, v.PositionMs)}
		return
	}

	pos := clipPosition(cur, v.PositionMs)
	// 位置大幅回退 = 单曲循环绕回 / 手动拖回开头：上一轮先结算，再重新计时。
	if t.cur.lastClipMs > 0 && pos+5000 < t.cur.lastClipMs {
		t.finish()
		t.cur = &playSession{track: cur, source: v.Source, lastAt: now, lastClipMs: pos}
		return
	}
	if v.Playing && !unreachable {
		delta := pos - t.cur.lastClipMs
		elapsed := now.Sub(t.cur.lastAt)
		if delta > 0 && delta <= int(elapsed.Milliseconds())+scrobbleDeltaSlackMs {
			t.cur.playedMs += delta
		}
	}
	t.cur.lastClipMs = pos
	t.cur.lastAt = now
}

// discard 丢掉正在累计的这一笔而**不结算**：起播失败时那段"服务端以为在播"的
// 位置前进不是真实播放，写回去就是假记录（见 startack.go）。
func (t *playTracker) discard() { t.cur = nil }

// finish 结算当前曲目（切歌、停止、队列清空、进程退出都会调用）。
func (t *playTracker) finish() {
	if t.cur == nil {
		return
	}
	cur := t.cur
	t.cur = nil
	if !t.enabled || t.report == nil || cur.track.ID == 0 {
		return
	}

	// clip = 设备真正拿到的那份文件的长度（试听片段就是片段长）。
	clip := cur.track.ClipMs()
	if clip <= 0 {
		clip = cur.track.Duration
	}
	if clip <= 0 || cur.playedMs < t.gateMs(clip) {
		return
	}

	played := cur.playedMs / 1000
	clipSec := clip / 1000
	if clipSec > 0 && played > clipSec {
		played = clipSec
	}
	if played <= 0 {
		return
	}
	completed := cur.playedMs >= clip-scrobbleEndSlackMs

	duration := cur.track.Duration / 1000
	t.report(netease.PlayReport{
		SongID:      cur.track.ID,
		DurationSec: duration,
		PlayedSec:   played,
		SourceID:    sourceIDFromQueue(cur.source),
		Quality:     t.quality,
		Completed:   completed,
	})
}

// clipPosition 把原曲轴位置换算成片段轴（设备实际拿到的那份文件），并钳到可播区间。
func clipPosition(t netease.Track, origPos int) int {
	pos := origPos - t.TrialStartMs
	if pos < 0 {
		pos = 0
	}
	if clip := t.ClipMs(); clip > 0 && pos > clip {
		pos = clip
	}
	return pos
}

// sourceIDFromQueue 从队列来源串里取歌单/专辑 id。
//
// 取不到就返回 0，**不要回退成歌曲 id**：服务端把 sourceId 当资源 id 记进
// 「最近播放」，填歌曲 id 会造出「播放了歌单 <歌曲id>」的假条目（实测过）。
// 桌面客户端在搜索/每日推荐/私人 FM 等场景也是填 0。
func sourceIDFromQueue(source string) int64 {
	for _, prefix := range []string{"playlist:", "album:"} {
		if rest, ok := strings.CutPrefix(source, prefix); ok {
			if id, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

// ---- App 层：单 worker 串行上传，任何失败只打日志，不影响播放 ----

func (a *App) enabledScrobble() bool {
	return a.scrobbleCh != nil
}

func (a *App) enqueueScrobble(rep netease.PlayReport) {
	if a.scrobbleCh == nil {
		return
	}
	select {
	case a.scrobbleCh <- rep:
	default:
		log.Printf("⚠️ 播放上报队列已满，丢弃一笔：song=%d played=%ds", rep.SongID, rep.PlayedSec)
	}
}

func (a *App) runScrobbler() {
	for rep := range a.scrobbleCh {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		err := a.ne.ReportPlay(ctx, rep)
		cancel()
		if err != nil {
			log.Printf("⚠️ 网易云播放上报失败（song=%d played=%ds）：%v", rep.SongID, rep.PlayedSec, err)
			continue
		}
		log.Printf("☁️ 已写回网易云播放记录：song=%d played=%ds", rep.SongID, rep.PlayedSec)
	}
}
