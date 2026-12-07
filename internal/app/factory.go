package app

import (
	"fmt"
	"io"
	"strings"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/config"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/sshcred"
	"github.com/Moha-Master/Xiaoai-Media-Box/internal/xiaomi"
)

// newPlayer 按 speaker.control 选择传输层：
//   - ssh   本地/局域网直接 ssh → ubus（需 ssh_host + 加密凭据）
//   - cloud MiNA 云代理（默认，需 xiaomi 凭据）
//   - noop  只打日志（**只能**在配置里显式写 control=noop）
//
// 设备固件（runtime）不决定传输层：增强固件也可以走云端、原厂机也可以走 SSH。
//
// **绝不自动降级成 noop**：缺凭据、control 写错、云端客户端建不起来，一律
// 返回错误让启动失败。静默降级会让用户以为在播（状态条在走、音箱没声），
// 还会把假播放写回网易云——2026-12-02 就是这样误报了 75 条。
func newPlayer(sp config.SpeakerConfig, x config.XiaomiConfig, creds sshcred.File) (player.Player, error) {
	switch strings.ToLower(sp.Control) {
	case "ssh":
		cred, ok := creds[sp.ID]
		if !ok || cred.Type == "" {
			return nil, fmt.Errorf("没有 SSH 凭据（私钥/密码）：请在「设置 → 音箱 → %s」上传后重启，或把 control 改成 cloud", sp.Name)
		}
		return player.NewUbusSSH(sp, cred)
	case "cloud":
		return xiaomi.NewPlayer(sp, x)
	case "noop":
		return player.NewNoop(), nil
	default:
		return nil, fmt.Errorf("control=%q 不支持（可选 cloud / ssh；noop 只允许在配置里显式设置）", sp.Control)
	}
}

// newProbe 按 status_mode 构造状态通道。它是**独立的一根轴**：
//
//   - 与控制通道同源（control=ssh+status=ssh / control=cloud+status=cloud）→ 复用播放器；
//   - 跨源（例如云端控制 + SSH 轮询）→ 单独建一个只读探测；SSH 会多一条常驻连接，
//     云端复用 App.cloud（不重复登录）。返回的 Closer 由 Session.stop 关闭。
func newProbe(a *App, sp config.SpeakerConfig, ctl player.Player) (player.StatusProbe, io.Closer, error) {
	sameControl := func(c string) bool { return strings.EqualFold(sp.Control, c) }
	switch sp.StatusMode {
	case "ssh":
		if sameControl("ssh") {
			if p, ok := ctl.(player.StatusProbe); ok {
				return p, nil, nil
			}
			return nil, nil, fmt.Errorf("%s 的 SSH 控制通道不支持状态回读", sp.Name)
		}
		cred, ok := a.sshCreds[sp.ID]
		if !ok || cred.Type == "" {
			return nil, nil, fmt.Errorf("status_mode=ssh 需要 SSH 凭据：请在「设置 → 音箱 → %s」上传", sp.Name)
		}
		p, err := player.NewUbusSSH(sp, cred)
		if err != nil {
			return nil, nil, err
		}
		probe, ok := p.(player.StatusProbe)
		if !ok {
			return nil, nil, fmt.Errorf("%s 的 SSH 探测通道不可用", sp.Name)
		}
		var closer io.Closer
		if c, ok := p.(io.Closer); ok {
			closer = c
		}
		return probe, closer, nil
	case "cloud":
		if sameControl("cloud") {
			if p, ok := ctl.(player.StatusProbe); ok {
				return p, nil, nil
			}
			return nil, nil, fmt.Errorf("%s 的云端控制通道不支持状态回读", sp.Name)
		}
		if a.cloud == nil {
			return nil, nil, fmt.Errorf("status_mode=cloud 需要小米账号凭据")
		}
		if sp.DeviceID == "" {
			return nil, nil, fmt.Errorf("status_mode=cloud 需要填 speakers[].device_id")
		}
		return xiaomi.NewProbe(a.cloud, sp.DeviceID), nil, nil
	}
	return nil, nil, nil
}
