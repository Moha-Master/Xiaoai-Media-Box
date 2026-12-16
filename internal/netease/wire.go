// 自建的 weapi 传输层。
//
// 为什么不用库发：
//   - `util.chooseUserAgent` 是二值的（只认 "mobile"，其余一律替换成 Mac Chrome），
//     所以**任何自定义 UA 都发不出去**——而这正是「以哪个客户端身份请求」的核心变量。
//   - `util.CallWeapi` → `NewRequest` 连 `os`/`appver` header 都不带（服务端眼里等于网页端）。
//   - `util.CreateRequest` 把 jar 全量 cookie 和一份追加的 os/appver 一起 SetCookie，
//     造成 **同名 cookie 重复出现**、顺序也不稳定。做身份实验时这个噪声足以淹没结论
//     （实测过：仅多塞一个无关 cookie 就能改变返回结果，无法解释，正是这个机制的残留）。
//
// 本层的约定：Cookie 头**自己拼**——同名以身份表为准覆盖 jar 的值，每个名字只出现一次，
// 未覆盖的按键名排序，保证同样的输入发出逐字节相同的请求。
//
// 另外顺手解决了库的老毛病：CreateRequest 在非 200 时把含 MUSIC_U 的完整 cookie 打进
// stderr。这里错误信息只带状态码和响应片段，永不输出 cookie。

package netease

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
	musicutil "github.com/go-musicfox/netease-music/util"
)

// weapiHost 只允许这个主机，避免调用方把 path 拼成别的域还顺带带上凭据。
const weapiHost = "https://music.163.com"

// weapiBase 是可覆盖的实际请求地址，单测指向 httptest 服务器。
// 生产永远等于 weapiHost，抽出来只是为了能把「发出去的请求长什么样」测清楚。
var weapiBase = weapiHost

// wireClient 故意**不挂 Jar**：Cookie 头由 buildCookie 自己拼一次到底。
// 若再让 http.Client 从 Jar 追加一份，就重新引入了库里那个「同名 cookie 出现两次」
// 的问题——那正是之前身份实验出现无法解释结果的来源。超时靠调用方的 ctx 控制。
var wireClient = func() *http.Client { return &http.Client{} }

// KV 是有序的 header / cookie 覆盖项。用切片而不是 map，是为了让发出的请求可复现。
type KV struct {
	K, V string
}

// Identity 是一套客户端身份。
//
// Header 里除 User-Agent 外，网易云移动端还会读 os / appver / deviceId / channel 等；
// Cookie 同名项会**覆盖** jar 里的值（jar 里的值是登录时带进来的，测别的客户端身份时必须覆盖掉）。
//
// Drop 是「把这个 cookie 从请求里彻底去掉」，与 Cookie 里给空值是**两件事**：
// 实测 `os=`（空值）会被上游判成非法身份直接回 code=-110，而完全没有 os 则按网页端处理。
type Identity struct {
	Name   string
	Header []KV
	Cookie []KV
	Drop   []string
}

// get 取身份表里的某个值（不存在返回 ""）。
func (id Identity) get(list []KV, name string) string {
	for _, kv := range list {
		if kv.K == name {
			return kv.V
		}
	}
	return ""
}

