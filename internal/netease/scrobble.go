package netease

// 把「本服务真的播了一首歌」写回网易云账号（最近播放 / 听歌排行）。
//
// 为什么不用库里的 ReportService：那条路是 clientlogusf + weapi，2026 年起
// 返回 200 但不入账（见 AGENTS.md 的调研结论）。这里走的是桌面客户端正在用的
// clientlog3 + NCBL v3：
//
//	POST https://clientlog3.music.163.com/api/clientlog/encrypt/upload?multiupload=true
//	multipart: name="file"; filename="op_xxxxx_0_yyyyy"
//	body: NCBL 容器（见 ncbl.go），meta 与 Cookie 都是桌面端身份（os=pc）
//
// 每次上报发两条记录（各自一个请求）：_plv（起播，写「最近播放」）与
// _pld（播完，涨「听歌排行」计数）。服务端只认 data.successfiles 里出现
// 本次文件名，code=200 而 successfiles 不匹配一律视为失败（不能自欺欺人）。

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
)

const (
	clientlogUploadURL = "https://clientlog3.music.163.com/api/clientlog/encrypt/upload?multiupload=true"
	// 官方还有一条同路径的备用域名。部分网络（实测本机所在线路）对
	// clientlog3 的 TLS 握手直接 EOF，换主机名即可，包体完全一样。
	clientlogFallbackURL = "https://music.163.com/api/clientlog/encrypt/upload?multiupload=true"
	clientlogReferer     = "https://music.163.com/di"
	clientlogUA          = "Mozilla/5.0 (Windows NT 10.0; WOW64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Safari/537.36 Chrome/91.0.4472.164 NeteaseMusicDesktop/3.1.35"

	desktopVersion     = "3.1.35"
	desktopVersionCode = "205293"
	desktopOSVer       = "Microsoft-Windows-10-Professional-build-19045-64bit"
)

var (
	clientlogClient = &http.Client{Timeout: 15 * time.Second}
	// 一旦主域名传输层失败（TLS/连接），后续直接走备用域名，避免每次先撞一次 EOF。
	clientlogPrimaryDown atomic.Bool
)

// PlayReport 是一次「已经播够时长」的播放事件。
//
// 时长语义：PlayedSec 是设备上真正响过的秒数（试听片段就按片段轴算）；
// DurationSec 是网易云眼里的歌曲总长（原曲轴）。两者都由调用方给，
// 这里只做边界钳制，不再猜。
type PlayReport struct {
	SongID      int64
	DurationSec int
	PlayedSec   int
	SourceID    int64 // 歌单/专辑 id；0 时退回歌曲 id
	Quality     string
	Completed   bool // 是否播到可播区间终点（决定 end=playend / interrupt）
}

// ErrNotLoggedIn 表示没有 MUSIC_U（未登录 / 凭据被登出）。
var ErrNotLoggedIn = errors.New("未登录网易云（缺少 MUSIC_U）")

// ReportPlay 上报一次播放。成功 = 两条记录都被服务端按文件名确认。
func (n *Netease) ReportPlay(ctx context.Context, rep PlayReport) error {
	if n == nil || n.jar == nil {
		return errors.New("网易云未初始化")
	}
	if rep.SongID <= 0 || rep.PlayedSec <= 0 {
		return errors.New("播放记录不完整（songID/时长）")
	}
	cookies := n.clientlogCookies()
	if cookies["MUSIC_U"] == "" {
		return ErrNotLoggedIn
	}
	vipType := n.cookieValue("vipType")

	meta, _ := json.Marshal(cookies)
	now := time.Now()

	// 两条记录分开发：服务端按文件名逐条确认，失败能定位到是哪一条。
	var errs []error
	for _, ev := range []string{"_plv", "_pld"} {
		body := buildPlaybackRecord(ev, rep, now, vipType)
		if err := uploadPlaybackLog(ctx, meta, body, cookies); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ev, err))
		}
	}
	return errors.Join(errs...)
}

func buildPlaybackRecord(event string, rep PlayReport, now time.Time, vipType string) []byte {
	played := rep.PlayedSec
	if wrapped := rep.DurationSec; wrapped > 0 && played > wrapped {
		played = wrapped
	}
	duration := rep.DurationSec
	if duration < 0 {
		duration = 0
	}
	// 来源 id 必须真的是歌单/专辑 id。**绝不能回退成歌曲 id**：服务端会把
	// sourceId 当资源 id 记进「最近播放」，于是歌单列表里凭空多出一个
	// 「播放了歌单 <歌曲id>」的条目（实测：晴天 186016 变成歌单《1》）。
	// 不知道来源就填 0（桌面客户端的 search/daily 场景也是这么填的）。
	sourceID := rep.SourceID
	if sourceID < 0 {
		sourceID = 0
	}

	fields := map[string]any{
		"mode":              "circulation",
		"download":          0,
		"alg":               "",
		"status":            "front",
		"id":                strconv.FormatInt(rep.SongID, 10),
		"type":              "song",
		"is_listentogether": 0,
		"source":            "list",
		"is_heart":          0,
		"resource_ratio":    "",
		"resource_time":     duration,
		"vipType":           vipType,
		"fee":               0,
		"file":              4,
		"rightSource":       0,
		"sourceId":          strconv.FormatInt(sourceID, 10),
		"sourcetype":        "track",
		"libra_abt":         "",
		"channel":           "netease",
		"curStartChannel":   "",
	}
	if rep.Quality != "" {
		fields["bitrate_level"] = rep.Quality
	}
	if event == "_plv" {
		fields["musiceffect_id"] = ""
		fields["app_mode"] = 2
	} else {
		fields["time"] = played
		fields["realtime"] = played
		fields["musiceffect_id"] = "1001"
		fields["app_mode"] = 1
		fields["lyriceffect"] = "default"
		fields["displayMode"] = "classic"
		if rep.Completed {
			fields["end"] = "playend"
		} else {
			fields["end"] = "interrupt"
		}
	}
	js, _ := json.Marshal(fields)
	return []byte(fmt.Sprintf("%d\x01%s\x01%s", now.Unix(), event, js))
}

