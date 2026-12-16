package netease

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/auth"
	"github.com/go-musicfox/netease-music/service"
)

func TestBuildCookieOverridesJar(t *testing.T) {
	u, _ := url.Parse("https://music.163.com/weapi/x")
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, []*http.Cookie{
		{Name: "MUSIC_U", Value: "secret-login"},
		{Name: "os", Value: "android"},
		{Name: "appver", Value: "9.5.61"},
		{Name: "deviceId", Value: "DEV1"},
	})

	got, err := buildCookie(jar, u, []KV{{"os", ""}, {"appver", "3.1.35"}}, nil)
	if err != nil {
		t.Fatalf("拼接失败：%v", err)
	}

	parts := strings.Split(got, "; ")
	seen := map[string]int{}
	for _, p := range parts {
		name, _, _ := strings.Cut(p, "=")
		seen[name]++
	}
	// 每个名字只许出现一次——库那边会重复发 os/appver，正是身份实验里
	// 「多塞一个无关 cookie 就改变结果」的来源。
	for name, n := range seen {
		if n > 1 {
			t.Errorf("cookie %q 出现 %d 次（必须唯一）：%s", name, n, got)
		}
	}
	if !strings.Contains(got, "os=;") && !strings.HasSuffix(got, "os=") {
		t.Errorf("身份表的 os 空值没有覆盖 jar 的 android：%s", got)
	}
	if !strings.Contains(got, "appver=3.1.35") {
		t.Errorf("appver 覆盖失败：%s", got)
	}
	if !strings.Contains(got, "MUSIC_U=secret-login") {
		t.Errorf("jar 里的登录态丢了：%s", got)
	}
	// 覆盖项按声明顺序在最前，其余按键名升序——保证同样的输入发出同一串头。
	if !strings.HasPrefix(got, "os=; appver=3.1.35; ") {
		t.Errorf("Cookie 头顺序不稳定（应覆盖项在前、其余升序）：%s", got)
	}
}

