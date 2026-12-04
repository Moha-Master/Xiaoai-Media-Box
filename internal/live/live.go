// Package live 是「电视直播」内容源：m3u 订阅解析、XMLTV 节目单（EPG）与频道索引。
//
// 设计约定（与项目整体的多来源方向一致）：
//   - 本包不 import internal/config、internal/player——它只认识「订阅 → 频道 → 线路」
//     和「节目单」这两件事，怎么把 URL 推给音箱是 app 层的事；
//   - 频道身份用 Key（订阅名+分组+显示名的哈希），不用行号：刷新订阅、上游调整顺序
//     之后同一个频道的 Key 保持稳定，前端「正在播」的标记和换线操作才不会飘移；
//   - 同一频道多条线路（tvg-id/显示名相同、URL 不同）合并进一个 Channel，
//     Lines[0] 为默认线路。实测踩坑：个别上游行 tvg-id 与显示名不一致
//     （tvg-id="CCTV新闻" 但显示名是「CCTV13新闻」），所以合并主键用
//     「分组+显示名」，tvg-id 只累积起来用于 EPG 匹配。
package live

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
)

// Line 是同频道的一条播放线路。
type Line struct {
	URL  string // 上游播放地址（m3u8 / 其它设备可直接拉取的直链）
	Logo string // 该行自带的台标（同频道不同源台标可能不同）
}

// Channel 是一个频道（已合并多线路）。
type Channel struct {
	Key    string
	Name   string
	Group  string
	Sub    string // 所属订阅名（直播源名）
	TvgIDs []string
	Lines  []Line
}

// Logo 返回频道台标：取第一条带台标的线路。
func (c *Channel) Logo() string {
	for _, l := range c.Lines {
		if l.URL != "" && l.Logo != "" {
			return l.Logo
		}
	}
	return ""
}

// SynthID 把频道映射成一个稳定的 int64，作为设备侧 audio_id 使用。
//
// 落在 9e15 以上的区间：网易云真实歌曲 id 在 1e14 以内，留足余量不撞车。
// 起播确认、日志排查都可以拿它和设备的 audio_id 回报对账。
func (c *Channel) SynthID() int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(c.Key))
	return 9_000_000_000_000_000 + int64(h.Sum64()%1_000_000_000_000_000)
}

// EPGKeys 返回该频道用于匹配节目单的全部标识（tvg-id + 显示名），按可信度排序。
func (c *Channel) EPGKeys() []string {
	out := make([]string, 0, len(c.TvgIDs)+1)
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, id := range c.TvgIDs {
		add(id)
	}
	add(c.Name) // tvg-id 错位时的兜底（实测 CCTV13 有一条这种线）
	return out
}

// Group 是一个频道分组（如「央视」「卫视」），保持首次出现顺序。
type Group struct {
	Name     string
	Channels []*Channel
}

// Playlist 是一份（可能合并了多个订阅的）频道表。
type Playlist struct {
	Groups  []*Group
	EPGURLs []string // 订阅头行 x-tvg-url 里给出的节目单地址
	byKey   map[string]*Channel
	Total   int
}

// Channel 按 Key 查找频道。
func (p *Playlist) Channel(key string) (*Channel, bool) {
	if p == nil {
		return nil, false
	}
	c, ok := p.byKey[key]
	return c, ok
}

// Channels 返回全部频道（分组序 + 组内序）。
func (p *Playlist) Channels() []*Channel {
	if p == nil {
		return nil
	}
	var out []*Channel
	for _, g := range p.Groups {
		out = append(out, g.Channels...)
	}
	return out
}

// EPGIDs 返回节目单索引该用哪些 channel id（去重、含所有频道的所有 EPGKeys）。
func (p *Playlist) EPGIDs() []string {
	if p == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range p.Channels() {
		for _, k := range c.EPGKeys() {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

func channelKey(sub, group, name string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(sub))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(group))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(name))
	return fmt.Sprintf("%x", h.Sum64())
}

// merger 按「订阅内 分组+显示名」聚合多线路，并保持分组/频道首次出现顺序。
type merger struct {
	groups  []*Group
	byGroup map[string]*Group
	byKey   map[string]*Channel
}

func newMerger() *merger {
	return &merger{byGroup: map[string]*Group{}, byKey: map[string]*Channel{}}
}

// add 登记一条 EXTINF+URL。同 key 重复出现时并入既有频道（去重相同 URL）。
func (m *merger) add(sub, group, name string, tvgID string, logo, url string) {
	if group == "" {
		group = "未分组"
	}
	key := channelKey(sub, group, name)
	if c, ok := m.byKey[key]; ok {
		if tvgID != "" && !contains(c.TvgIDs, tvgID) {
			c.TvgIDs = append(c.TvgIDs, tvgID)
		}
		for _, l := range c.Lines {
			if l.URL == url {
				return // 同线路重复（订阅里常见），跳过
			}
		}
		c.Lines = append(c.Lines, Line{URL: url, Logo: logo})
		return
	}
	g, ok := m.byGroup[group]
	if !ok {
		g = &Group{Name: group}
		m.byGroup[group] = g
		m.groups = append(m.groups, g)
	}
	c := &Channel{Key: key, Name: name, Group: group, Sub: sub, Lines: []Line{{URL: url, Logo: logo}}}
	if tvgID != "" {
		c.TvgIDs = append(c.TvgIDs, tvgID)
	}
	m.byKey[key] = c
	g.Channels = append(g.Channels, c)
}

func (m *merger) playlist(epgURLs []string) *Playlist {
	p := &Playlist{Groups: m.groups, byKey: m.byKey, EPGURLs: epgURLs}
	for _, g := range m.groups {
		p.Total += len(g.Channels)
	}
	// EPG 地址去重（多个订阅可能给同一个）
	seen := map[string]bool{}
	urls := p.EPGURLs[:0]
	for _, u := range p.EPGURLs {
		if u != "" && !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}
	p.EPGURLs = urls
	return p
}

// mergeChannel 把一份已解析的频道并进索引（跨订阅刷新时复用既有合并结果）。
// Key 已含订阅名，不同订阅的同名频道保持两条——来源不同、线路质量不同，
// 合并反而丢信息。
func (m *merger) mergeChannel(c *Channel) {
	if c == nil || len(c.Lines) == 0 {
		return
	}
	g, ok := m.byGroup[c.Group]
	if !ok {
		g = &Group{Name: c.Group}
		m.byGroup[c.Group] = g
		m.groups = append(m.groups, g)
	}
	exist, ok := m.byKey[c.Key]
	if !ok {
		cp := &Channel{Key: c.Key, Name: c.Name, Group: c.Group, Sub: c.Sub,
			TvgIDs: append([]string(nil), c.TvgIDs...),
			Lines:  append([]Line(nil), c.Lines...)}
		m.byKey[c.Key] = cp
		g.Channels = append(g.Channels, cp)
		return
	}
	for _, id := range c.TvgIDs {
		if id != "" && !contains(exist.TvgIDs, id) {
			exist.TvgIDs = append(exist.TvgIDs, id)
		}
	}
	for _, l := range c.Lines {
		dup := false
		for _, have := range exist.Lines {
			if have.URL == l.URL {
				dup = true
				break
			}
		}
		if !dup {
			exist.Lines = append(exist.Lines, l)
		}
	}
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// sortPrograms 是 EPG 侧使用的稳定排序（按开始时间）。
func sortPrograms[T any](xs []T, less func(a, b T) bool) {
	sort.SliceStable(xs, func(i, j int) bool { return less(xs[i], xs[j]) })
}
