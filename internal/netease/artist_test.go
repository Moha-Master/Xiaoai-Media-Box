package netease

import (
	"encoding/json"
	"testing"
)

// 歌手接口的解析单测：只喂构造 JSON，不发任何网络请求。
// 字段形态取自 2026-12-15 真机响应（周杰伦 id=6452），只留解析要关心的部分。

func TestParseArtistPage(t *testing.T) {
	body := []byte(`{
	  "artist": {
	    "id": 6452,
	    "name": "周杰伦",
	    "picUrl": "https://p3.music.126.net/cover/6452.jpg",
	    "alias": ["Jay Chou", ""],
	    "briefDesc": "1979年1月18日出生",
	    "musicSize": 591,
	    "albumSize": 49,
	    "img1v1Id": 1.0995116916493694e+17
	  },
	  "hotSongs": [
	    {"id": 210049, "name": "布拉格广场", "dt": 294600,
	     "ar": [{"id": 7219, "name": "蔡依林"}, {"id": 6452, "name": "周杰伦"}],
	     "al": {"name": "看我72变", "picUrl": "https://p3.music.126.net/al/21349.jpg"}},
	    {"id": 186016, "name": "晴天", "dt": 269000,
	     "ar": [{"id": 6452, "name": "周杰伦"}],
	     "al": {"name": "叶惠美", "picUrl": "https://p3.music.126.net/al/35932.jpg"}}
	  ],
	  "code": 200,
	  "more": true
	}`)

	page, err := parseArtistPage(body)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if page.Artist.ID != 6452 || page.Artist.Name != "周杰伦" {
		t.Fatalf("artist 基本信息错：%+v", page.Artist)
	}
	if page.Artist.PicURL == "" {
		t.Error("pic_url 为空，字段名可能对不上（上游是 picUrl）")
	}
	// 空 alias 必须被滤掉，否则前端会渲染出一个空的「又名」分隔符。
	if len(page.Artist.Alias) != 1 || page.Artist.Alias[0] != "Jay Chou" {
		t.Errorf("alias 应为滤空后的 [Jay Chou]，实得 %v", page.Artist.Alias)
	}
	if page.Artist.Desc == "" {
		t.Error("desc 没从 briefDesc 取到")
	}
	if page.Artist.MusicSize != 591 || page.Artist.AlbumSize != 49 {
		t.Errorf("music/album size = %d/%d，期望 591/49", page.Artist.MusicSize, page.Artist.AlbumSize)
	}
	if len(page.Songs) != 2 {
		t.Fatalf("热门曲目数 = %d，期望 2", len(page.Songs))
	}
	first := page.Songs[0]
	if first.ID != 210049 || first.Duration != 294600 {
		t.Errorf("首曲字段错：%+v", first)
	}
	// 合作歌手要全部拼进来（这首歌是蔡依林/周杰伦），用 toTracks 的 "/" 约定。
	if first.Artists != "蔡依林/周杰伦" {
		t.Errorf("artists = %q，期望 \"蔡依林/周杰伦\"", first.Artists)
	}
	if first.Album != "看我72变" || first.Cover == "" {
		t.Errorf("专辑/封面字段错：%+v", first)
	}
	// 专辑列表由另一个接口填，parseArtistPage 不该塞东西进来。
	if page.Albums != nil {
		t.Errorf("Albums 应为 nil（由 ArtistAlbums 单独填），实得 %v", page.Albums)
	}
}

// 上游会把大整数打成科学计数法（实测 img1v1Id=1.0995e17）。
// musicSize 一旦哪天也这么发，按 int 直收会整段解析失败——所以走 flexInt。
func TestParseArtistPageBigNumbers(t *testing.T) {
	for _, raw := range []string{
		`{"artist":{"id":6452,"name":"周杰伦","musicSize":5.91e+02,"albumSize":49},"hotSongs":[]}`,
		`{"artist":{"id":6452,"name":"周杰伦","musicSize":"591","albumSize":"49"},"hotSongs":[]}`,
		`{"artist":{"id":6452,"name":"周杰伦","musicSize":591,"albumSize":49},"hotSongs":[]}`,
	} {
		page, err := parseArtistPage([]byte(raw))
		if err != nil {
			t.Fatalf("%s → 解析失败：%v", raw, err)
		}
		if page.Artist.MusicSize != 591 || page.Artist.AlbumSize != 49 {
			t.Errorf("%s → size=%d/%d，期望 591/49", raw, page.Artist.MusicSize, page.Artist.AlbumSize)
		}
	}
}

