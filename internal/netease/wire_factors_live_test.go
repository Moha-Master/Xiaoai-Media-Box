// 「什么样的请求才算客户端」的细粒度归因（联网、默认跳过）。
//
// 背景：生产链路是「浏览器 UA + jar 里的 os=pc cookie、不发 os header」，实测只给 30 秒；
// 而 IdentityPCClient（Electron UA + os=pc header+cookie + appver）给全曲。
// 这两者差了三件事，必须拆开才知道真正起作用的是哪一个，否则「统一切身份」会切错变量。
//
// 跑法：
//
//	XMB_LIVE=1 go test ./internal/netease/ -run LiveSongURLFactors -v
package netease

import (
	"context"
	"os"
	"testing"
	"time"
)

const (
	uaBrowser  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36 Edg/124.0.0.0"
	uaElectron = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) NetEaseMusicDesktop/3.1.35.205293 Chrome/108.0.5359.215 Electron/22.3.27 Safari/537.36"
)

func TestLiveSongURLFactors(t *testing.T) {
	if os.Getenv("XMB_LIVE") == "" {
		t.Skip("联网测试：XMB_LIVE=1 go test ./internal/netease/ -run LiveSongURLFactors -v")
	}
	n := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	vip, control := pickSongs(t, n)
	if len(vip) == 0 {
		t.Fatal("没有 fee=1 的样本")
	}
	sample := vip[0]
	if len(control) > 0 {
		sample = vip[0] // 只看 VIP 样本即可，对照曲在各身份下都是全曲
	}

	pcCookie := []KV{
		{"os", "pc"},
		{"appver", "3.1.35.205293"},
		{"channel", "netease"},
	}

	cases := []struct {
		name string
		id   Identity
	}{
		{"① 浏览器 UA，不带 os/appver（纯网页端）", Identity{
			Name: "①", Header: []KV{{"User-Agent", uaBrowser}},
			Drop: []string{"os", "appver", "channel", "versioncode", "osver"},
		}},
		{"② 浏览器 UA + jar 的 os=pc cookie（＝生产现状）", Identity{
			Name: "②", Header: []KV{{"User-Agent", uaBrowser}},
		}},
		{"③ Electron UA + jar 的 os=pc cookie", Identity{
			Name: "③", Header: []KV{{"User-Agent", uaElectron}},
		}},
		{"④ 浏览器 UA + os=pc/appver header", Identity{
			Name: "④", Header: append([]KV{{"User-Agent", uaBrowser}}, pcCookie...),
			Cookie: pcCookie,
		}},
		{"⑤ Electron UA + os=pc/appver header", Identity{
			Name: "⑤", Header: append([]KV{{"User-Agent", uaElectron}}, pcCookie...),
			Cookie: pcCookie,
		}},
		{"⑥ 安卓 UA + os=android/appver header", IdentityAndroid},
	}

	for _, c := range cases {
		got, err := n.liveSongURL(ctx, c.id, sample.id, "exhigh", "mp3")
		if err != nil {
			t.Logf("%-42s 请求失败：%v", c.name, err)
			continue
		}
		verdict := "无直链"
		switch {
		case got.URL == "":
			verdict = "无直链(code=" + itoa(got.Code) + ")"
		case got.Trial != nil:
			verdict = "试听 " + itoa(got.Trial.Start) + "-" + itoa(got.Trial.End) + "s ❌"
		default:
			verdict = "全曲 ✅"
		}
		t.Logf("%-42s br=%-7d level=%-9s time=%-7d %s", c.name, got.Br, got.Level, got.Time, verdict)
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}
