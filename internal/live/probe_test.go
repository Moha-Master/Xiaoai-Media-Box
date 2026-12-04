package live

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mediaPlaylist(seq int) string {
	return mediaPlaylistDur(seq, 10)
}

func mediaPlaylistDur(seq, target int) string {
	return fmt.Sprintf("#EXTM3U\n"+
		"#EXT-X-VERSION:3\n"+
		"#EXT-X-TARGETDURATION:%d\n"+
		"#EXT-X-MEDIA-SEQUENCE:%d\n"+
		"#EXTINF:9.0,\nseg-%d.ts\n", target, seq, seq)
}

// 新起一个返回 media playlist 的探针目标（序号每次请求 +1，模拟直播前进）。
func newMediaServer(t *testing.T, seq *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, mediaPlaylist(*seq))
	}))
}

func probeURL(t *testing.T, url string, prev SeqMemo) (ProbeResult, SeqMemo) {
	t.Helper()
	p := NewProber()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return p.Probe(ctx, url, prev)
}

// ① 正常 media playlist（序号前进）→ live，且序号备忘被更新。
func TestProbeHealthyMediaPlaylist(t *testing.T) {
	seq := 100
	srv := newMediaServer(t, &seq)
	defer srv.Close()

	res, memo := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictLive || res.Master {
		t.Fatalf("应判 live 且非 master：%+v", res)
	}
	if res.Seq != 100 || res.Target != 10*time.Second {
		t.Fatalf("Seq/Target 解析不符：%+v", res)
	}
	if memo.Seq != 100 || memo.Since.IsZero() {
		t.Fatalf("序号备忘应更新：%+v", memo)
	}

	// 序号前进 → live
	seq = 101
	res2, memo2 := probeURL(t, srv.URL, memo)
	if res2.Verdict != VerdictLive || memo2.Seq != 101 {
		t.Fatalf("序号前进应 live：%+v memo=%+v", res2, memo2)
	}
}

