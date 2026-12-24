package dlna

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/relay"
)

// Service 是 DMR 的全部 HTTP 面：设备描述、SCPD、SOAP 控制、GENA 订阅。
// 转码管线（媒体面）在 relay 包，这里只持有引用——app 层装配共享实例，
// DLNA 投屏与直播/网易云中继走同一条管线实现。
type Service struct {
	backend  Backend
	base     string
	ssdp     *ssdp
	pipeline *relay.Pipeline

	subMu sync.Mutex
	subs  map[string]*subscription // SID -> 回调
}

type subscription struct {
	callback string
	timeout  time.Time
	seq      int
}

func NewService(pipeline *relay.Pipeline, base string, b Backend) *Service {
	base = strings.TrimRight(base, "/")
	return &Service{base: base, backend: b, ssdp: newSSDP(b, base),
		pipeline: pipeline, subs: make(map[string]*subscription)}
}

// Start 只在根 ctx 活着时工作；ctx 结束后发 ssdp:byebye 并停掉全部转码。
func (s *Service) Start(ctx context.Context) error {
	done := make(chan struct{})
	go func() { <-ctx.Done(); close(done) }()
	if err := s.ssdp.start(done); err != nil {
		return err
	}
	go func() {
		<-done
		s.Close()
	}()
	log.Printf("[dlna] DMR 已上线：%s（LAN-only，SSDP UDP 1900）", s.base)
	return nil
}

// Close 停转码与 SSDP（由 Service.Start 的 ctx 收尾调用；幂等）。
func (s *Service) Close() {
	s.subMu.Lock()
	s.subs = make(map[string]*subscription)
	s.subMu.Unlock()
}

func (s *Service) Pipeline() *relay.Pipeline { return s.pipeline }

// ServeMedia 服务 audio-only HLS 的 playlist / 分片；由 App 注册在 /dm/{id}/{file}。
// 与 DMR 控制端点一样只允许 LAN 客户端：媒体 locator 不带任何认证，反代过来的
// 公网请求（RemoteAddr=127.0.0.1）必须挡掉。
func (s *Service) ServeMedia(w http.ResponseWriter, r *http.Request, id, file string) {
	if !LanOnly(w, r) {
		return
	}
	s.pipeline.ServeFile(w, r, id, file)
}

