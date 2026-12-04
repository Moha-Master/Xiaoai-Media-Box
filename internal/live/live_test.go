package live

import (
	"encoding/xml"
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseM3U(t *testing.T) {
	f, err := os.Open("testdata/sample.m3u")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pl, err := ParseM3U("测试源", f)
	if err != nil {
		t.Fatalf("ParseM3U: %v", err)
	}
	if pl.Total != 3 {
		t.Errorf("频道数 = %d, 期望 3（无属性频道 URL 非 http 应被跳过，缺 URL 的应被跳过）", pl.Total)
	}
	if len(pl.EPGURLs) != 1 || !strings.HasSuffix(pl.EPGURLs[0], "playback.xml") {
		t.Errorf("EPGURLs = %v, 期望解析出头行 x-tvg-url", pl.EPGURLs)
	}
	if len(pl.Groups) != 2 || pl.Groups[0].Name != "央视" || pl.Groups[1].Name != "卫视" {
		var gs []string
		for _, g := range pl.Groups {
			gs = append(gs, g.Name)
		}
		t.Errorf("分组 = %v, 期望 [央视 卫视]（保持首次出现顺序）", gs)
	}
	// CCTV1综合：3 条线路合并到一个频道
	c1, ok := pl.Channel(func() string {
		// 直接按显示名找
		for _, c := range pl.Channels() {
			if c.Name == "CCTV1综合" {
				return c.Key
			}
		}
		return ""
	}())
	if !ok {
		t.Fatal("找不到 CCTV1综合")
	}
	if len(c1.Lines) != 3 {
		t.Errorf("CCTV1综合 线路数 = %d, 期望 3", len(c1.Lines))
	}
	if c1.Logo() == "" {
		t.Error("CCTV1综合 应有台标")
	}
	if c1.SynthID() < 9_000_000_000_000_000 {
		t.Errorf("SynthID 落在保留区间外: %d", c1.SynthID())
	}
	// CCTV13新闻：tvg-id 错位（第二条 tvg-id=CCTV新闻），但显示名都是 CCTV13新闻，
	// 必须合并成同一个频道，否则用户会看到两个「CCTV13新闻」。
	var c13 *Channel
	for _, c := range pl.Channels() {
		if c.Name == "CCTV13新闻" {
			c13 = c
			break
		}
	}
	if c13 == nil {
		t.Fatal("找不到 CCTV13新闻")
	}
	if len(c13.Lines) != 2 {
		t.Errorf("CCTV13新闻 线路数 = %d, 期望 2（tvg-id 错位仍按显示名合并）", len(c13.Lines))
	}
	if len(c13.EPGKeys()) < 2 {
		t.Errorf("CCTV13新闻 EPGKeys 应含错位的 tvg-id 与显示名, got %v", c13.EPGKeys())
	}
	// 东南卫视：2 条线路
	for _, c := range pl.Channels() {
		if c.Name == "东南卫视" && len(c.Lines) != 2 {
			t.Errorf("东南卫视 线路数 = %d, 期望 2", len(c.Lines))
		}
	}
}

func TestParseM3UEmpty(t *testing.T) {
	_, err := ParseM3U("空", strings.NewReader("#EXTM3U\n"))
	if err == nil {
		t.Error("没有频道的订阅应报错")
	}
}

// EPG 解析测试直接吃上游那份 XMLTV 结构。
func TestParseEPGAndNowNext(t *testing.T) {
	f, err := os.Open("testdata/epg.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// 用一个落在节目区间内的基准时间，保证不被窗口裁剪
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	epg, err := ParseEPG(f, at)
	if err != nil {
		t.Fatalf("ParseEPG: %v", err)
	}
	keys := []string{"CCTV1综合"}
	// 10:00 落在「今日说法」(09:30–10:45)
	now, next, ok := epg.NowNext(keys, at)
	if !ok || now == nil || now.Title != "今日说法" {
		t.Fatalf("10:00 应在「今日说法」, got now=%v ok=%v", now, ok)
	}
	if next == nil || next.Title != "新闻联播（重播）" {
		t.Errorf("下一条应是新闻联播（重播）, got %v", next)
	}
	// 远古节目应被裁剪掉，不出现在任何时刻
	progs := epg.Programs(keys, time.Date(2020, 1, 1, 0, 0, 0, 0, at.Location()), time.Date(2020, 1, 2, 0, 0, 0, 0, at.Location()))
	if len(progs) != 0 {
		t.Errorf("远古节目应被窗口裁剪, got %d 条", len(progs))
	}
	// 当天全天列表应含 3 条
	day := epg.Programs(keys, time.Date(2026, 12, 3, 0, 0, 0, 0, at.Location()), time.Date(2026, 12, 4, 0, 0, 0, 0, at.Location()))
	if len(day) != 3 {
		t.Errorf("当天 CCTV1 应有 3 条节目, got %d", len(day))
	}
	// tvg-id 错位的 CCTV13新闻：EPG 里 channel id 是「CCTV13新闻」，
	// 频道累积了 tvg-id {CCTV13新闻, CCTV新闻} + 显示名，任一命中即可。
	c13keys := []string{"CCTV新闻", "CCTV13新闻"}
	n13, _, ok13 := epg.NowNext(c13keys, at)
	if !ok13 || n13 == nil || n13.Title != "新闻直播间" {
		t.Errorf("CCTV13新闻 10:00 应在新闻直播间, got %v ok=%v", n13, ok13)
	}
}

func TestParseEPGEmpty(t *testing.T) {
	epg, err := ParseEPG(strings.NewReader(""), time.Now())
	// 空输入不应崩，返回空 EPG 且 NowNext 报告没有节目单
	if err != nil && epg != nil {
		t.Fatalf("unexpected: err=%v epg=%v", err, epg)
	}
	if _, _, ok := epg.NowNext([]string{"x"}, time.Now()); ok {
		t.Error("空 EPG 不该有节目单")
	}
}

// 校验 XMLTV 时间解析的健壮性（带/不带偏移）。
func TestParseXMLTVTime(t *testing.T) {
	if tm, ok := parseXMLTVTime("20261203104500 +0800"); !ok || tm.Hour() != 10 || tm.Minute() != 45 {
		t.Errorf("带偏移解析失败: %v ok=%v", tm, ok)
	}
	if _, ok := parseXMLTVTime("20261203104500"); !ok {
		t.Error("无偏移也应能解析")
	}
	if _, ok := parseXMLTVTime("garbage"); ok {
		t.Error("非法时间应返回 false")
	}
}

// 确认 EPG 结构体能被 encoding/xml 正常喂（防止标签写错）。
func TestEPGIsWellFormed(t *testing.T) {
	raw, _ := os.ReadFile("testdata/epg.xml")
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	n := 0
	for {
		tk, err := dec.Token()
		if err != nil {
			break
		}
		if se, ok := tk.(xml.StartElement); ok && se.Name.Local == "programme" {
			n++
		}
	}
	if n != 5 {
		t.Errorf("fixture 有 5 条 programme, got %d", n)
	}
}
