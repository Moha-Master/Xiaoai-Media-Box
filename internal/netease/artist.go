// 歌手（artist）维度的只读接口：详情页头 + 热门曲目 + 全部曲目分页 + 专辑列表。
//
// 为什么值得单独做一个文件：搜索结果里歌手条目早就在渲染了，但一直只能看不能点
// （前端注释写着「暂无歌手详情端点」），因为后端确实没有。这里补齐后，
// WebUI / HA / 语音都能复用「播放某个歌手」这条路径。
//
// 上游选择（实测于 2026-12-15，周杰伦 id=6452）：
//   - ArtistsService  → /weapi/v1/artist/{id}  一次带回 artist + hotSongs[50]
//   - ArtistTopSongService → /api/artist/top/song 返回的 songs 与上面的 hotSongs
//     **内容重复**，所以不用它，省一次请求
//   - ArtistSongsService → /api/v1/artist/songs  分页，库会自动塞 os=pc cookie
//   - ArtistAlbumService → /weapi/artist/albums/{id}
//
// 全部走 weapi（linuxapi 通道已被网易掐断，见 recommend.go 顶部约定）。

package netease

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
	"github.com/go-musicfox/netease-music/service"
)

// ArtistInfo 是歌手页头要展示的信息。
type ArtistInfo struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	PicURL    string   `json:"pic_url"`
	Alias     []string `json:"alias,omitempty"`
	Desc      string   `json:"desc,omitempty"`
	MusicSize int      `json:"music_size"` // 曲目数
	AlbumSize int      `json:"album_size"` // 专辑数
}

// ArtistPage 是「歌手详情页」的一屏数据：信息 + 热门曲目 + 专辑。
// Songs 用 tracks 字段名对外，与 /api/playlist、/api/album 保持同一形状，
// 前端的曲目表可以直接复用。
type ArtistPage struct {
	Artist ArtistInfo   `json:"artist"`
	Songs  []Track      `json:"tracks"`
	Albums []AlbumBrief `json:"albums"`
}

// ArtistSongsPage 是「全部曲目」的分页结果。More 来自上游，
// 前端据此决定要不要继续翻（库里 ArtistSongs 默认 limit=100，我们收得更小）。
type ArtistSongsPage struct {
	Tracks []Track `json:"tracks"`
	More   bool    `json:"more"`
}

// artistSongsMaxLimit 是单次分页上限。上游允许 100，但一屏 100 首对一个只有
// 20 格设备窗口的音箱没有意义，收紧到 50 免得响应体白胖一倍。
const artistSongsMaxLimit = 50

// ArtistPageOf 拉歌手详情 + 热门 50 首 + 专辑列表。
//
// 专辑是**锦上添花**：拉失败不影响主内容（热门曲目才是可播列表），所以这里
// 吞掉它的错误只留日志，不让整个页面 502。
func (n *Netease) ArtistPageOf(id string) (*ArtistPage, error) {
	if id == "" {
		return nil, fmt.Errorf("缺少歌手 id")
	}
	code, body := (&service.ArtistsService{ID: id}).Artists()
	if code != 200 {
		return nil, fmt.Errorf("歌手详情失败 code=%v body=%s", code, util.Snippet(body))
	}
	page, err := parseArtistPage(body)
	if err != nil {
		return nil, err
	}
	if albums, aerr := n.ArtistAlbums(id); aerr == nil {
		page.Albums = albums
	}
	return page, nil
}

