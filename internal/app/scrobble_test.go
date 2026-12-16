package app

import (
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/netease"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/queue"
)

func newTestTracker(minSec int) (*playTracker, *[]netease.PlayReport) {
	var got []netease.PlayReport
	t := &playTracker{
		enabled: true,
		minMs:   minSec * 1000,
		quality: "exhigh",
		report:  func(r netease.PlayReport) { got = append(got, r) },
	}
	return t, &got
}

func view(track netease.Track, pos int, playing bool, source string) queue.QueueView {
	return queue.QueueView{
		Current:    &track,
		PositionMs: pos,
		Playing:    playing,
		Source:     source,
	}
}

// 每秒推进一次，持续 n 秒。先按当前位置观察一次（模拟曲目刚起播），
// 之后每次 tick 前进 1 秒。
func playFor(t *playTracker, tr netease.Track, pos *int, n int, now *time.Time, source string) {
	t.observe(view(tr, *pos, true, source), false, *now)
	for i := 0; i < n; i++ {
		*now = now.Add(time.Second)
		*pos += 1000
		t.observe(view(tr, *pos, true, source), false, *now)
	}
}

func TestTrackerDropsShortPlay(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 1, Duration: 180000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 10, &now, "playlist:99")
	tr.finish()
	if len(*got) != 0 {
		t.Fatalf("不足 20 秒不应上报：%+v", *got)
	}
}

func TestTrackerReportsLongPlay(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 1, Duration: 180000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 25, &now, "playlist:99")
	// 换歌触发结算
	next := netease.Track{ID: 2, Duration: 200000}
	now = now.Add(time.Millisecond)
	tr.observe(view(next, 0, true, "playlist:99"), false, now)

	if len(*got) != 1 {
		t.Fatalf("期望 1 笔上报，实际 %d", len(*got))
	}
	r := (*got)[0]
	if r.SongID != 1 || r.PlayedSec != 25 || r.DurationSec != 180 {
		t.Fatalf("上报内容不对：%+v", r)
	}
	if r.SourceID != 99 || r.Quality != "exhigh" {
		t.Fatalf("来源/音质不对：%+v", r)
	}
	if r.Completed {
		t.Fatalf("只播了 25/180 秒，不应算播完")
	}
}

func TestTrackerExcludesPause(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 1, Duration: 180000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 25, &now, "album:7")

	// 暂停 10 分钟（位置不动）
	for i := 0; i < 600; i++ {
		now = now.Add(time.Second)
		tr.observe(view(track, pos, false, "album:7"), false, now)
	}
	// 继续播 5 秒
	playFor(tr, track, &pos, 5, &now, "album:7")

	tr.finish()
	if len(*got) != 1 || (*got)[0].PlayedSec != 30 {
		t.Fatalf("暂停不应计入：%+v", *got)
	}
}

func TestTrackerSingleLoopCountsEachRound(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 5, Duration: 120000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 25, &now, "list")
	// 单曲循环绕回 0
	pos = 0
	now = now.Add(time.Second)
	tr.observe(view(track, pos, true, "list"), false, now)
	playFor(tr, track, &pos, 25, &now, "list")
	tr.finish()

	if len(*got) != 2 {
		t.Fatalf("单曲循环两轮应有两笔，实际 %d：%+v", len(*got), *got)
	}
	for _, r := range *got {
		if r.SongID != 5 || r.PlayedSec < 24 || r.PlayedSec > 26 {
			t.Fatalf("每轮时长不对：%+v", r)
		}
	}
}

func TestTrackerTrialUsesClipAxis(t *testing.T) {
	tr, got := newTestTracker(20)
	// 副歌切片：原曲 267 秒，可播 69–99 秒（30 秒片段）
	track := netease.Track{ID: 3, Duration: 267000, TrialStartMs: 69000, TrialEndMs: 99000}
	now := time.Unix(1000, 0)
	pos := 69000 // 队列位置是原曲轴
	playFor(tr, track, &pos, 25, &now, "playlist:42")
	tr.finish()

	if len(*got) != 1 {
		t.Fatalf("期望 1 笔，实际 %d", len(*got))
	}
	r := (*got)[0]
	if r.PlayedSec != 25 {
		t.Fatalf("试听应按片段轴计时（25s），实际 %+v", r)
	}
	if r.DurationSec != 267 {
		t.Fatalf("resource_time 应保留原曲总长：%+v", r)
	}
}

