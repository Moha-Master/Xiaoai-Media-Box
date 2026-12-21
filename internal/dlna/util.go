package dlna

import (
	"context"
	"time"
)

func waitOrDone(_, delaySec int) {
	if delaySec > 0 {
		time.Sleep(time.Duration(delaySec) * time.Second)
	}
}

func nowPlus(sec int) time.Time { return time.Now().Add(time.Duration(sec) * time.Second) }
func zeroTime() time.Time       { return time.Time{} }

// Backend 是 DMR 与业务层之间的窄接口，避免 internal/dlna 反向依赖 internal/app。
type Backend interface {
	Devices() []Device
	Play(speakerID, uri, metadata, mode string) error
	Stop(speakerID string) error
	Pause(speakerID string) error
	Resume(speakerID string) error
	Seek(speakerID, target string) error
	SetVolume(speakerID string, value int) error
	Volume(speakerID string) int
	SetMute(speakerID string, on bool) error
	Muted(speakerID string) bool
	Status(speakerID string) Status
}

type Device struct {
	ID   string // speaker id（同时是 DMR 路径段）
	Name string // friendlyName
	UDN  string // uuid:...
	Mode string // 该音箱偏好的 transcode mode（auto/bounded/unbounded）
}

type Status struct {
	URI      string
	Metadata string
	Playing  bool
	State    string // STOPPED | PLAYING | PAUSED_PLAYBACK | TRANSITIONING | NO_MEDIA_PRESENT
	Position time.Duration
	Duration time.Duration
	Volume   int
	Muted    bool
	HasMedia bool
}

var _ = context.Background
