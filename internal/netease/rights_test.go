package netease

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// 权益查询走明文表单（不碰库的全局 jar / xeapi），这里把「发出去的请求长什么样」
// 与「响应怎么解析」钉住：路径、entrance、身份 header 与 cookie、剩余时长/到期时间。
func TestListeningRightsRequestAndParse(t *testing.T) {
	const serverBody = `{
		"code": 200,
		"data": {
			"title": "免费听时长剩余",
			"rightsRemainingTime": 85869940,
			"rightsEndTime": 1797475772454,
			"actionTitle": "领30分钟",
			"status": "UNLOCK",
			"rightsUpperLimit": false
		}
	}`

	var (
		gotMethod string
		gotPath   string
		gotForm   string
		gotOS     string
		gotAppver string
		gotCookie string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = r.ParseForm()
		gotForm = r.PostForm.Get("entrance")
		gotOS = r.Header.Get("os")
		gotAppver = r.Header.Get("appver")
		gotCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(serverBody))
	}))
	defer srv.Close()

	old := listeningRightsURL
	listeningRightsURL = srv.URL + "/api/ad/homepage/free/tab/extend/v2"
	defer func() { listeningRightsURL = old }()

	n := &Netease{identity: Identity{
		Name:   "test-android",
		Header: []KV{{"User-Agent", "NeteaseMusic/test"}, {"os", "android"}, {"appver", "9.5.61"}},
		Cookie: []KV{{"os", "android"}, {"appver", "MARK-APPVER-42"}},
	}}

	got, err := n.ListeningRights(context.Background())
	if err != nil {
		t.Fatalf("查询失败：%v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method=%q", gotMethod)
	}
	if gotPath != "/api/ad/homepage/free/tab/extend/v2" {
		t.Errorf("path=%q", gotPath)
	}
	if gotForm != "FREE_LISTEN_RN" {
		t.Errorf("entrance=%q", gotForm)
	}
	if gotOS != "android" || gotAppver != "9.5.61" {
		t.Errorf("身份 header 没带上：os=%q appver=%q", gotOS, gotAppver)
	}
	if !strings.Contains(gotCookie, "MARK-APPVER-42") {
		t.Errorf("身份 cookie 没带上：%q", gotCookie)
	}
	if got.RemainingMs != 85869940 {
		t.Errorf("剩余时长解析错：%+v", got)
	}
	if got.Title != "免费听时长剩余" || got.ActionTitle != "领30分钟" || got.Status != "UNLOCK" {
		t.Errorf("文本字段解析错：%+v", got)
	}
}

// 上游失败态（code 是字符串）与空响应都要变成可读的错误，而不是静默返回零值。
func TestListeningRightsErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"空响应", ``, "空响应"},
		{"失败 code 是字符串", `{"success":false,"code":"500"}`, "code=500"},
		{"非法 JSON", `<html>nginx</html>`, "解析失败"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()

			old := listeningRightsURL
			listeningRightsURL = srv.URL + "/api/ad/homepage/free/tab/extend/v2"
			defer func() { listeningRightsURL = old }()

			_, err := (&Netease{}).ListeningRights(context.Background())
			if err == nil {
				t.Fatal("期望报错，实际成功")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误信息应包含 %q，实得 %v", c.want, err)
			}
		})
	}
}

// 联网验证生产方法本身：走真实账号与明文端点，确认读数能拿到（默认跳过）。
// 跑法：XMB_LIVE=1 go test ./internal/netease/ -run LiveListeningRightsProduction -v -count=1
func TestLiveListeningRightsProduction(t *testing.T) {
	if os.Getenv("XMB_LIVE") == "" {
		t.Skip("联网测试：XMB_LIVE=1 go test ./internal/netease/ -run LiveListeningRightsProduction -v")
	}
	n := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := n.ListeningRights(ctx)
	if err != nil {
		t.Fatalf("权益查询失败：%v", err)
	}
	t.Logf("权益：%s → 剩余 %v（%.1f 小时），status=%s，CTA=%q",
		got.Title, (time.Duration(got.RemainingMs) * time.Millisecond).Truncate(time.Second),
		float64(got.RemainingMs)/3_600_000, got.Status, got.ActionTitle)
	if got.RemainingMs < 0 {
		t.Fatalf("剩余时长不应为负：%d", got.RemainingMs)
	}
}