func TestParseArtistPageRejectsGarbage(t *testing.T) {
	// 网关错误页 / 缺 artist 的异常响应必须报错，不能静默给一个空页面。
	cases := []string{
		`<html><body>502 Bad Gateway</body></html>`,
		`{"code":404,"hotSongs":[]}`,
		`{"artist":{"name":"没有 id"},"hotSongs":[]}`,
	}
	for _, c := range cases {
		if _, err := parseArtistPage([]byte(c)); err == nil {
			t.Errorf("%s 应当解析失败，却返回了 nil error", c)
		}
	}
}

func TestParseArtistSongs(t *testing.T) {
	page, err := parseArtistSongs([]byte(`{
	  "songs": [
	    {"id": 298317, "name": "屋顶", "dt": 319039,
	     "ar": [{"name": "温岚"}, {"name": "周杰伦"}],
	     "al": {"name": "有点野", "picUrl": "https://p3.music.126.net/al/29597.jpg"}}
	  ],
	  "more": true, "code": 200
	}`))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !page.More {
		t.Error("more=true 没透传，前端会以为到底了")
	}
	if len(page.Tracks) != 1 || page.Tracks[0].ID != 298317 {
		t.Fatalf("曲目错：%+v", page.Tracks)
	}

	last, err := parseArtistSongs([]byte(`{"songs":[{"id":1,"name":"x","ar":[],"al":{}}],"more":false}`))
	if err != nil {
		t.Fatalf("末页解析失败：%v", err)
	}
	if last.More {
		t.Error("末页 more 应为 false")
	}
}

func TestParseArtistAlbums(t *testing.T) {
	albums, err := parseArtistAlbums([]byte(`{
	  "hotAlbums": [
	    {"id": 35932, "name": "叶惠美", "picUrl": "https://p3.music.126.net/al/35932.jpg",
	     "artist": {"name": "周杰伦"}, "artists": [{"name": "周杰伦"}]},
	    {"id": 0, "name": "脏数据要丢掉", "artist": {"name": "x"}},
	    {"id": 888, "name": "合辑", "picUrl": "",
	     "artist": {"name": ""}, "artists": [{"name": "群星"}]}
	  ],
	  "code": 200
	}`))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(albums) != 2 {
		t.Fatalf("应滤掉 id=0 的脏数据，实得 %d 条：%+v", len(albums), albums)
	}
	if albums[0].ID != 35932 || albums[0].Name != "叶惠美" || albums[0].Artist != "周杰伦" {
		t.Errorf("首张专辑错：%+v", albums[0])
	}
	// artist 为空时必须回退到 artists[0]，否则歌手页的专辑卡片会缺副标题。
	if albums[1].Artist != "群星" {
		t.Errorf("artists 回退失败：%+v", albums[1])
	}
}

// 防呆：JSON 字段名一旦和上游对不上，宁可测试红也不要上线静默空列表。
func TestArtistStructJSONTags(t *testing.T) {
	raw, err := json.Marshal(ArtistInfo{ID: 1, Name: "a", PicURL: "p", MusicSize: 2, AlbumSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{`"pic_url"`, `"music_size"`, `"album_size"`} {
		if !contains(got, want) {
			t.Errorf("ArtistInfo 的 JSON tag 缺 %s（实际 %s）——前端类型定义会对不上", want, got)
		}
	}
	// 空 alias / 空 desc 必须整字段消失，不要输出 "" 或 null。
	if contains(got, `"alias"`) || contains(got, `"desc"`) {
		t.Errorf("空字段应当被 omitempty 去掉：%s", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
