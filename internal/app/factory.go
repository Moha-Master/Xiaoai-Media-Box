package app

import (
	"fmt"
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
// **绝不自动降级成 noop**：缺凭据、control 写错、云端客户端建不起来，一律
// 返回错误让启动失败。静默降级会让用户以为在播（状态条在走、音箱没声），
// 还会把假播放写回网易云——2026-12-02 就是这样误报了 75 条。
func newPlayer(sp config.SpeakerConfig, x config.XiaomiConfig, creds sshcred.File) (player.Player, error) {
	switch strings.ToLower(sp.Control) {
	case "ssh", "custom":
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
		return nil, fmt.Errorf("control=%q 不支持（可选 cloud / ssh / custom / noop；noop 只允许在配置里显式设置）", sp.Control)
	}
}