// Drop 必须「彻底去掉」而不是「发空值」——两者在上游眼里完全不同：
// os= 空值被判非法身份回 code=-110，完全不带 os 才按网页端处理。
// 生产 jar 里带着 os=pc，所以测网页端行为时必须靠 Drop。
func TestBuildCookieDropRemovesCookie(t *testing.T) {
	u, _ := url.Parse("https://music.163.com/weapi/x")
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, []*http.Cookie{
		{Name: "MUSIC_U", Value: "secret"},
		{Name: "os", Value: "pc"},
		{Name: "appver", Value: "2.7.1.198277"},
		{Name: "channel", Value: "netease"},
	})

	got, err := buildCookie(jar, u, nil, []string{"os", "appver", "channel"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"os", "appver", "channel"} {
		if strings.Contains(got, name+"=") {
			t.Errorf("Drop 没生效，%q 仍在 Cookie 头里：%s", name, got)
		}
	}
	if !strings.Contains(got, "MUSIC_U=secret") {
		t.Errorf("登录态被误删：%s", got)
	}
	// 身份表里显式给的值优先于 Drop（否则没法用同一个 jar 覆盖出移动端身份）
	got2, err := buildCookie(jar, u, []KV{{"os", "android"}}, []string{"os"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got2, "os=android") {
		t.Errorf("显式覆盖应优先于 Drop：%s", got2)
	}
}

func TestBuildCookieNilJar(t *testing.T) {
	u, _ := url.Parse("https://music.163.com/weapi/x")
	got, err := buildCookie(nil, u, []KV{{"os", "ios"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "os=ios" {
		t.Errorf("无 jar 时应只发身份表内容，实得 %q", got)
	}
	// 空身份表 + 空 jar 不能发出一个空的 Cookie 头
	empty, err := buildCookie(nil, u, nil, nil)
	if err != nil || empty != "" {
		t.Errorf("无 cookie 时应返回空串，实得 %q err=%v", empty, err)
	}
}

func TestJoinPairsRejectsIllegalNames(t *testing.T) {
	cases := [][]KV{
		{{"bad,name", "v"}},
		{{"", "v"}},
		{{"os", "a;b"}}, // 值里的分隔符会把一个 cookie 拆成两个
		{{"os", `a"b`}},
	}
	for _, c := range cases {
		if _, err := joinPairs(c[0:1]); err == nil {
			t.Errorf("%+v 应当被拒", c[0])
		}
	}
}

// weapiPost 的线级行为：请求可复现、签名到位、错误不带凭据。
func TestWeapiPostRequestShape(t *testing.T) {
	var (
		gotForm    url.Values
		gotUA      string
		gotOS      string
		gotAppver  string
		gotCookie  string
		gotCType   string
		gotReferer string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.PostForm
		gotUA = r.Header.Get("User-Agent")
		gotOS = r.Header.Get("os")
		gotAppver = r.Header.Get("appver")
		gotCookie = r.Header.Get("Cookie")
		gotCType = r.Header.Get("Content-Type")
		gotReferer = r.Header.Get("Referer")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"data":[]}`))
	}))
	defer srv.Close()

	old := weapiBase
	weapiBase = srv.URL
	defer func() { weapiBase = old }()

	n := &Netease{}
	// 身份表里放两个可辨认的标记值，下面用它们验「错误不泄露 cookie」
	id := Identity{
		Name:   "test-android",
		Header: []KV{{"User-Agent", "NeteaseMusic/test"}, {"os", "android"}, {"appver", "9.5.61"}},
		Cookie: []KV{{"os", "android"}, {"appver", "MARK-APPVER-42"}},
	}
	body, err := n.weapiPost(context.Background(), id, "/weapi/song/enhance/player/url/v1",
		map[string]string{"ids": "[108914]", "level": "exhigh", "encodeType": "mp3"})
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	if !strings.Contains(string(body), `"code":200`) {
		t.Errorf("响应体原样返回才对，实得 %s", body)
	}
	if gotCType != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type=%q", gotCType)
	}
	if gotUA != "NeteaseMusic/test" {
		t.Errorf("自定义 UA 被改了：%q——本层存在的意义就是 UA 可控", gotUA)
	}
	if gotOS != "android" || gotAppver != "9.5.61" {
		t.Errorf("os/appver header = %q/%q", gotOS, gotAppver)
	}
	if !strings.Contains(gotReferer, "music.163.com") {
		t.Errorf("Referer=%q", gotReferer)
	}
	// weapi 签名产物只有 params + encSecKey
	if gotForm.Get("params") == "" || gotForm.Get("encSecKey") == "" {
		t.Errorf("签名缺失，表单键：%v", map[string]bool{"params": gotForm.Get("params") != "", "encSecKey": gotForm.Get("encSecKey") != ""})
	}
	if !strings.Contains(gotCookie, "MARK-APPVER-42") {
		t.Errorf("Cookie 头没带上身份表的 appver：%q", gotCookie)
	}
	for _, name := range []string{"os", "appver"} {
		if strings.Count(gotCookie, name+"=") > 1 {
			t.Errorf("Cookie 头里 %s 重复出现：%q", name, gotCookie)
		}
	}
}

// 上游报错时，错误信息只能有状态码和响应片段，不能把凭据带出来。
// 库的 CreateRequest 在这里会连 resCookies 一起打进日志（含 MUSIC_U）。
func TestWeapiPostErrorDoesNotLeakCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":500,"message":"内部错误"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	old := weapiBase
	weapiBase = srv.URL
	defer func() { weapiBase = old }()

	n := &Netease{}
	id := Identity{
		Name:   "leak-check",
		Header: []KV{{"User-Agent", "x"}, {"os", "android"}},
		// 用标记值冒充凭据：断言它们不会出现在 error 字符串里
		Cookie: []KV{{"MUSIC_U", "MUSIC-U-LEAK-CANARY"}, {"appver", "APPVER-LEAK-CANARY"}},
	}
	_, err := n.weapiPost(context.Background(), id, "/weapi/song/enhance/player/url/v1",
		map[string]string{"ids": "[1]"})
	if err == nil {
		t.Fatal("非 200 必须报错")
	}
	msg := err.Error()
	for _, canary := range []string{"MUSIC-U-LEAK-CANARY", "APPVER-LEAK-CANARY", "Cookie"} {
		if strings.Contains(msg, canary) {
			t.Errorf("错误信息泄露了 %q：%s", canary, msg)
		}
	}
	if !strings.Contains(msg, "500") {
		t.Errorf("错误信息应包含状态码：%s", msg)
	}
}

func TestWeapiPostRejectsBadPath(t *testing.T) {
	n := &Netease{}
	if _, err := n.weapiPost(context.Background(), IdentityWeb, "weapi/x", nil); err == nil {
		t.Error("path 不以 / 开头应当直接拒绝（防止拼成任意主机）")
	}
}

// 身份表必须两两可区分，否则「身份矩阵」测了个寂寞。
func TestIdentitiesAreDistinct(t *testing.T) {
	list := AllIdentities()
	if len(list) < 4 {
		t.Fatalf("至少要有 web/android/ios/pc-client 四组，实得 %d", len(list))
	}
	type sig struct{ ua, os string }
	seen := map[sig]string{}
	for _, id := range list {
		s := sig{ua: id.get(id.Header, "User-Agent"), os: id.get(id.Header, "os")}
		if prev, ok := seen[s]; ok {
			t.Errorf("身份 %s 与 %s 的 UA+os 完全相同，矩阵无法区分", prev, id.Name)
		}
		seen[s] = id.Name
		if id.Name == "" {
			t.Error("身份必须有 Name")
		}
	}
	// web 身份的关键就是「不发 os/appver」，别哪天被顺手填上
	web := IdentityWeb
	if web.get(web.Header, "os") != "" || web.get(web.Header, "appver") != "" {
		t.Error("IdentityWeb 不该带 os/appver header，否则测不出网页端行为")
	}
}

// IdentityByName 是配置项 netease_identity 的解析入口：认识的名字必须一一对上，
// 不认识的一律回退 pc-client 并由 ok=false 让调用方打日志（不能静默换成别的身份）。
func TestIdentityByName(t *testing.T) {
	for _, want := range AllIdentities() {
		got, ok := IdentityByName(want.Name)
		if !ok {
			t.Errorf("%q 应当能被识别", want.Name)
		}
		if got.Name != want.Name {
			t.Errorf("%q 解析成了 %q", want.Name, got.Name)
		}
	}
	for _, bad := range []string{"", "PC-Client", "pc", "desktop", "android "} {
		got, ok := IdentityByName(bad)
		if ok {
			t.Errorf("%q 不该被识别", bad)
		}
		if got.Name != IdentityPCClient.Name {
			t.Errorf("%q 应回退 pc-client，实得 %q", bad, got.Name)
		}
	}
}

// 零值 Netease（单测里常见）必须也有确定身份，否则取直链会发出「什么身份都没有」的请求，
// 那正是之前一直被按网页端结算、VIP 曲只给试听的原因。
func TestIdentityDefaultsToPCClient(t *testing.T) {
	n := &Netease{}
	if got := n.identityOrDefault(); got.Name != IdentityPCClient.Name {
		t.Errorf("零值应回退 pc-client，实得 %q", got.Name)
	}
	// 未知名字不应该把已有身份改掉（配置写错时按旧身份继续跑，而不是退化成网页端）
	n.SetIdentity("android")
	n.SetIdentity("typo-whatever")
	if n.identityOrDefault().Name != IdentityAndroid.Name {
		t.Errorf("未知名字不应覆盖已有身份，实得 %q", n.identityOrDefault().Name)
	}
}

// songURLRequest 必须走自建 wire 层并带上「客户端身份」的 os/appver header。
// 这是整条链路的开关：库的 SongUrlV1Service 不发这两个 header，VIP 曲永远只给试听。
func TestSongURLRequestSendsClientIdentity(t *testing.T) {
	type capture struct {
		path    string
		os      string
		appver  string
		ua      string
		cookie  string
		hasForm bool
	}
	var got capture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = capture{
			path:    r.URL.Path,
			os:      r.Header.Get("os"),
			appver:  r.Header.Get("appver"),
			ua:      r.Header.Get("User-Agent"),
			cookie:  r.Header.Get("Cookie"),
			hasForm: r.PostForm.Get("params") != "" && r.PostForm.Get("encSecKey") != "",
		}
		_, _ = w.Write([]byte(`{"code":200,"data":[]}`))
	}))
	defer srv.Close()

	old := weapiBase
	weapiBase = srv.URL
	defer func() { weapiBase = old }()

	n := &Netease{}
	// 内存 jar（不落盘）：路径为空时 NewJar 就是一个纯内存实现。
	// 注意 jar 是按 host 查的，而 weapiBase 在测试里指向 httptest，所以这里按 weapiBase 的
	// host 塞 cookie（生产环境两者都是 music.163.com，行为一致）。
	u, _ := url.Parse(weapiBase)
	memJar := auth.NewJar("", "")
	memJar.SetCookies(u, []*http.Cookie{
		{Name: "MUSIC_U", Value: "login"},
		{Name: "os", Value: "pc"},
		{Name: "appver", Value: "2.7.1.198277"},
	})
	n.jar = memJar
	n.SetIdentity("android")

	body, err := n.songURLRequest([]int64{108914, 210049}, service.SongQualityLevel("exhigh"), "mp3")
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	if !strings.Contains(string(body), `"code":200`) {
		t.Errorf("响应体应原样返回：%s", body)
	}
	if got.path != "/weapi/song/enhance/player/url/v1" {
		t.Errorf("path=%q", got.path)
	}
	if !got.hasForm {
		t.Error("没有带上 weapi 签名字段（params/encSecKey）")
	}
	if got.os != "android" || got.appver != "9.5.61" {
		t.Errorf("身份 header 没发出去：os=%q appver=%q", got.os, got.appver)
	}
	if !strings.Contains(got.ua, "NeteaseMusic/") {
		t.Errorf("UA 不是安卓客户端：%q", got.ua)
	}
	if !strings.Contains(got.cookie, "MUSIC_U=login") {
		t.Errorf("登录态丢了：%q", got.cookie)
	}
	if strings.Contains(got.cookie, "os=pc") {
		t.Errorf("jar 的 os=pc 没被身份覆盖：%q", got.cookie)
	}

	// 切到网页端：身份表既无 os/appver header，也要把 jar 里的这两个 cookie 去掉
	got = capture{}
	n.SetIdentity("web")
	if _, err := n.songURLRequest([]int64{1}, service.SongQualityLevel("exhigh"), "mp3"); err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	if got.os != "" || got.appver != "" {
		t.Errorf("网页端不该发 os/appver header：os=%q appver=%q", got.os, got.appver)
	}
	for _, name := range []string{"os=", "appver="} {
		if strings.Contains(got.cookie, name) {
			t.Errorf("网页端 Cookie 里仍有 %s：%q", name, got.cookie)
		}
	}
}