// clientlogCookies 构造桌面端身份的 cookie 集合（也直接作为 NCBL meta）。
//
// 只在 clientlog 请求里用，不写回 jar：jar 里 os 可能是 ios/android，
// 混进 NCBL 的加密元数据会让服务端按错误的客户端类型校验。
func (n *Netease) clientlogCookies() map[string]string {
	raw := n.jarSnapshot()
	get := func(k, def string) string {
		if v := raw[k]; v != "" {
			return v
		}
		return def
	}
	deviceID := raw["deviceId"]
	if deviceID == "" {
		deviceID = raw["sDeviceId"]
	}
	if deviceID == "" {
		deviceID = n.deviceID
	}
	return map[string]string{
		"JSESSIONID-WYYY": raw["JSESSIONID-WYYY"],
		"MUSIC_U":         raw["MUSIC_U"],
		"NMTID":           raw["NMTID"],
		"WEVNSM":          get("WEVNSM", "1.0.0"),
		"WNMCID":          get("WNMCID", randomWNMCID(deviceID)),
		"__csrf":          raw["__csrf"],
		"_iuqxldmzr_":     "33",
		"_ntes_nnid":      get("_ntes_nnid", ","),
		"_ntes_nuid":      raw["_ntes_nuid"],
		"appver":          desktopVersion + "." + desktopVersionCode,
		"channel":         "netease",
		"clientSign":      raw["clientSign"],
		"deviceId":        deviceID,
		"mode":            "",
		"ntes_kaola_ad":   "1",
		"os":              "pc",
		"osver":           desktopOSVer,
	}
}

func (n *Netease) jarSnapshot() map[string]string {
	out := map[string]string{}
	if n.jar == nil {
		return out
	}
	// clientlog3 与 music.163.com 同父域，Jar.Cookies 会按父域回退取到 MUSIC_U。
	u := &url.URL{Scheme: "https", Host: "clientlog3.music.163.com"}
	for _, c := range n.jar.Cookies(u) {
		out[c.Name] = c.Value
	}
	return out
}

func (n *Netease) cookieValue(name string) string {
	return n.jarSnapshot()[name]
}

func randomWNMCID(deviceID string) string {
	prefix := deviceID
	if len(prefix) > 6 {
		prefix = prefix[:6]
	}
	if prefix == "" {
		prefix = randomHex(3)
	}
	return strings.ToLower(prefix) + "." + strconv.FormatInt(time.Now().UnixMilli(), 10) + ".01.0"
}

// uploadPlaybackLog 发一个 NCBL 容器，并要求服务端回执里出现本次文件名。
func uploadPlaybackLog(ctx context.Context, meta, body []byte, cookies map[string]string) error {
	packet, err := ncblEncode(meta, body, ncblParams{})
	if err != nil {
		return err
	}
	filename := fmt.Sprintf("op_%05d_0_%d", 10000+randInt(90000), 1+randUint32())
	boundary := randomHex(16)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.SetBoundary(boundary); err != nil {
		return err
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	h.Set("Content-Type", "multipart/form-data")
	if _, err := mw.CreatePart(h); err != nil {
		return err
	}
	if _, err := buf.Write(packet); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	payload := buf.Bytes()
	post := func(target string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		req.Header.Set("Referer", clientlogReferer)
		req.Header.Set("User-Agent", clientlogUA)
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.8")
		req.Header.Set("Cookie", cookieHeader(cookies))
		return clientlogClient.Do(req)
	}

	var resp *http.Response
	if clientlogPrimaryDown.Load() {
		resp, err = post(clientlogFallbackURL)
	} else {
		resp, err = post(clientlogUploadURL)
		if err != nil {
			// TLS/连接层失败：换官方备用域名重试一次（包体一字不改）。
			clientlogPrimaryDown.Store(true)
			resp, err = post(clientlogFallbackURL)
		}
	}
	if err != nil {
		return fmt.Errorf("请求 clientlog 上传端点失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("clientlog HTTP %d: %s", resp.StatusCode, util.Snippet(raw))
	}

	var parsed struct {
		Code any            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("clientlog 回执不是 JSON: %s", util.Snippet(raw))
	}
	if code := util.AsInt(parsed.Code); code != 200 {
		return fmt.Errorf("clientlog 拒绝（code=%d, rate=%v）", code, parsed.Data["rate"])
	}
	if !containsString(parsed.Data["successfiles"], filename) {
		return fmt.Errorf("回执未确认文件名 %s（data=%v）", filename, parsed.Data)
	}
	return nil
}

func containsString(v any, want string) bool {
	switch vv := v.(type) {
	case []any:
		for _, item := range vv {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	case []string:
		for _, s := range vv {
			if s == want {
				return true
			}
		}
	case string:
		return vv == want
	}
	return false
}

func cookieHeader(cookies map[string]string) string {
	keys := make([]string, 0, len(cookies)+1)
	all := make(map[string]string, len(cookies)+1)
	for k, v := range cookies {
		all[k] = v
		keys = append(keys, k)
	}
	all["__remember_me"] = "true"
	keys = append(keys, "__remember_me")
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(all[k])
	}
	return b.String()
}

func randInt(n int) int {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		return int(time.Now().UnixNano() % int64(n))
	}
	return int(uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3])) % n
}

func randUint32() uint32 {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		return uint32(time.Now().UnixNano())
	}
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