func parseArtistPage(body []byte) (*ArtistPage, error) {
	var r struct {
		Artist struct {
			ID        int64    `json:"id"`
			Name      string   `json:"name"`
			PicURL    string   `json:"picUrl"`
			Alias     []string `json:"alias"`
			BriefDesc string   `json:"briefDesc"`
			// 大数字段一律走 flexInt：这个响应里 img1v1Id 之类已经实测被打成
			// 1.0995e17 的科学计数法，普通 int 会直接炸解析。
			MusicSize flexInt `json:"musicSize"`
			AlbumSize flexInt `json:"albumSize"`
		} `json:"artist"`
		HotSongs []apiSong `json:"hotSongs"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("解析歌手详情失败：%w", err)
	}
	if r.Artist.ID == 0 || r.Artist.Name == "" {
		return nil, fmt.Errorf("歌手详情响应里没有 artist（body=%s）", util.Snippet(body))
	}
	alias := make([]string, 0, len(r.Artist.Alias))
	for _, a := range r.Artist.Alias {
		if a != "" {
			alias = append(alias, a)
		}
	}
	return &ArtistPage{
		Artist: ArtistInfo{
			ID:        r.Artist.ID,
			Name:      r.Artist.Name,
			PicURL:    r.Artist.PicURL,
			Alias:     alias,
			Desc:      r.Artist.BriefDesc,
			MusicSize: int(r.Artist.MusicSize),
			AlbumSize: int(r.Artist.AlbumSize),
		},
		Songs: toTracks(r.HotSongs),
	}, nil
}

// ArtistSongs 拉歌手的曲目（分页）。order 只认 hot / time，
// 其余一律退回 hot——避免把用户输入直接拼进上游请求。
func (n *Netease) ArtistSongs(id string, offset, limit int, order string) (*ArtistSongsPage, error) {
	if id == "" {
		return nil, fmt.Errorf("缺少歌手 id")
	}
	if limit <= 0 || limit > artistSongsMaxLimit {
		limit = artistSongsMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	if order != "time" {
		order = "hot"
	}
	code, body := (&service.ArtistSongsService{
		ID:     id,
		Limit:  strconv.Itoa(limit),
		Offset: strconv.Itoa(offset),
		Order:  order,
	}).ArtistSongs()
	if code != 200 {
		return nil, fmt.Errorf("歌手曲目失败 code=%v body=%s", code, util.Snippet(body))
	}
	return parseArtistSongs(body)
}

func parseArtistSongs(body []byte) (*ArtistSongsPage, error) {
	var r struct {
		Songs []apiSong `json:"songs"`
		More  bool      `json:"more"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("解析歌手曲目失败：%w", err)
	}
	return &ArtistSongsPage{Tracks: toTracks(r.Songs), More: r.More}, nil
}

// ArtistAlbums 拉歌手专辑，用于页头的横向卡片（点击进既有的专辑浏览页）。
func (n *Netease) ArtistAlbums(id string) ([]AlbumBrief, error) {
	if id == "" {
		return nil, fmt.Errorf("缺少歌手 id")
	}
	code, body := (&service.ArtistAlbumService{ID: id, Limit: "50"}).ArtistAlbum()
	if code != 200 {
		return nil, fmt.Errorf("歌手专辑失败 code=%v body=%s", code, util.Snippet(body))
	}
	return parseArtistAlbums(body)
}

func parseArtistAlbums(body []byte) ([]AlbumBrief, error) {
	var r struct {
		HotAlbums []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			PicURL string `json:"picUrl"`
			Artist struct {
				Name string `json:"name"`
			} `json:"artist"`
			Artists []struct {
				Name string `json:"name"`
			} `json:"artists"`
		} `json:"hotAlbums"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("解析歌手专辑失败：%w", err)
	}
	out := make([]AlbumBrief, 0, len(r.HotAlbums))
	for _, a := range r.HotAlbums {
		if a.ID == 0 || a.Name == "" {
			continue
		}
		// 歌手名优先取 artists（合辑更准），退回 artist。
		name := a.Artist.Name
		if name == "" && len(a.Artists) > 0 {
			name = a.Artists[0].Name
		}
		out = append(out, AlbumBrief{ID: a.ID, Name: a.Name, PicURL: a.PicURL, Artist: name})
	}
	return out, nil
}
