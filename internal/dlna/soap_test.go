package dlna

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/relay"
)

type fakeBackend struct {
	uri, target string
	volume      int
	muted       bool
	paused      bool
	stopped     bool
	status      Status
}

func (f *fakeBackend) Devices() []Device {
	return []Device{{ID: "abc123", Name: "客厅音箱", UDN: "uuid:00000000-0000-0000-0000-abc123"}}
}
func (f *fakeBackend) Play(_, uri, _, _ string) error {
	f.uri = uri
	f.status.HasMedia = true
	f.status.URI = uri
	f.status.State = "PLAYING"
	return nil
}
func (f *fakeBackend) Stop(string) error               { f.stopped = true; return nil }
func (f *fakeBackend) Pause(string) error              { f.paused = true; return nil }
func (f *fakeBackend) Resume(string) error             { f.paused = false; return nil }
func (f *fakeBackend) Seek(_, target string) error     { f.target = target; return nil }
func (f *fakeBackend) SetVolume(_ string, v int) error { f.volume = v; return nil }
func (f *fakeBackend) Volume(string) int               { return f.volume }
func (f *fakeBackend) SetMute(_ string, on bool) error { f.muted = on; return nil }
func (f *fakeBackend) Muted(string) bool               { return f.muted }
func (f *fakeBackend) Status(string) Status {
	f.status.Volume, f.status.Muted = f.volume, f.muted
	return f.status
}

func TestRootDescription(t *testing.T) {
	b := &fakeBackend{}
	svc := NewService(relay.NewPipeline(relay.PipelineConfig{WorkDir: t.TempDir()}), "http://192.168.1.122:8907", b)
	body := rootDescription(b.Devices()[0], svc.base)
	s := string(body)
	var root struct{ XMLName xml.Name }
	if err := xml.Unmarshal(body, &root); err != nil {
		t.Fatalf("XML 不合法：%v", err)
	}
	for _, want := range []string{"MediaRenderer:1", "客厅音箱", "uuid:00000000-0000-0000-0000-abc123",
		"http://192.168.1.122:8907/dlna/abc123/", "AVTransport", "RenderingControl", "ConnectionManager"} {
		if !strings.Contains(s, want) {
			t.Errorf("描述里缺 %q", want)
		}
	}
}

func TestSOAPSetURIAndQueries(t *testing.T) {
	b := &fakeBackend{}
	svc := NewService(relay.NewPipeline(relay.PipelineConfig{WorkDir: t.TempDir()}), "http://192.168.1.122:8907", b)

	soap := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">` +
		`<InstanceID>0</InstanceID><CurrentURI>http://x/y.mp4</CurrentURI><CurrentURIMetaData/>` +
		`</u:SetAVTransportURI></s:Body></s:Envelope>`
	req := httptest.NewRequest("POST", "/dlna/abc123/control", strings.NewReader(soap))
	req.RemoteAddr = "192.168.1.50:50000"
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "SetAVTransportURIResponse") {
		t.Fatalf("SetAVTransportURI code=%d body=%s", rec.Code, rec.Body.String())
	}
	if b.uri != "http://x/y.mp4" {
		t.Fatalf("backend uri=%q", b.uri)
	}

	for _, tc := range []struct{ action, want string }{
		{"GetTransportInfo", "CurrentTransportState"},
		{"GetPositionInfo", "TrackDuration"},
		{"GetMediaInfo", "CurrentURI"},
	} {
		soap = `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` + tc.action +
			` xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:` + tc.action + `></s:Body></s:Envelope>`
		req = httptest.NewRequest("POST", "/dlna/abc123/control", strings.NewReader(soap))
		req.RemoteAddr = "192.168.1.50:50000"
		rec = httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s code=%d body=%s", tc.action, rec.Code, rec.Body.String())
		}
	}
}

func TestLANOnly(t *testing.T) {
	b := &fakeBackend{}
	svc := NewService(relay.NewPipeline(relay.PipelineConfig{WorkDir: t.TempDir()}), "http://192.168.1.122:8907", b)
	req := httptest.NewRequest("GET", "/dlna/abc123/description.xml", nil)
	req.RemoteAddr = "127.0.0.1:12345" // 反代过来的公网请求
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("loopback 应被拒，code=%d", rec.Code)
	}
	// 媒体 locator 同样匿名，也必须挡掉回环/反代请求。
	req2 := httptest.NewRequest("GET", "/dm/x/index.m3u8", nil)
	req2.RemoteAddr = "127.0.0.1:12345"
	rec2 := httptest.NewRecorder()
	svc.ServeMedia(rec2, req2, "x", "index.m3u8")
	if rec2.Code != 403 {
		t.Fatalf("媒体端点 loopback 应被拒，code=%d", rec2.Code)
	}
}

func TestSubscriptionAndNotify(t *testing.T) {
	b := &fakeBackend{}
	b.status = Status{HasMedia: true, State: "PLAYING", URI: "http://x/y.mp4", Position: time.Second, Duration: 10 * time.Second}
	svc := NewService(relay.NewPipeline(relay.PipelineConfig{WorkDir: t.TempDir()}), "http://192.168.1.122:8907", b)
	cb := httptest.NewServer(makeNotifyHandler())
	defer cb.Close()
	req := httptest.NewRequest("SUBSCRIBE", "/dlna/abc123/event", nil)
	req.RemoteAddr = "192.168.1.50:50000"
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("CALLBACK", "<"+cb.URL+">")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("SID") == "" {
		t.Fatalf("SUBSCRIBE code=%d sid=%q", rec.Code, rec.Header().Get("SID"))
	}
	svc.Changed("abc123")
	select {
	case body := <-notifyCh:
		if !bytes.Contains(body, []byte("TransportState")) {
			t.Fatalf("NOTIFY body=%s", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没收到 NOTIFY")
	}
}

var notifyCh = make(chan []byte, 4)

func makeNotifyHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		notifyCh <- buf.Bytes()
		w.WriteHeader(200)
	}
}

var _ = context.Background
