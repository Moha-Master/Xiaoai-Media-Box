package live

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"time"
)

// EPG（节目单）是 XMLTV 格式。实测上游规模 4.7MB / 2.7 万条 programme，
// 必须流式解析；内存里只保留「最近 keepPast 到未来 keepAhead」这段窗口——
// 直播 UI 只需要 now/next 和当天列表，历史回看（catchup）首版不做。
const (
	epgKeepPast  = 48 * time.Hour
	epgKeepAhead = 48 * time.Hour
)

// Program 是一条节目。Start/Stop 是绝对时间（XMLTV 自带时区偏移）。
type Program struct {
	Title string
	Start time.Time
	Stop  time.Time
}

func (p Program) Contains(t time.Time) bool {
	return !t.Before(p.Start) && t.Before(p.Stop)
}

// EPG 是按 channel id 索引的节目表。
type EPG struct {
	byID map[string][]Program // 每个列表按 Start 升序
	at   time.Time            // 索引构建时间（裁剪窗口的基准）
}

// xmltvTime 兼容 "20261203101500 +0800" 和省略秒/偏移的写法。
func parseXMLTVTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{"20060102150405 -0700", "20060102150405-0700", "20060102150405", "200601021504"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ParseEPG 流式解析 XMLTV。from/to 之外的节目直接丢弃（省内存），
// 传零值则用默认窗口（at±48h）。
func ParseEPG(r io.Reader, at time.Time) (*EPG, error) {
	if at.IsZero() {
		at = time.Now()
	}
	lo, hi := at.Add(-epgKeepPast), at.Add(epgKeepAhead)
	dec := xml.NewDecoder(r)
	dec.Strict = false // 上游偶尔有未转义字符，宽松模式比报错有用
	e := &EPG{byID: map[string][]Program{}, at: at}

	var (
		inProgramme bool
		inTitle     bool
		cur         Program
		curID       string
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			// 已解析出来的部分仍然可用：解析到一半失败也别把整个节目单丢掉
			if e.len() > 0 {
				break
			}
			return nil, fmt.Errorf("解析 XMLTV 失败：%w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "programme":
				inProgramme = true
				cur = Program{}
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "channel":
						curID = a.Value
					case "start":
						cur.Start, _ = parseXMLTVTime(a.Value)
					case "stop":
						cur.Stop, _ = parseXMLTVTime(a.Value)
					}
				}
			case "title":
				if inProgramme {
					inTitle = true
				}
			}
		case xml.CharData:
			if inTitle && cur.Title == "" {
				cur.Title = strings.TrimSpace(string(t))
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "title":
				inTitle = false
			case "programme":
				inProgramme = false
				// 无标题 / 无开始时间 / 整段落在窗口外的，丢
				if curID == "" || cur.Title == "" || cur.Start.IsZero() {
					continue
				}
				if cur.Stop.Before(lo) || cur.Start.After(hi) {
					continue
				}
				e.byID[normalizeEPGID(curID)] = append(e.byID[normalizeEPGID(curID)], cur)
			case "tv":
				// 文档结束
			}
		}
	}
	for k := range e.byID {
		sortPrograms(e.byID[k], func(a, b Program) bool { return a.Start.Before(b.Start) })
	}
	if e.len() == 0 {
		return e, nil // 空 EPG 不是错误：直播照播，只是没有节目单
	}
	return e, nil
}

func (e *EPG) len() int {
	n := 0
	for _, v := range e.byID {
		n += len(v)
	}
	return n
}

// normalizeEPGID 统一大小写与空白：tvg-id 与 EPG channel id 的匹配不能苛求逐字一致。
func normalizeEPGID(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// lookup 按候选 id 依次找节目列表，命中即返回（先 tvg-id，后显示名）。
func (e *EPG) lookup(keys []string) []Program {
	if e == nil {
		return nil
	}
	for _, k := range keys {
		if ps, ok := e.byID[normalizeEPGID(k)]; ok && len(ps) > 0 {
			return ps
		}
	}
	return nil
}

// NowNext 返回 at 时刻正在播出与即将播出的节目。ok=false 表示这个频道没有节目单。
func (e *EPG) NowNext(keys []string, at time.Time) (now, next *Program, ok bool) {
	ps := e.lookup(keys)
	if len(ps) == 0 {
		return nil, nil, false
	}
	// 二分找第一条 Stop > at 的节目
	i := firstAfter(ps, at)
	if i >= len(ps) {
		return nil, nil, false
	}
	if ps[i].Contains(at) {
		now = &ps[i]
		if i+1 < len(ps) {
			next = &ps[i+1]
		}
		return now, next, true
	}
	// 当前处在空洞期（节目表缺档）：把下一条当 next，now 为空但仍算有节目单
	return nil, &ps[i], true
}

// Programs 返回 [from, to) 内播出的节目（含跨界的那条）。
func (e *EPG) Programs(keys []string, from, to time.Time) []Program {
	ps := e.lookup(keys)
	if len(ps) == 0 {
		return nil
	}
	var out []Program
	for _, p := range ps[firstAfter(ps, from.Add(-24*time.Hour)):] {
		if !p.Start.Before(to) {
			break
		}
		if p.Stop.After(from) {
			out = append(out, p)
		}
	}
	return out
}

// firstAfter 返回第一条 Stop 晚于 t 的下标（列表按 Start 升序 ≈ 按 Stop 升序）。
func firstAfter(ps []Program, t time.Time) int {
	lo, hi := 0, len(ps)
	for lo < hi {
		mid := (lo + hi) / 2
		if ps[mid].Stop.After(t) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
