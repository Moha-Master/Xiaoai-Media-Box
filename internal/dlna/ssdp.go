package dlna

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
)

// ssdpTargets 是我们宣称支持的搜索目标。控制点发 M-SEARCH 时 ST 必须是其中之一
// （或 ssdp:all），否则不必回答。
var ssdpTargets = []string{
	"upnp:rootdevice",
	"urn:schemas-upnp-org:device:MediaRenderer:1",
	"urn:schemas-upnp-org:service:AVTransport:1",
	"urn:schemas-upnp-org:service:RenderingControl:1",
	"urn:schemas-upnp-org:service:ConnectionManager:1",
}

type ssdp struct {
	backend Backend
	base    string
	server  string
}

func newSSDP(b Backend, base string) *ssdp {
	return &ssdp{backend: b, base: strings.TrimRight(base, "/"),
		server: "Linux/5.10 UPnP/1.0 Xiaoai-Media-Box/1.0"}
}

func (s *ssdp) start(ctxDone <-chan struct{}) error {
	lc := listenConfigReuse()
	pc, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:1900")
	if err != nil {
		return fmt.Errorf("绑定 UDP 1900 失败：%w", err)
	}
	conn := pc.(*net.UDPConn)
	_ = conn.SetReadBuffer(1 << 20)
	go func() {
		<-ctxDone
		s.sendBye(conn)
		_ = conn.Close()
	}()
	s.sendAlive(conn)
	go s.loop(ctxDone, conn)
	return nil
}

func multicastInterfaces() []*net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	out := make([]*net.Interface, 0, len(all))
	for i := range all {
		if all[i].Flags&net.FlagMulticast != 0 && all[i].Flags&net.FlagUp != 0 {
			iface := all[i]
			out = append(out, &iface)
		}
	}
	return out
}

func (s *ssdp) loop(ctxDone <-chan struct{}, conn *net.UDPConn) {
	buf := make([]byte, 8192)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-ctxDone:
				return
			default:
				continue
			}
		}
		msg := string(buf[:n])
		if !strings.HasPrefix(strings.ToUpper(strings.SplitN(msg, "\n", 2)[0]), "M-SEARCH") {
			continue
		}
		st, mx := searchST(msg), searchMX(msg)
		if st == "" {
			continue
		}
		go s.respond(conn, addr, st, mx)
	}
}

func (s *ssdp) respond(conn *net.UDPConn, addr *net.UDPAddr, st string, mx int) {
	if mx < 0 {
		mx = 0
	}
	if mx > 3 {
		mx = 3 // 控制点给的 MX 常常是 5/10，拖太久会被当成没设备
	}
	devs := s.backend.Devices()
	for i, d := range devs {
		for _, target := range ssdpTargets {
			if st != "ssdp:all" && !strings.EqualFold(st, target) &&
				!(target == "upnp:rootdevice" && strings.EqualFold(st, "upnp:rootdevice")) {
				continue
			}
			if strings.HasPrefix(st, "uuid:") && !strings.EqualFold(st, d.UDN) {
				continue
			}
			if st == "ssdp:all" && target != "upnp:rootdevice" {
				continue // ssdp:all 每个设备只回一条 root，别刷屏
			}
			hdr := s.headers(d, target)
			_ = hdr
			// MX 内随机错峰，避免多台设备同时回包把控制点 UDP 缓冲冲掉。
			// 1..mx 秒足够小，不会拖慢发现；这里用地址哈希做确定性错峰，省一个全局随机源。
			delay := (int(addr.Port) + i + len(target)) % (mx + 1)
			waitOrDone(mx, delay)
			packet := s.buildPacket("HTTP/1.1 200 OK", hdr)
			_ = conn.SetWriteDeadline(nowPlus(3))
			_, _ = conn.WriteToUDP([]byte(packet), addr)
			_ = conn.SetWriteDeadline(zeroTime())
			if st == "ssdp:all" {
				break
			}
		}
	}
}

func (s *ssdp) headers(d Device, target string) map[string]string {
	usn := d.UDN
	if target != d.UDN {
		usn = d.UDN + "::" + target
	}
	return map[string]string{
		"CACHE-CONTROL": "max-age=1800",
		"EXT":           "",
		"LOCATION":      s.base + "/dlna/" + d.ID + "/description.xml",
		"OPT":           `"http://schemas.upnp.org/upnp/1/0/"; ns=01`,
		"01-NLS":        d.UDN,
		"SERVER":        s.server,
		"ST":            target,
		"USN":           usn,
	}
}

func (s *ssdp) buildPacket(status string, headers map[string]string) []byte {
	var b bytes.Buffer
	b.WriteString(status + "\r\n")
	// map 顺序随机，但 SSDP 头部无序，控制点都能解析。
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

func (s *ssdp) sendAlive(conn *net.UDPConn) {
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, d := range s.backend.Devices() {
		for _, target := range append([]string{"upnp:rootdevice"}, ssdpTargets...) {
			h := s.headers(d, target)
			h["NTS"] = "ssdp:alive"
			h["NT"] = target
			delete(h, "ST")
			packet := s.buildPacket("NOTIFY * HTTP/1.1", h)
			_ = conn.SetWriteDeadline(nowPlus(2))
			_, _ = conn.WriteToUDP(packet, group)
			_ = conn.SetWriteDeadline(zeroTime())
		}
	}
}

func (s *ssdp) sendBye(conn *net.UDPConn) {
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, d := range s.backend.Devices() {
		for _, target := range append([]string{"upnp:rootdevice"}, ssdpTargets...) {
			h := map[string]string{
				"HOST": "239.255.255.250:1900",
				"NT":   target,
				"NTS":  "ssdp:byebye",
				"USN":  d.UDN + "::" + target,
			}
			_ = conn.SetWriteDeadline(nowPlus(2))
			_, _ = conn.WriteToUDP(s.buildPacket("NOTIFY * HTTP/1.1", h), group)
			_ = conn.SetWriteDeadline(zeroTime())
		}
	}
}

func searchST(msg string) string {
	for _, line := range strings.Split(msg, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "ST") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func searchMX(msg string) int {
	for _, line := range strings.Split(msg, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "MX") {
			var mx int
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &mx); err == nil {
				return mx
			}
		}
	}
	return 0
}