// ---------- HTTP ----------

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !LanOnly(w, r) {
		return
	}
	// /dlna/<speakerID>/{description.xml|AVTransport.xml|control|event}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "dlna" {
		http.NotFound(w, r)
		return
	}
	speaker, tail := parts[1], parts[2]
	dev := s.findDevice(speaker)
	if dev == nil {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.Method == http.MethodGet && tail == "description.xml":
		writeXML(w, 200, rootDescription(*dev, s.base))
	case r.Method == http.MethodGet && strings.HasSuffix(tail, ".xml"):
		name := strings.TrimSuffix(tail, ".xml")
		if _, ok := serviceTypes[name]; !ok {
			http.NotFound(w, r)
			return
		}
		writeXML(w, 200, serviceDescription(name))
	case r.Method == http.MethodPost && tail == "control":
		s.serveControl(w, r, *dev)
	case r.Method == http.MethodPut && tail == "event" || r.Method == "SUBSCRIBE" && tail == "event":
		s.subscribe(w, r, speaker)
	case r.Method == http.MethodDelete && tail == "event" || r.Method == "UNSUBSCRIBE" && tail == "event":
		s.unsubscribe(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) findDevice(id string) *Device {
	for _, d := range s.backend.Devices() {
		if d.ID == id {
			cp := d
			return &cp
		}
	}
	return nil
}

// LanOnly 把反代/公网请求挡在 DMR 之外。控制器和音箱都在 LAN 上，
// 而 systemd 上反代过来的请求 RemoteAddr 是 127.0.0.1——正好当天然防火墙。
func LanOnly(w http.ResponseWriter, r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() ||
		(!ip.IsPrivate() && !ip.IsLinkLocalUnicast()) {
		http.Error(w, "DLNA endpoints are LAN-only", http.StatusForbidden)
		return false
	}
	return true
}

func writeXML(w http.ResponseWriter, code int, body []byte) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// ---------- SOAP ----------

type soapEnvelope struct {
	Body struct {
		Action soapAction `xml:",any"`
	} `xml:"Body"`
}

type soapAction struct {
	XMLName xml.Name
	Args    []soapArg `xml:",any"`
}

type soapArg struct {
	XMLName xml.Name
	Text    string `xml:",chardata"`
}

func (s *Service) serveControl(w http.ResponseWriter, r *http.Request, dev Device) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		soapFault(w, soapFailMsg(401, err.Error()))
		return
	}
	var env soapEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		soapFault(w, soapFailMsg(401, err.Error()))
		return
	}
	act := env.Body.Action
	if act.XMLName.Local == "" {
		soapFault(w, soapFailMsg(401, "空 SOAPAction"))
		return
	}
	args := make(map[string]string, len(act.Args))
	for _, a := range act.Args {
		args[a.XMLName.Local] = a.Text
	}
	svc := serviceOf(act.XMLName.Space)
	if svc == "" {
		// 少数控制点不带命名空间；按 action 名猜一次，仍不强依赖 SOAPACTION 头。
		svc = serviceByAction(act.XMLName.Local)
	}
	if svc == "" {
		soapFault(w, soapFail(401, "未知服务 %q", act.XMLName.Space))
		return
	}
	resp, perr := s.dispatch(r.Context(), dev, svc, act.XMLName.Local, args)
	if perr != nil {
		log.Printf("[dlna] %s.%s → fault %v", svc, act.XMLName.Local, perr)
		soapFault(w, perr)
		return
	}
	// 写操作（SetAVTransportURI/Play/Pause/Seek/Stop…）留一行便于诊断；
	// 高频轮询（控制点每秒查位置/状态）不打日志，否则 journal 全是噪声。
	switch svc + "." + act.XMLName.Local {
	case "AVTransport.GetPositionInfo", "AVTransport.GetTransportInfo", "AVTransport.GetMediaInfo":
	default:
		log.Printf("[dlna] %s.%s → ok", svc, act.XMLName.Local)
	}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	fmt.Fprintf(&b, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%sResponse xmlns:u="%s">`, act.XMLName.Local, serviceTypes[svc])
	for k, v := range resp {
		fmt.Fprintf(&b, "<%s>%s</%s>", k, xmlEscape(v), k)
	}
	fmt.Fprintf(&b, `</u:%sResponse></s:Body></s:Envelope>`, act.XMLName.Local)
	writeXML(w, 200, b.Bytes())
}

func serviceOf(space string) string {
	for name, typ := range serviceTypes {
		if space == typ {
			return name
		}
	}
	return ""
}

func serviceByAction(action string) string {
	switch action {
	case "SetAVTransportURI", "Play", "Pause", "Stop", "Seek", "GetTransportInfo",
		"GetPositionInfo", "GetMediaInfo", "GetDeviceCapabilities", "GetTransportSettings",
		"GetCurrentTransportActions", "SetNextAVTransportURI", "Next", "Previous":
		return "AVTransport"
	case "GetVolume", "SetVolume", "GetMute", "SetMute", "ListPresets", "GetPresets":
		return "RenderingControl"
	case "GetProtocolInfo", "GetCurrentConnectionIDs", "GetCurrentConnectionInfo":
		return "ConnectionManager"
	}
	return ""
}

type soapError struct {
	code int
	msg  string
}

func (e soapError) Error() string { return e.msg }

func soapFailMsg(code int, msg string) error { return soapError{code: code, msg: msg} }

func soapFail(code int, format string, args ...any) error {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return soapError{code: code, msg: msg}
}

func soapFault(w http.ResponseWriter, err error) {
	code, msg := 501, err.Error()
	var se soapError
	if errors.As(err, &se) {
		code = se.code
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code, xmlEscape(msg))
	writeXML(w, 500, b.Bytes())
}

func (s *Service) dispatch(ctx context.Context, dev Device, svc, action string, args map[string]string) (map[string]string, error) {
	id := dev.ID
	st := s.backend.Status(id)
	ok := func() map[string]string { return map[string]string{} }
	switch svc + "." + action {
	case "AVTransport.SetAVTransportURI":
		uri := args["CurrentURI"]
		if uri == "" {
			return nil, soapFail(402, "CurrentURI 为空")
		}
		if err := s.backend.Play(id, uri, args["CurrentURIMetaData"], dev.Mode); err != nil {
			return nil, soapFail(701, "起播失败：%v", err)
		}
		s.Changed(id)
		return ok(), nil
	case "AVTransport.SetNextAVTransportURI", "AVTransport.Next", "AVTransport.Previous":
		return ok(), nil // 最小集：不维护"下一首"队列
	case "AVTransport.Play":
		if !st.HasMedia {
			return nil, soapFail(701, "没有可播放的内容")
		}
		if err := s.backend.Resume(id); err != nil {
			return nil, soapFail(701, "恢复失败：%v", err)
		}
		s.Changed(id)
		return ok(), nil
	case "AVTransport.Pause":
		if err := s.backend.Pause(id); err != nil {
			return nil, soapFail(701, "暂停失败：%v", err)
		}
		s.Changed(id)
		return ok(), nil
	case "AVTransport.Stop":
		if err := s.backend.Stop(id); err != nil {
			return nil, soapFail(701, "停止失败：%v", err)
		}
		s.Changed(id)
		return ok(), nil
	case "AVTransport.Seek":
		if err := s.backend.Seek(id, args["Target"]); err != nil {
			return nil, soapFail(701, "跳转失败：%v", err)
		}
		s.Changed(id)
		return ok(), nil
	case "AVTransport.GetTransportInfo":
		state, status := st.State, "OK"
		if state == "" {
			state = "NO_MEDIA_PRESENT"
		}
		return map[string]string{"CurrentTransportState": state, "CurrentTransportStatus": status,
			"CurrentSpeed": "1"}, nil
	case "AVTransport.GetPositionInfo":
		if !st.HasMedia {
			return map[string]string{"Track": "0", "TrackDuration": "0:00:00", "RelTime": "0:00:00",
				"AbsTime": "0:00:00", "TrackURI": "", "TrackMetaData": "NOT_IMPLEMENTED"}, nil
		}
		return map[string]string{"Track": "1", "TrackDuration": clock(st.Duration),
			"TrackMetaData": st.Metadata, "TrackURI": st.URI,
			"RelTime": clock(st.Position), "AbsTime": clock(st.Position),
			"RemainingTime": clock(st.Duration - st.Position)}, nil
	case "AVTransport.GetMediaInfo":
		uri, meta, dur := st.URI, st.Metadata, time.Duration(0)
		if st.HasMedia {
			dur = st.Duration
		}
		if meta == "" {
			meta = "NOT_IMPLEMENTED"
		}
		return map[string]string{"NrTracks": boolNum(st.HasMedia), "MediaDuration": clock(dur),
			"CurrentURI": uri, "CurrentURIMetaData": meta, "NextURI": "", "NextURIMetaData": "",
			"PlayMedium": "NETWORK", "RecordMedium": "NOT_IMPLEMENTED", "WriteStatus": "NOT_IMPLEMENTED"}, nil
	case "AVTransport.GetDeviceCapabilities":
		return map[string]string{"PlayMedia": "NETWORK", "RecMedia": "NOT_IMPLEMENTED",
			"RecQualityModes": "NOT_IMPLEMENTED"}, nil
	case "AVTransport.GetTransportSettings":
		return map[string]string{"PlayMode": "NORMAL", "RecQualityMode": "NOT_IMPLEMENTED"}, nil
	case "AVTransport.GetCurrentTransportActions":
		return map[string]string{"Actions": "Play,Pause,Stop,Seek"}, nil
	case "RenderingControl.GetVolume":
		return map[string]string{"CurrentVolume": strconv.Itoa(s.backend.Volume(id))}, nil
	case "RenderingControl.SetVolume":
		v, err := strconv.Atoi(args["DesiredVolume"])
		if err != nil || v < 0 || v > 100 {
			return nil, soapFail(402, "DesiredVolume 不合法")
		}
		if err := s.backend.SetVolume(id, v); err != nil {
			return nil, soapFail(501, "设置音量失败：%v", err)
		}
		return ok(), nil
	case "RenderingControl.GetMute":
		return map[string]string{"CurrentMute": boolNum(s.backend.Muted(id))}, nil
	case "RenderingControl.SetMute":
		on := args["DesiredMute"] == "1" || strings.EqualFold(args["DesiredMute"], "true")
		if err := s.backend.SetMute(id, on); err != nil {
			return nil, soapFail(501, "设置静音失败：%v", err)
		}
		return ok(), nil
	case "RenderingControl.ListPresets", "RenderingControl.GetPresets":
		return map[string]string{"CurrentPresetNameList": "FactoryDefaults", "Presets": "FactoryDefaults"}, nil
	case "ConnectionManager.GetProtocolInfo":
		return map[string]string{"Source": "http-get:*:audio/mpeg:*",
			"Sink": "http-get:*:audio/mpeg:*,http-get:*:audio/mp4:*,http-get:*:video/mp4:*"}, nil
	case "ConnectionManager.GetCurrentConnectionIDs":
		return map[string]string{"ConnectionIDs": "0"}, nil
	case "ConnectionManager.GetCurrentConnectionInfo":
		if st.HasMedia {
			return map[string]string{"RcsID": "0", "AVTransportID": "0", "ProtocolInfo": "http-get:*:audio/mpeg:*",
				"PeerConnectionManager": "", "PeerConnectionID": "-1", "Direction": "Output", "Status": "OK"}, nil
		}
		return nil, soapFail(706, "没有连接")
	}
	return nil, soapFail(401, "不支持的动作 %s.%s", svc, action)
}

// ---------- GENA 事件订阅（最小可用：SUBSCRIBE/NOTIFY LastChange） ----------

func (s *Service) subscribe(w http.ResponseWriter, r *http.Request, speaker string) {
	if r.Header.Get("NT") != "" && r.Header.Get("NT") != "upnp:event" {
		http.Error(w, "bad NT", 400)
		return
	}
	cb := r.Header.Get("CALLBACK")
	u, err := url.Parse(strings.Trim(cb, "<>"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "bad CALLBACK", 400)
		return
	}
	sid, err := relay.NewID()
	if err != nil {
		http.Error(w, "sid", 500)
		return
	}
	s.subMu.Lock()
	s.subs["uuid:"+sid] = &subscription{callback: u.String(), timeout: time.Now().Add(30 * time.Minute)}
	s.subMu.Unlock()
	w.Header().Set("SID", "uuid:"+sid)
	w.Header().Set("TIMEOUT", "Second-1800")
	w.WriteHeader(200)
}

func (s *Service) unsubscribe(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get("SID")
	s.subMu.Lock()
	delete(s.subs, sid)
	s.subMu.Unlock()
	w.WriteHeader(200)
}

// Changed 由业务层在播放状态变化时调用；异步发，不阻塞 SOAP/调度器。
func (s *Service) Changed(speakerID string) {
	st := s.backend.Status(speakerID)
	var b bytes.Buffer
	fmt.Fprintf(&b, `<Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/"><InstanceID val="0">`)
	fmt.Fprintf(&b, `<TransportState val="%s"/>`, xmlEscape(st.State))
	fmt.Fprintf(&b, `<Volume val="%d"/>`, st.Volume)
	b.WriteString(`</InstanceID></Event>`)
	payload := `<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0"><e:property><LastChange>` +
		xmlEscape(b.String()) + `</LastChange></e:property></e:propertyset>`

	s.subMu.Lock()
	var targets []*subscription
	for _, sub := range s.subs {
		if time.Now().After(sub.timeout) {
			continue
		}
		sub.seq++
		targets = append(targets, sub)
	}
	s.subMu.Unlock()
	for _, sub := range targets {
		go func(cb string) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "NOTIFY", cb, strings.NewReader(payload))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
			req.Header.Set("NT", "upnp:event")
			req.Header.Set("NTS", "upnp:propchange")
			client := &http.Client{Timeout: 3 * time.Second}
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}(sub.callback)
	}
}

