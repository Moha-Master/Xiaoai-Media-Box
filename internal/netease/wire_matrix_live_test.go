// 身份矩阵的**联网**测试：同一个账号、同一批 fee=1 的曲目，换四种客户端身份取直链，
// 看谁给全曲、音质上限多少、URL 是否真能下完。
//
// 默认跳过（不联网、不进 CI）。跑法：
//
//	XMB_LIVE=1 go test ./internal/netease/ -run LiveIdentityMatrix -v
//
// 两个用途：
//  1. 为「统一到哪个客户端身份」提供事实依据（判断某首是不是 VIP 一律看响应，
//     不要凭印象——之前就是凭印象把免费曲当成额度解锁的证据，得出过错误结论）；
//  2. **额度过期后复跑同一份**：用来区分「在用账号自己领到的权益」还是
//     「移动端通道本来就这么宽松」。这两件事的合规性完全不同，做法也不同。
package netease

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
	"github.com/go-musicfox/netease-music/service"
	musicutil "github.com/go-musicfox/netease-music/util"
)

// liveArtists 只是取样范围，具体曲目和它的版权属性一律由测试从上游读出来判定。
// 不写死歌曲 id —— 上一轮就是凭印象断定某首是 VIP，把免费曲误当成「额度解锁」的证据。
var liveArtists = []string{"林俊杰", "慕容晓晓", "周杰伦"}

type liveSong struct {
	name  string
	id    int64
	fee   int
	durMs int
}

func liveClient(t *testing.T) *Netease {
	t.Helper()
	dir := os.Getenv("XMB_DIR")
	if dir == "" {
		dir = filepath.Join(os.Getenv("HOME"), ".config/xiaoai-mb")
	}
	return Init(auth.NewJar(filepath.Join(dir, "cookie.json"), filepath.Join(dir, "cookie.json.key")))
}

// pickSongs 从 liveArtists 的热门曲目里挑若干 fee=1（VIP）与 fee!=1（对照）的样本。
// 判定依据是上游自己的 fee 字段，不做任何人工指定。
func pickSongs(t *testing.T, n *Netease) (vip, control []liveSong) {
	t.Helper()
	for _, artist := range liveArtists {
		res, err := n.SearchType(artist, "artist", 1)
		if err != nil || res == nil || len(res.Artists) == 0 {
			t.Logf("跳过 %s：没搜到歌手（%v）", artist, err)
			continue
		}
		_, body := (&service.ArtistsService{ID: strconv.FormatInt(res.Artists[0].ID, 10)}).Artists()
		var r struct {
			HotSongs []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				Fee  int    `json:"fee"`
				Dt   int    `json:"dt"`
			} `json:"hotSongs"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			t.Logf("跳过 %s：热门曲目解析失败（%v）", artist, err)
			continue
		}
		var pickedVip, pickedCtl bool
		for _, s := range r.HotSongs {
			row := liveSong{name: artist + " - " + s.Name, id: s.ID, fee: s.Fee, durMs: s.Dt}
			switch {
			case s.Fee == 1 && !pickedVip:
				vip = append(vip, row)
				pickedVip = true
			case s.Fee != 1 && !pickedCtl:
				control = append(control, row)
				pickedCtl = true
			}
			if pickedVip && pickedCtl {
				break
			}
		}
		if !pickedVip {
			t.Logf("%s 的热门曲目里没有 fee=1 的样本", artist)
		}
	}
	return vip, control
}

func TestLiveIdentityMatrix(t *testing.T) {
	if os.Getenv("XMB_LIVE") == "" {
		t.Skip("联网测试：XMB_LIVE=1 go test ./internal/netease/ -run LiveIdentityMatrix -v")
	}
	n := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	vip, control := pickSongs(t, n)
	if len(vip) == 0 {
		t.Fatal("一个 fee=1 的样本都没挑到，矩阵无法得出结论")
	}
	t.Logf("VIP 样本 %d 个 / 对照样本 %d 个（fee 由上游判定）", len(vip), len(control))

	for _, id := range AllIdentities() {
		t.Logf("========== 身份 %s ==========", id.Name)
		run := func(group string, list []liveSong) {
			for _, tg := range list {
				got, err := n.liveSongURL(ctx, id, tg.id, "exhigh", "mp3")
				if err != nil {
					t.Errorf("  %-30s 请求失败：%v", tg.name, err)
					continue
				}
				verdict := "无直链"
				switch {
				case got.URL == "":
					verdict = fmt.Sprintf("无直链(code=%d)", got.Code)
				case got.Trial != nil:
					verdict = fmt.Sprintf("试听 %d-%ds ❌", got.Trial.Start, got.Trial.End)
				default:
					verdict = "全曲 ✅"
				}
				t.Logf("  [%s] %-28s fee=%-2d id=%-12d 原曲=%-7d br=%-7d level=%-9s time=%-8d %s",
					group, tg.name, tg.fee, tg.id, tg.durMs, got.Br, got.Level, got.Time, verdict)

				// 只对「宣称全曲」的做下载核验：真实字节数对得上才说明不是占位地址
				if got.URL != "" && got.Trial == nil {
					if status, total, perr := liveRangeProbe(got.URL); perr == nil {
						t.Logf("        ↳ Range 核验 HTTP=%d 总字节=%d（128kbps 理论≈%d）",
							status, total, got.Time*16000/1000)
					} else {
						t.Logf("        ↳ Range 核验失败：%v", perr)
					}
				}
			}
		}
		run("VIP", vip)
		run("对照", control)
	}
}

// liveSongURL 用指定身份取一条直链结果。
func (n *Netease) liveSongURL(ctx context.Context, id Identity, songID int64, level, encode string) (songURLItem, error) {
	body, err := n.weapiPost(ctx, id, "/weapi/song/enhance/player/url/v1", map[string]string{
		"ids":        "[" + strconv.FormatInt(songID, 10) + "]",
		"level":      level,
		"encodeType": encode,
	})
	if err != nil {
		return songURLItem{}, err
	}
	var r struct {
		Data []songURLItem `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return songURLItem{}, fmt.Errorf("解析响应失败：%w", err)
	}
	if len(r.Data) == 0 {
		return songURLItem{}, fmt.Errorf("响应里没有 data 条目")
	}
	return r.Data[0], nil
}

