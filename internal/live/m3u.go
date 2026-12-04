package live

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// 订阅格式是社区事实标准（VLC / Tivimate / iPTV 都这么出）：
//
//	#EXTM3U x-tvg-url="…/playback.xml" catchup="append" …
//	#EXTINF:-1 tvg-id="CCTV1综合" tvg-name="…" tvg-logo="…" catchup="none" group-title="央视",CCTV1综合
//	https://…/relay/ysp-cctv1.m3u8
//
// 要点：
//   - 名称取最后一个**引号外**逗号之后的部分（属性值里允许出现逗号）；
//   - 属性用宽松正则抽，认不出的一律忽略（上游格式五花八门，宽松比严格活得久）；
//   - 非 http(s) 的 URL 直接丢弃：本服务只代理/下发 http 流。

var attrRe = regexp.MustCompile(`([\w-]+)\s*=\s*"([^"]*)"`)

// ParseM3U 解析一份 m3u 订阅。sub 是订阅名（参与频道 Key，改名会换 Key——
// 和音箱改名不换 id 是一个道理，订阅名是用户自己起的，稳定是他的责任）。
func ParseM3U(sub string, r io.Reader) (*Playlist, error) {
	if strings.TrimSpace(sub) == "" {
		return nil, fmt.Errorf("订阅名不能为空")
	}
	var (
		m       = newMerger()
		epgURLs []string
		// pending 是最近一条 EXTINF 的信息，等待下一行 URL 落地
		pending    *pendingTrack
		lineNo     int
		channels   int
		skippedURL int
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20) // 有些订阅把整个 payload 塞一行
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXTM3U"):
			for _, kv := range attrRe.FindAllStringSubmatch(line, -1) {
				if strings.EqualFold(kv[1], "x-tvg-url") {
					// 头行的节目单地址可能是逗号分隔的多个
					for _, u := range strings.Split(kv[2], ",") {
						if u = strings.TrimSpace(u); u != "" {
							epgURLs = append(epgURLs, u)
						}
					}
				}
			}
		case strings.HasPrefix(line, "#EXTINF"):
			pending = parseExtINF(line)
			if pending != nil {
				channels++
			}
		case strings.HasPrefix(line, "#"):
			// #EXTGRP、#EXTVLCOPT、注释……首版只认 EXTINF 携带的信息
		default:
			if pending == nil {
				continue // 没有前置 EXTINF 的裸 URL：不敢猜，跳过
			}
			if !strings.HasPrefix(line, "http://") && !strings.HasPrefix(line, "https://") {
				skippedURL++
				pending = nil
				continue
			}
			m.add(sub, pending.group, pending.name, pending.tvgID, pending.logo, line)
			pending = nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取订阅失败：%w", err)
	}
	p := m.playlist(epgURLs)
	if p.Total == 0 {
		hint := ""
		if channels > 0 {
			hint = fmt.Sprintf("（识别到 %d 条 EXTINF，但 %d 条的播放地址不是 http(s)）", channels, skippedURL)
		}
		return p, fmt.Errorf("订阅里没有可用频道%s", hint)
	}
	return p, nil
}

type pendingTrack struct {
	name  string
	group string
	tvgID string
	logo  string
}

func parseExtINF(line string) *pendingTrack {
	i := strings.Index(line, ":")
	if i < 0 {
		return nil
	}
	rest := line[i+1:]
	// 名称 = 最后一个引号外逗号之后。从后往前找逗号，跳过引号内的。
	comma := lastCommaOutsideQuotes(rest)
	if comma < 0 {
		return nil
	}
	attrs, name := rest[:comma], strings.TrimSpace(rest[comma+1:])
	if name == "" {
		return nil
	}
	t := &pendingTrack{name: name}
	for _, kv := range attrRe.FindAllStringSubmatch(attrs, -1) {
		switch strings.ToLower(kv[1]) {
		case "group-title":
			t.group = strings.TrimSpace(kv[2])
		case "tvg-id":
			t.tvgID = strings.TrimSpace(kv[2])
		case "tvg-logo":
			t.logo = strings.TrimSpace(kv[2])
		}
	}
	// tvg-id 缺失时用 tvg-name 顶上（不少订阅只有 tvg-name）
	if t.tvgID == "" {
		for _, kv := range attrRe.FindAllStringSubmatch(attrs, -1) {
			if strings.EqualFold(kv[1], "tvg-name") {
				t.tvgID = strings.TrimSpace(kv[2])
				break
			}
		}
	}
	return t
}

func lastCommaOutsideQuotes(s string) int {
	inQuote := false
	last := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				last = i
			}
		}
	}
	return last
}
