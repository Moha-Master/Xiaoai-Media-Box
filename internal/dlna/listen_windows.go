//go:build windows

package dlna

import (
	"net"
	"syscall"
	"unsafe"
)

// Windows 支持是实验性的（未实机验证）：这里尽力把 SSDP socket 配好，
// 任何一步失败都不阻塞启动——最坏情况是组播发现不可用，服务其余功能正常。

// ws2Setsockopt 是 winsock 的 setsockopt：标准库 syscall 只导出
// SetsockoptInt/Timeval/Linger，加组播成员要传结构体，只能直接调 DLL。
var ws2Setsockopt = syscall.NewLazyDLL("ws2_32.dll").NewProc("setsockopt")

// ipMreq 对应 winsock 的 ip_mreq：imr_multiaddr + imr_interface
// （0.0.0.0 = INADDR_ANY，由协议栈自选出口接口；Windows 不按 ifindex 定位）。
type ipMreq struct {
	Multiaddr     [4]byte
	InterfaceAddr [4]byte
}

func listenConfigReuse() net.ListenConfig {
	return net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		_ = c.Control(func(fd uintptr) {
			h := syscall.Handle(fd)
			// HA 的 SSDP 也绑 1900；双方都开 REUSEADDR 才能共存。
			_ = syscall.SetsockoptInt(h, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			// 组播回环：Windows 默认开启，显式设置与 unix 行为对齐。
			_ = syscall.SetsockoptInt(h, syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
			mreq := ipMreq{Multiaddr: [4]byte{239, 255, 255, 250}}
			// setsockopt 返回 0 成功、SOCKET_ERROR 失败；失败只影响组播收包。
			// syscall.Handle 是命名类型，LazyProc.Call 要裸 uintptr。
			ws2Setsockopt.Call(uintptr(h), uintptr(syscall.IPPROTO_IP), uintptr(syscall.IP_ADD_MEMBERSHIP),
				uintptr(unsafe.Pointer(&mreq)), uintptr(unsafe.Sizeof(mreq)))
		})
		return nil
	}}
}
