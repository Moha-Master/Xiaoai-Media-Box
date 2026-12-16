package netease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/util"
)

// listeningRightsURL 是「看广告免费听」权益的查询端点。
//
// 上游（客户端）走的是安卓的 xeapi 加密通道，但**明文表单同样可用**：2026-12-16
// 实测四种客户端身份（web / android / ios / pc-client）在 music.163.com 与
// interface3.music.163.com 上都返回完整 data。走明文就不必碰库的全局 jar——
// xeapi 会把登录 jar 里的 os=pc 一起发出去，那条安卓接口收到 os=pc 会静默回
// HTTP 200 + 空体（见 wire_matrix_live_test.go 的注释）。
//
// 声明成变量只是为了单测把它指向 httptest（与 weapiBase 同一种做法）。
var listeningRightsURL = weapiHost + "/api/ad/homepage/free/tab/extend/v2"

// ListeningRights 是账号当前「免费听」权益的读数。
//
// 这是**纯查询**（entrance=FREE_LISTEN_RN）：不领取、不构造 exposureTime/clickTime
// 那类行为凭证。剩余时长决定 VIP 曲能否整首播放；没有额度时上游按试听片段结算。
type ListeningRights struct {
	RemainingMs int64  `json:"remaining_ms"`
	Title       string `json:"title"`
	ActionTitle string `json:"action_title"`
	Status      string `json:"status"`
	UpperLimit  bool   `json:"upper_limit"`
}

// ListeningRights 读取当前账号的免费听权益。使用运行期生效的客户端身份
// （config.netease_identity），与取直链那条链路保持同一套 header / cookie。
func (n *Netease) ListeningRights(ctx context.Context) (ListeningRights, error) {
	body, err := n.postPlain(ctx, n.identityOrDefault(), listeningRightsURL, map[string]string{
		"entrance": "FREE_LISTEN_RN",
	})
	if err != nil {
		return ListeningRights{}, err
	}
	if len(body) == 0 {
		// 空体在 xeapi 上是「身份 cookie 混进了 os=pc」的信号；明文正常不会出现，
		// 但真遇到时先把话说清楚，别让人去怀疑网络。
		return ListeningRights{}, errors.New("权益查询返回空响应（确认网易云已登录）")
	}

	var r struct {
		Code flexInt `json:"code"` // 失败态可能是字符串 "500"
		Data struct {
			Title               string  `json:"title"`
			RightsRemainingTime flexInt `json:"rightsRemainingTime"`
			ActionTitle         string  `json:"actionTitle"`
			Status              string  `json:"status"`
			RightsUpperLimit    bool    `json:"rightsUpperLimit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return ListeningRights{}, fmt.Errorf("权益查询响应解析失败：%w: %s", err, util.Snippet(body))
	}
	if int64(r.Code) != 200 {
		return ListeningRights{}, fmt.Errorf("权益查询失败：code=%d %s", int64(r.Code), util.Snippet(body))
	}

	out := ListeningRights{
		RemainingMs: int64(r.Data.RightsRemainingTime),
		Title:       r.Data.Title,
		ActionTitle: r.Data.ActionTitle,
		Status:      r.Data.Status,
		UpperLimit:  r.Data.RightsUpperLimit,
	}
	return out, nil
}