// 已知可用的客户端 UA 来源标注在各条目上；没有实证的写成 TODO 并在注释里说明，
// 免得下次有人把猜测当事实。
var (
	// IdentityWeb 网页端：不发 os/appver，UA 用浏览器。实测**只给 30 秒试听**。
	IdentityWeb = Identity{
		Name: "web",
		Header: []KV{
			{"User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36 Edg/124.0.0.0"},
		},
		// 必须「去掉」而不是置空：给 os= 空值会被上游判成非法身份回 -110，
		// 完全不带 os/appver 才是真正的网页端。
		Drop: []string{"os", "appver", "channel", "versioncode", "osver"},
	}

	// IdentityAndroid 网易云安卓客户端。UA 取自 musicfox v1.7.0 的
	// util/xeapi.go:xeapiAndroidUA（库作者从真实客户端扒的，可信）。
	IdentityAndroid = Identity{
		Name: "android",
		Header: []KV{
			{"User-Agent", "NeteaseMusic/9.5.61.260802021928(9005061);Dalvik/2.1.0 (Linux; U; Android 12; HBN-AL00 Build/cd737a2.0)"},
			{"os", "android"},
			{"appver", "9.5.61"},
			{"channel", "default"},
			{"versioncode", "1004021"},
			{"osver", "12"},
		},
		Cookie: []KV{{"os", "android"}, {"appver", "9.5.61"}, {"channel", "default"}, {"versioncode", "1004021"}, {"osver", "12"}},
	}

	// IdentityIOS 网易云 iOS 客户端。appver 取自库的 util.iosAppVersion。
	IdentityIOS = Identity{
		Name: "ios",
		Header: []KV{
			{"User-Agent", "NeteaseMusic/9.0.65 (iPhone; iOS 17.4.1; Scale/3.00)"},
			{"os", "ios"},
			{"appver", "9.0.65"},
			{"osver", "17.4.1"},
		},
		Cookie: []KV{{"os", "ios"}, {"appver", "9.0.65"}, {"osver", "17.4.1"}},
	}

	// IdentityPCClient 网易云音乐**桌面客户端**（不是网页）。
	// TODO 待证：桌面客户端的真实 UA 字符串没有可靠来源，这里按 Electron 常见形态拼。
	// os=pc / appver=3.1.35.205293 / channel=netease 这一组参数来自 scrobble（实测能入账）。
	IdentityPCClient = Identity{
		Name: "pc-client",
		Header: []KV{
			{"User-Agent", "Mozilla/5.0 (Windows NT 10.0; WOW64) AppleWebKit/537.36 (KHTML, like Gecko)  NetEaseMusic/3.1.35.205293 Chrome/108.0.5359.215 Electron/22.3.27 Safari/537.36"},
			{"os", "pc"},
			{"appver", "3.1.35.205293"},
			{"channel", "netease"},
		},
		Cookie: []KV{{"os", "pc"}, {"appver", "3.1.35.205293"}, {"channel", "netease"}},
	}
)

// AllIdentities 是身份矩阵的顺序，探针与文档都用它，避免各处手写清单走样。
func AllIdentities() []Identity {
	return []Identity{IdentityWeb, IdentityAndroid, IdentityIOS, IdentityPCClient}
}

// weapiPost 以指定身份发一个 weapi 请求，返回原始响应体。
//
// path 形如 "/weapi/song/enhance/player/url/v1"。data 不含 csrf_token，这里自己补。
func (n *Netease) weapiPost(ctx context.Context, id Identity, path string, data map[string]string) ([]byte, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("path 必须以 / 开头：%q", path)
	}
	full := weapiBase + path
	u, err := url.Parse(full)
	if err != nil {
		return nil, err
	}

	// 注意：n.jar 是 *auth.Jar，直接传进 http.CookieJar 形参会得到「装了指针的接口」，
	// 即使指针为 nil，接口也不等于 nil，里面的 `if jar == nil` 判不住 —— 必须在这里
	// 用具体类型先判空（单测 TestWeapiPostRequestShape 就是踩到这个才写下的）。
	var cookies http.CookieJar
	if n.jar != nil {
		cookies = n.jar
	}

	// 与库一致：weapi 需要把 csrf_token 一起签进去，值取自 jar 的 __csrf。
	payload := make(map[string]string, len(data)+1)
	for k, v := range data {
		payload[k] = v
	}
	payload["csrf_token"] = cookieFromJar(cookies, u, "__csrf")

	enc := musicutil.Weapi(payload)
	form := url.Values{}
	for k, v := range enc {
		form.Set(k, v)
	}

	return n.doPost(ctx, id, full, form.Encode())
}

// postPlain 发一个明文表单 POST（不签名、不加密）。
//
// 绝大多数接口走 weapiPost（签名），但少数端点上游同时接受明文：
// 「看广告免费听」的权益查询（/api/ad/homepage/free/tab/extend/v2）就是其中之一
// （2026-12-16 实测，明文在 music.163.com / interface3 上都回完整 data）。
// 明文这条不碰库的全局 jar，也就不会踩 xeapi 的坑——那条安卓通道一旦收到登录 jar
// 里的 os=pc cookie 会静默返回 HTTP 200 + 空体（见 wire_matrix_live_test.go）。
// 我们只查询、不领取，所以用明文 + 自己的身份层最省事。
func (n *Netease) postPlain(ctx context.Context, id Identity, full string, data map[string]string) ([]byte, error) {
	form := url.Values{}
	for k, v := range data {
		form.Set(k, v)
	}
	return n.doPost(ctx, id, full, form.Encode())
}

