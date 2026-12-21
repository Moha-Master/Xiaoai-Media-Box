//go:build !windows

package dlna

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenConfigReuse 给 SSDP 监听 socket 下平台相关的选项：
// REUSEADDR（与 HA 的 SSDP 共存）+ 组播回环 + 加入 239.255.255.250 组。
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
