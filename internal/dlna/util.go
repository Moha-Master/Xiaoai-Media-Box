package dlna

import (
	"context"
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func listenConfigReuse() net.ListenConfig {
	ifaces := multicastInterfaces()
	return net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		var firstErr error
		_ = c.Control(func(fd uintptr) {
			// HA 的 SSDP 也绑 1900；双方都开 REUSEADDR 才能共存。
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			// Go 1.26 移除了 UDPConn.JoinGroup/SetMulticastLoopback，
			// 直接下 socket 选项（SSDP 收组播 + 本机控制点也能收到我们的 NOTIFY）。
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 1)
			for _, iface := range ifaces {
				err := unix.SetsockoptIPMreqn(int(fd), unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP,
					&unix.IPMreqn{Multiaddr: [4]byte{239, 255, 255, 250},
						Ifindex: int32(iface.Index)})
				if err != nil && firstErr == nil {
					firstErr = err
				}
			}
		})
		return firstErr
	}}
}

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