func boolNum(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func clock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d / time.Second)
	h, m, s := total/3600, total%3600/60, total%60
	return fmt.Sprintf("%d:%02d:%02d", h, m, s)
}

var (
	reTitle    = regexp.MustCompile(`(?s)<(?:[^:>]+:)?title>(.*?)</(?:[^:>]+:)?title>`)
	reDuration = regexp.MustCompile(`duration="([^"]+)"`)
	reDigits   = regexp.MustCompile(`\d+`)
)

// parseTitle 从 DIDL-Lite 元数据里取标题；没有就回退到 URL 的文件名。
// ParseTitle / ParseDuration 是给 app 层复用的 DIDL-Lite 元数据解析。
func ParseTitle(meta, uri string) string      { return parseTitle(meta, uri) }
func ParseDuration(meta string) time.Duration { return parseDuration(meta) }

func parseTitle(meta, uri string) string {
	if m := reTitle.FindStringSubmatch(meta); len(m) == 2 {
		if t := strings.TrimSpace(xmlUnescape(m[1])); t != "" {
			return t
		}
	}
	if u, err := url.Parse(uri); err == nil {
		if base := strings.TrimSpace(u.Path); base != "" {
			parts := strings.Split(base, "/")
			return xmlUnescape(parts[len(parts)-1])
		}
		return u.Host
	}
	return uri
}

func parseDuration(meta string) time.Duration {
	m := reDuration.FindStringSubmatch(meta)
	if len(m) != 2 {
		return 0
	}
	raw := strings.TrimSpace(m[1])
	// DLNA DIDL 的 duration 既有 H:MM:SS(.fff)，也有 ISO-8601（PT4M32S / PT272S）。
	if strings.HasPrefix(raw, "PT") {
		d, err := time.ParseDuration(strings.ToLower(raw[2:]))
		if err == nil {
			return d
		}
	}
	var h, mi, s int
	if n, err := fmt.Sscanf(raw, "%d:%d:%d", &h, &mi, &s); err == nil && n == 3 {
		return time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute + time.Duration(s)*time.Second
	}
	if n, err := fmt.Sscanf(raw, "%d:%d", &mi, &s); err == nil && n == 2 {
		return time.Duration(mi)*time.Minute + time.Duration(s)*time.Second
	}
	if sec, err := strconv.Atoi(reDigits.FindString(raw)); err == nil {
		return time.Duration(sec) * time.Second
	}
	return 0
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func xmlUnescape(s string) string {
	var v struct {
		Text string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte("<x>"+s+"</x>"), &v); err == nil {
		return v.Text
	}
	return s
}
