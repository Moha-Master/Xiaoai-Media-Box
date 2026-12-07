package player

import "errors"

// ErrorClass 把「设备调用失败」分成四类。分类只服务于两件事：
//
//  1. 可达性判定：只有 ErrTransport 计入离线计数；
//  2. 恢复策略：ErrAuth 要提示重新登录，ErrNoData 说明设备可达但还没就绪，
//     其余都是"设备活着、这次操作没成功"。
//
// 不要拿字符串包含去判类别（各家错误文本会变），所有设备实现都必须显式 Wrap。
type ErrorClass int

const (
	// ErrCommand：设备可达，命令被拒绝或业务失败（ubus code != 0、远端命令退出码非 0）。
	ErrCommand ErrorClass = iota
	// ErrTransport：连不上 / 连接中断 / 超时。**不保证命令是否已经执行**，
	// 所以调用方绝不能自动重发（见 player 包顶部约定）。
	ErrTransport
	// ErrAuth：凭据无效（SSH 认证失败、MiNA token 续期后仍 401）。
	ErrAuth
	// ErrNoData：链路正常，但设备没给出可用数据（刚重启、mediaplayer 还没起）。
	// 它的存在是为了避免把「能连上但没播」误判成离线。
	ErrNoData
)

func (c ErrorClass) String() string {
	switch c {
	case ErrTransport:
		return "transport"
	case ErrAuth:
		return "auth"
	case ErrNoData:
		return "no_data"
	default:
		return "command"
	}
}

// Error 给底层错误挂上类别。Error() 原样返回底层文本，避免日志/测试被前缀干扰。
type Error struct {
	Class ErrorClass
	Err   error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Wrap 给错误分类；已经分过类的原样返回（不重复包裹）。
func Wrap(class ErrorClass, err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return err
	}
	return &Error{Class: class, Err: err}
}

// ClassOf 返回错误类别；未分类的错误按 ErrCommand 处理。
//
// 默认值刻意不是 ErrTransport：宁可漏判一次离线（等下一拍探测），
// 也不要把一次业务错误当成设备掉线去冻结播放器。
func ClassOf(err error) ErrorClass {
	if err == nil {
		return ErrCommand
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Class
	}
	return ErrCommand
}