// ② 最关键用例：HTTP 200 + content-type application/json + 错误文本 → dead。
// 只看状态码（或 Content-Type）会漏判——实测某聚合器在上游 403 时就这么回。
func TestProbeFake200JSONErrorIsDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"code":-1,"msg":"上游 403，30 秒内暂停向官方请求，请稍后重试"}`)
	}))
	defer srv.Close()

	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictDead {
		t.Fatalf("HTTP 200 + JSON 错误文本必须判 dead（只看状态码会漏判）：%+v", res)
	}
	if !strings.Contains(res.Reason, "application/json") {
		t.Fatalf("reason 应带 content-type 便于排查：%s", res.Reason)
	}
}

// ③ 404 → dead。
func TestProbe404IsDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictDead || !strings.Contains(res.Reason, "404") {
		t.Fatalf("404 应判 dead：%+v", res)
	}
}

// ④ 500 → dead。
func TestProbe500IsDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictDead || !strings.Contains(res.Reason, "500") {
		t.Fatalf("500 应判 dead：%+v", res)
	}
}

// ⑤ 清单冻结（两次同序号且超过停滞窗口）→ zombie。
func TestProbeFrozenSequenceIsZombie(t *testing.T) {
	seq := 200
	srv := newMediaServer(t, &seq)
	defer srv.Close()

	res, memo := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictLive {
		t.Fatalf("首次探测应 live：%+v", res)
	}
	// 同一序号：把 Since 回拨到停滞窗口之外（窗口 = max(3×10s, 30s) = 30s）
	old := memo
	old.Since = time.Now().Add(-31 * time.Second)
	res2, _ := probeURL(t, srv.URL, old)
	if res2.Verdict != VerdictZombie {
		t.Fatalf("同序号超窗应判 zombie：%+v", res2)
	}
	// 序号前进了 → live（zombie 可自愈）
	seq = 201
	res3, memo3 := probeURL(t, srv.URL, old)
	if res3.Verdict != VerdictLive || memo3.Seq != 201 {
		t.Fatalf("序号恢复前进应判 live：%+v memo=%+v", res3, memo3)
	}
}

// ⑥ master playlist（多变体，没有 MEDIA-SEQUENCE）→ live 且不判死。
func TestProbeMasterPlaylistIsLive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\n"+
			"https://cdn.example.com/720p.m3u8\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=640x360\n"+
			"https://cdn.example.com/360p.m3u8\n")
	}))
	defer srv.Close()
	// 连续探测两次且序号备忘恒为 -1：主清单不做序号前进要求，否则误杀健康线路
	res, memo := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictLive || !res.Master {
		t.Fatalf("master 应判 live 且 Master=true：%+v", res)
	}
	if res.Seq != -1 || memo.Seq != -1 {
		t.Fatalf("master 无序号，应保持 -1：%+v memo=%+v", res, memo)
	}
	res2, _ := probeURL(t, srv.URL, memo)
	if res2.Verdict != VerdictLive {
		t.Fatalf("master 反复探测也不该判死/zombie：%+v", res2)
	}
}

// ⑦ 直播清单出现 ENDLIST → dead（变成点播/已结束）。
func TestProbeEndlistIsDead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:5\n"+
			"#EXTINF:9.0,\nseg-5.ts\n#EXT-X-ENDLIST\n")
	}))
	defer srv.Close()
	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictDead {
		t.Fatalf("ENDLIST 应判 dead：%+v", res)
	}
}

// ⑧ 服务器直接关闭连接 → unreach。
func TestProbeConnectionClosedIsUnreach(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler) // 中断连接，不给任何响应
	}))
	defer srv.Close()
	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictUnreach {
		t.Fatalf("连接被断应判 unreach：%+v", res)
	}
}

// ⑨ 响应体超大：只读前 8KB 就能下结论，不替上游的大错误页买单。
func TestProbeHugeBodyTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:7\n")
		// 塞 1MB 垃圾：探测器必须只吃 8KB
		for i := 0; i < 1<<20/80; i++ {
			fmt.Fprint(w, strings.Repeat("x", 79)+"\n")
		}
	}))
	defer srv.Close()
	res, memo := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Verdict != VerdictLive || res.Seq != 7 {
		t.Fatalf("大响应前 8KB 内是合法清单，应判 live：%+v", res)
	}
	if memo.Seq != 7 {
		t.Fatalf("备忘应更新：%+v", memo)
	}
}

// TARGETDURATION 缺省 10s；zombie 窗口下限 30s 兜底低延迟流。
func TestProbeTargetDurationDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2.0,\ns.ts\n")
	}))
	defer srv.Close()
	res, _ := probeURL(t, srv.URL, SeqMemo{Seq: -1})
	if res.Target != 10*time.Second {
		t.Fatalf("TARGETDURATION 缺省应为 10s：%+v", res)
	}
	// TARGETDURATION=1 的低延迟流：窗口仍取 30s 下限；29s 内不判 zombie
	seq := 1
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, mediaPlaylistDur(seq, 1))
	}))
	defer srv2.Close()
	res2, memo2 := probeURL(t, srv2.URL, SeqMemo{Seq: -1})
	if res2.Target != 1*time.Second {
		t.Fatalf("TARGETDURATION=1 应解析出来：%+v", res2)
	}
	old := memo2
	old.Since = time.Now().Add(-29 * time.Second)
	res3, _ := probeURL(t, srv2.URL, old)
	if res3.Verdict != VerdictLive {
		t.Fatalf("窗口下限 30s：29s 不该判 zombie：%+v", res3)
	}
	old.Since = time.Now().Add(-31 * time.Second)
	res4, _ := probeURL(t, srv2.URL, old)
	if res4.Verdict != VerdictZombie {
		t.Fatalf("31s 应判 zombie：%+v", res4)
	}
}