func TestTrackerIgnoresSeekJump(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 6, Duration: 300000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 10, &now, "list")
	// 拖到 200 秒：跳变不应算成播放
	pos = 200000
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		pos += 1000
		tr.observe(view(track, pos, true, "list"), false, now)
	}
	tr.finish()
	if len(*got) != 0 {
		t.Fatalf("seek 跳变不应累计成播放：%+v", *got)
	}
}

func TestTrackerStopsOnQueueClear(t *testing.T) {
	tr, got := newTestTracker(20)
	track := netease.Track{ID: 8, Duration: 180000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 21, &now, "list")
	now = now.Add(time.Second)
	tr.observe(queue.QueueView{}, false, now)
	if len(*got) != 1 || (*got)[0].SongID != 8 {
		t.Fatalf("停止播放应结算当前曲：%+v", *got)
	}
}

func TestSourceIDFromQueue(t *testing.T) {
	cases := map[string]int64{
		"playlist:123": 123,
		"album:456":    456,
		"daily":        0,
		"search:周杰伦":   0,
		"hotmode":      0,
		// 歌手**不是**可上报资源：网易云没有「歌手」这种资源 id，
		// 一旦把 "artist:" 加进白名单，就会在「最近播放」里造出歌单假条目
		// （和当初「播放了歌单《1》」是同一个机制）。这条是硬约束，别放宽。
		"artist:6452": 0,
	}
	for in, want := range cases {
		if got := sourceIDFromQueue(in); got != want {
			t.Fatalf("sourceIDFromQueue(%q)=%d want %d", in, got, want)
		}
	}
}

// 网易云只把「单次播放超过 30 秒」算一次有效播放，25 秒的上报发出去也是白跑。
func TestTrackerDropsPlayUnderThirtySeconds(t *testing.T) {
	tr, got := newTestTracker(config.DefaultScrobbleMinSeconds)
	track := netease.Track{ID: 20, Duration: 180000}
	now := time.Unix(1000, 0)
	pos := 0
	playFor(tr, track, &pos, 25, &now, "list")
	tr.finish()
	if len(*got) != 0 {
		t.Fatalf("25 秒（<30）不应上报：%+v", *got)
	}
}

// 整首比门槛短（20 秒的试听切片）：要求完整播完，而不是死卡 30 秒。
func TestTrackerShortClipNeedsNearlyFullPlay(t *testing.T) {
	clip := netease.Track{ID: 21, Duration: 200000, TrialStartMs: 30000, TrialEndMs: 50000}

	tr, got := newTestTracker(config.DefaultScrobbleMinSeconds)
	now := time.Unix(1000, 0)
	pos := 30000
	playFor(tr, clip, &pos, 10, &now, "list") // 只听了 10 秒
	tr.finish()
	if len(*got) != 0 {
		t.Fatalf("短片段没播完不该上报：%+v", *got)
	}

	tr, got = newTestTracker(config.DefaultScrobbleMinSeconds)
	now = time.Unix(2000, 0)
	pos = 30000
	playFor(tr, clip, &pos, 19, &now, "list") // 20 秒片段基本播完
	tr.finish()
	if len(*got) != 1 || (*got)[0].PlayedSec != 19 || !(*got)[0].Completed {
		t.Fatalf("短片段播完应记一笔：%+v", *got)
	}
}

// 极短音频（1 秒）不能被"随便一响"记账：门槛至少是它的一半。
func TestTrackerTinyClipNeedsHalfPlay(t *testing.T) {
	if gate := (&playTracker{minMs: 30000}).gateMs(1000); gate < 500 {
		t.Fatalf("1 秒音频的门槛应≥500ms，实际 %d", gate)
	}
}