// doPost 发送一个已编码好的表单 POST：统一负责身份 header、cookie 拼装与响应读取。
// weapiPost（签名）与 postPlain（明文）共用这一层，保证两者发出去的 UA/Cookie 完全一致。
func (n *Netease) doPost(ctx context.Context, id Identity, full, body string) ([]byte, error) {
	u, err := url.Parse(full)
	if err != nil {
		return nil, err
	}
	// 注意：n.jar 是 *auth.Jar，直接传进 http.CookieJar 形参会得到「装了指针的接口」，
	// 即使指针为 nil，接口也不等于 nil，里面的 `if jar == nil` 判不住 —— 必须在这里
	// 用具体类型先判空（单测 TestWeapiPostRequestShape 就是踩到这个才写下的）。
	var cookies http.CookieJar
	if n.jar != nil {
		cookies = n.jar
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, full, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", weapiHost+"/")
	for _, kv := range id.Header {
		if kv.K == "Cookie" {
			continue // Cookie 由下面自己拼，不接受覆盖
		}
		req.Header.Set(kv.K, kv.V)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Mozilla/5.0")
	}
	cookie, err := buildCookie(cookies, u, id.Cookie, id.Drop)
	if err != nil {
		return nil, err
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := wireClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// 上限 4MB：这些接口正常响应都在几十 KB 到几百 KB，超了就是上游异常，别让它撑爆内存。
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	// 错误信息只带状态码与响应片段，**绝不输出请求头/Cookie**（库在这里会泄 MUSIC_U）。
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s HTTP %d: %s", u.Path, resp.StatusCode, util.Snippet(respBody))
	}
	// code 字段可能是字符串（上游失败时常回 "500"），交给调用方用 flexInt 判，这里不拦。
	return respBody, nil
}

// buildCookie 拼 Cookie 头：jar 为基础，drop 里的名字彻底移除，over 同名覆盖，
// 每个名字只出现一次。
//
// 顺序规则（保证可复现）：先按 over 的声明顺序，其余 jar cookie 按键名升序。
func buildCookie(jar http.CookieJar, u *url.URL, over []KV, drop []string) (string, error) {
	dropped := make(map[string]bool, len(drop))
	for _, name := range drop {
		dropped[name] = true
	}
	if jar == nil {
		return joinPairs(over)
	}
	base := jar.Cookies(u)
	byName := make(map[string]string, len(base)+len(over))
	for _, c := range base {
		if dropped[c.Name] {
			continue
		}
		byName[c.Name] = c.Value
	}
	pairs := make([]KV, 0, len(byName)+len(over))
	seen := make(map[string]bool, len(over))
	for _, kv := range over {
		if seen[kv.K] {
			continue // 身份表内部写重了，以第一条为准
		}
		seen[kv.K] = true
		pairs = append(pairs, kv)
		byName[kv.K] = kv.V
	}
	rest := make([]string, 0, len(byName))
	for k := range byName {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		pairs = append(pairs, KV{k, byName[k]})
	}
	return joinPairs(pairs)
}

func joinPairs(pairs []KV) (string, error) {
	out := make([]string, 0, len(pairs))
	for _, kv := range pairs {
		if kv.K == "" {
			return "", fmt.Errorf("cookie 名不能为空")
		}
		// 空值仍要发出去（身份测试里「把 os 置空」本身就是被测对象），但不能带非法字符。
		if strings.ContainsAny(kv.K, "()<>@,;:\\\"/[]?={} \t") {
			return "", fmt.Errorf("cookie 名 %q 含非法字符", kv.K)
		}
		if strings.ContainsAny(kv.V, ",;\"") {
			return "", fmt.Errorf("cookie %q 的值含未转义字符", kv.K)
		}
		out = append(out, kv.K+"="+kv.V)
	}
	return strings.Join(out, "; "), nil
}

func cookieFromJar(jar http.CookieJar, u *url.URL, name string) string {
	if jar == nil {
		return ""
	}
	for _, c := range jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// decodeWireJSON 把响应解成通用 map（探针用；正式代码不该依赖它）。
func decodeWireJSON(body []byte) (map[string]any, error) {
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("响应不是合法 JSON：%w: %s", err, util.Snippet(body))
	}
	return out, nil
}