// liveRangeProbe 用 Range 取 2 字节：确认 URL 真实可取，并从 Content-Range 读总长度。
func liveRangeProbe(raw string) (int, int64, error) {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Range", "bytes=0-1")
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4_1 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 16)

	total := resp.ContentLength
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 && i+1 < len(cr) {
			if v, perr := strconv.ParseInt(cr[i+1:], 10, 64); perr == nil {
				total = v
			}
		}
	}
	return resp.StatusCode, total, nil
}

// TestLiveListeningRights 读取「看广告免费听」的权益状态。
//
// 这条是**纯查询**（/xeapi/ad/homepage/free/tab/extend/v2，entrance=FREE_LISTEN_RN）：
// 不领取、不构造 exposureTime/clickTime 那类行为凭证，那些在 gain 接口里，我们不调。
// 目的只有一个：把「账号现在到底有没有畅听额度」从推断变成读数。
//
// ⚠️ 关键陷阱（2026-12-15 实测）：库会把自己全局 jar 里的**所有** cookie 一起发出去，
// 而登录时带进来的 `os=pc` 会让这条**安卓** xeapi 接口静默返回 `HTTP 200 + Content-Length: 0`
// （不报错、不提示，纯空体）。所以这里临时换一个**只含 MUSIC_U** 的 jar，
// 跑完恢复。判断「空响应」时要先怀疑这个，而不是怀疑网络或签名。
func TestLiveListeningRights(t *testing.T) {
	if os.Getenv("XMB_LIVE") == "" {
		t.Skip("联网测试：XMB_LIVE=1 go test ./internal/netease/ -run LiveListeningRights -v")
	}
	n := liveClient(t)
	u, _ := url.Parse("https://music.163.com")

	var musicU string
	for _, c := range n.jar.Cookies(u) {
		if c.Name == "MUSIC_U" {
			musicU = c.Value
		}
	}
	if musicU == "" {
		t.Fatal("jar 里没有 MUSIC_U，无法查询权益")
	}

	thin, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	thin.SetCookies(u, []*http.Cookie{{Name: "MUSIC_U", Value: musicU, Path: "/", Domain: ".music.163.com"}})

	old := musicutil.GetGlobalCookieJar()
	musicutil.SetGlobalCookieJar(thin)
	defer musicutil.SetGlobalCookieJar(old)

	code, body := (&service.AdListeningRightsService{}).AdListeningRights()
	if code != 200 || len(body) == 0 {
		// 空响应几乎总是「身份 cookie 混进了 os=pc」——见上面的注释。
		t.Fatalf("权益查询异常：code=%v bytes=%d（空响应先查 jar 里有没有 os=pc）", code, len(body))
	}

	var r struct {
		Code int `json:"code"`
		Data struct {
			Title               string `json:"title"`
			RightsRemainingTime int64  `json:"rightsRemainingTime"` // 毫秒
			ActionTitle         string `json:"actionTitle"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("响应解析失败：%v: %s", err, clipForLog(string(body), 300))
	}
	if r.Code != 200 {
		t.Fatalf("上游 code=%d：%s", r.Code, clipForLog(string(body), 300))
	}
	left := time.Duration(r.Data.RightsRemainingTime) * time.Millisecond
	t.Logf("权益：%s → 剩余 %v（%.1f 小时）  下一档 CTA=%q",
		r.Data.Title, left.Truncate(time.Second), left.Hours(), r.Data.ActionTitle)
	if left <= 0 {
		t.Logf("当前没有可用畅听时长；此状态下取 VIP 曲目应回落到试听片段（可作过期对照基线）")
	}
}

func clipForLog(s string, n int) string {
	if len(s) > n {
		return s[:n] + " …(截断)"
	}
	return s
}

// TestLiveProductionSongURL 走**生产代码路径**（SongURLs → songURLRequest → 默认身份），
// 确认「身份声明」这一层真的作用在线上调用链上，而不只是探针里有效。
//
// 断言只有一条：VIP 曲必须拿到直链。因为网页端身份对 fee=1 是**完全没有直链**（code=-110），
// 而任何客户端身份都会给直链（有畅听权益给全曲，没权益给试听片段）。
// 所以「URL 非空」＝身份生效，与权益是否过期无关——这条测试在权益过期后依然成立。
func TestLiveProductionSongURL(t *testing.T) {
	if os.Getenv("XMB_LIVE") == "" {
		t.Skip("联网测试：XMB_LIVE=1 go test ./internal/netease/ -run LiveProductionSongURL -v")
	}
	n := liveClient(t)
	if _, ok := IdentityByName(n.identityOrDefault().Name); !ok {
		t.Fatalf("默认身份无法解析：%q", n.identityOrDefault().Name)
	}
	t.Logf("生产默认身份 = %s", n.identityOrDefault().Name)

	vip, _ := pickSongs(t, n)
	if len(vip) == 0 {
		t.Fatal("没有 fee=1 的样本")
	}

	for _, s := range vip {
		info, err := n.SongURLs([]int64{s.id})
		if err != nil {
			t.Fatalf("%s 取直链失败：%v", s.name, err)
		}
		p, ok := info[s.id]
		if !ok || p.URL == "" {
			t.Errorf("[VIP] %s fee=%d 没有直链——说明请求仍被按网页端结算，身份没生效",
				s.name, s.fee)
			continue
		}
		verdict := "全曲 ✅"
		if p.StartMs > 0 || p.EndMs > 0 {
			verdict = fmt.Sprintf("试听 %d-%dms（权益已用尽？）", p.StartMs, p.EndMs)
		}
		t.Logf("[VIP] %-28s br=%-7d level=%-9s clip=%-7d 原曲=%-7d %s",
			s.name, p.Br, p.Level, p.ClipMs, s.durMs, verdict)
		if p.Br > 0 && p.Br < 64000 {
			t.Errorf("%s 码率异常低：%d", s.name, p.Br)
		}
	}
}
