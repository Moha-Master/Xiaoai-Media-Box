package live

// 源探测器：服务端自己对源站做健康判定。这是「自动换线」唯一可靠的授权来源。
//
// 为什么不能信设备（LX05 真机 7 轮故障注入、3612 帧 1 秒采样的实测结论，别推翻）：
//   - 直播态 player_get_play_status 只回 {"status":1,"volume":N,"loop_type":1}，
//     没有 audio_id / position / duration；
//   - 清单+分片同时 404 后，status 连续 81 秒坚持 1（清单冻结与分片 404 两种形态
//     120 秒都不回落），设备信号既慢又无法证明"在播"；
//   - 起播当秒就报 1，哪怕源完全挂起（TCP 连上但不给数据）；
//   - status != 1 也可能是用户主动停：面板键 / 语音暂停 / 播放器崩溃都落 0，
//     刷机机上没有任何通道能区分（EVIOCGRAB / 无 ubus 按键通知 / 无 logread）。
//
// 所以 status 既不能证明"在播"也不能证明"源坏了"；换线触发只能来自这里。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Verdict string

const (
	VerdictLive    Verdict = "live"    // 健康
	VerdictDead    Verdict = "dead"    // 明确坏：非 2xx / 不是清单 / 直播清单出现 ENDLIST
	VerdictZombie  Verdict = "zombie"  // 清单不再前进
	VerdictUnreach Verdict = "unreach" // 连接层失败（DNS / 超时 / 拒连 / TLS）
)

// ProbeResult 是一次探测的结论。Reason 是人类可读描述，会进日志与 API。
type ProbeResult struct {
	Verdict Verdict
	Seq     int64         // MEDIA-SEQUENCE；master 或解析不出时为 -1
	Target  time.Duration // TARGETDURATION；缺省 10s
	Reason  string
	Master  bool // 主清单（多变体）
}

// SeqMemo 是跨两次探测记住的序号状态（zombie 判定用），由调用方（每音箱健康机）
// 持有。Seq=-1 表示还没有可比较的序号。
type SeqMemo struct {
	Seq   int64
	Since time.Time // 这个序号第一次被观察到的时间
}

const (
	// 单次探测超时。清单很小，8s 足够；太长会让换线决策拖沓。
	probeTimeout = 8 * time.Second
	// 只读响应前 8KB：实测清单约 3.2KB；聚合器故障时会回大段 HTML/JSON 错误页，
	// 读完整个 body 等于替上游的错误买单。
	probeBodyLimit = 8 << 10
	// 序号停滞窗口下限：TARGETDURATION 小的清单（低延迟流）按 30s 兜底，
	// 否则两次探测间隔（默认 20s）本身就能凑出"没前进"的假象。
	probeZombieMin = 30 * time.Second
)

// Prober 是无状态的清单探测器（http.Client 并发安全，可全局共用一份）。
type Prober struct {
	client *http.Client
}

func NewProber() *Prober {
	return &Prober{client: &http.Client{Timeout: probeTimeout}}
}

// Probe 拉一次清单并判定健康。prev 是上一次的序号备忘（首次探测传零值，Seq=-1）。
//
// 判据顺序（每条都有实测依据，见包注释）：
//  1. 连接层失败 → unreach；
//  2. HTTP 非 2xx → dead；
//  3. body 首行不是 #EXTM3U → dead。必须看 body：实测某聚合器在上游 403 时
//     返回 HTTP 200 + content-type: application/json + 中文错误文本；
//  4. 含 #EXT-X-STREAM-INF → live 且 Master=true。主清单不做序号前进要求，
//     否则会误杀健康的多变体线路；
//  5. media playlist：解析 MEDIA-SEQUENCE / TARGETDURATION；出现 ENDLIST → dead；
//  6. 与上次比序号在 max(3×TARGETDURATION, 30s) 内未前进 → zombie。
//
// 绝不缓存 302 之后的地址：某线路签名带 client_ip 与时间戳，缓存即失效——
// 每次都从调用方给的原始 URL 重新发起，重定向只存在于单次请求内部。
func (p *Prober) Probe(ctx context.Context, url string, prev SeqMemo) (ProbeResult, SeqMemo) {
	res := ProbeResult{Seq: -1, Target: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		res.Verdict, res.Reason = VerdictUnreach, fmt.Sprintf("构造请求失败：%v", err)
		return res, prev
	}
	req.Header.Set("User-Agent", liveUA)
	resp, err := p.client.Do(req)
	if err != nil {
		res.Verdict, res.Reason = VerdictUnreach, fmt.Sprintf("连接失败：%v", err)
		return res, prev
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		res.Verdict, res.Reason = VerdictDead, fmt.Sprintf("HTTP %d", resp.StatusCode)
		return res, prev
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if err != nil && len(raw) == 0 {
		res.Verdict, res.Reason = VerdictUnreach, fmt.Sprintf("读取响应失败：%v", err)
		return res, prev
	}
	body := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	first := ""
	for _, ln := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			first = t
			break
		}
	}
	if !strings.HasPrefix(first, "#EXTM3U") {
		ct := resp.Header.Get("Content-Type")
		res.Verdict, res.Reason = VerdictDead,
			fmt.Sprintf("响应不是 m3u 清单（content-type=%s，首行 %.40q）", ct, first)
		return res, prev
	}
	if strings.Contains(body, "#EXT-X-STREAM-INF") {
		res.Verdict, res.Master, res.Reason = VerdictLive, true, "主清单（多变体）"
		return res, SeqMemo{Seq: -1}
	}
	if strings.Contains(body, "#EXT-X-ENDLIST") {
		res.Verdict, res.Reason = VerdictDead, "清单带 ENDLIST（点播/已结束，不是直播）"
		return res, prev
	}
	if v, ok := parseTag(body, "#EXT-X-MEDIA-SEQUENCE:"); ok {
		res.Seq = v
	}
	if v, ok := parseTag(body, "#EXT-X-TARGETDURATION:"); ok && v > 0 {
		res.Target = time.Duration(v) * time.Second
	}
	// zombie：序号长期不前进。Master / 解析不出序号（Seq=-1）时不判——
	// 没有证据就不定罪。
	if prev.Seq >= 0 && res.Seq >= 0 && res.Seq == prev.Seq {
		window := 3 * res.Target
		if window < probeZombieMin {
			window = probeZombieMin
		}
		since := prev.Since
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) >= window {
			res.Verdict, res.Reason = VerdictZombie,
				fmt.Sprintf("MEDIA-SEQUENCE 停在 %d 已 %s（阈值 %s）", res.Seq,
					time.Since(since).Round(time.Second), window)
			return res, prev
		}
	}
	res.Verdict, res.Reason = VerdictLive, "清单正常"
	if res.Seq >= 0 && res.Seq != prev.Seq {
		prev = SeqMemo{Seq: res.Seq, Since: time.Now()}
	}
	return res, prev
}

// parseTag 在清单文本里找 "#EXT-X-xxx:<整数>" 标签并解析其值。
func parseTag(body, tag string) (int64, bool) {
	idx := strings.Index(body, tag)
	if idx < 0 {
		return 0, false
	}
	rest := body[idx+len(tag):]
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[:nl]
	}
	v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
