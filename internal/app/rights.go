package app

import (
	"context"
	"log"
	"net/http"
	"time"
)

// 「看广告免费听」权益的读与展示。
//
// 为什么需要它：上游按**此刻账号有没有畅听权益**结算 VIP 曲 —— 有权益给全曲，
// 没有给 20~60 秒的试听片段。服务端不领取权益（那是手机上带行为凭证的操作），
// 只做两件事：
//   1. 设置页显示剩余时长（GET /api/admin/netease/rights）；
//   2. 启动时打一行日志，用来解释「同一首歌今天为什么是全曲/试听」。
//
// 权益变化怎么生效：**不靠轮询**。试听结果不进直链缓存（server.go 的 cacheable），
// 所以用户在手机上领完权益，下一首歌起播（重新取流）就是全曲；队列里残留的
// trial_* 元数据会在这首歌下次进入设备窗口时由 makeWindowTracks → SetPlayable 清掉。

// hAdminNeteaseRights 查询账号的「看广告免费听」权益剩余时长（纯查询，不领取）。
//
// 设置页网易云栏用它显示「剩余 X 小时 Y 分钟」；身份沿用运行期生效的
// netease_identity（与取直链同一套 header/cookie）。上游是外网，给足 15 秒，
// 失败原样回给前端展示，不在服务端缓存——这本来就是个即时读数。
func (a *App) hAdminNeteaseRights(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	rights, err := a.ne.ListeningRights(ctx)
	if err != nil {
		writeErr(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":           true,
		"remaining_ms": rights.RemainingMs,
		"title":        rights.Title,
		"action_title": rights.ActionTitle,
		"status":       rights.Status,
		"upper_limit":  rights.UpperLimit,
		"fetched_at":   time.Now().UnixMilli(),
	})
}

// logListeningRights 在启动时查一次权益并打一行日志。失败只提示、不重试：
// 这是可观测性，不该让启动流程依赖外网。
func (a *App) logListeningRights(ctx context.Context) {
	if a.ne == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := a.ne.ListeningRights(ctx)
	if err != nil {
		log.Printf("🎫 免费听权益：查询失败（%v）—— 不影响播放，VIP 曲按上游实际结算", err)
		return
	}
	if r.RemainingMs <= 0 {
		log.Printf("🎫 免费听权益：无可用时长 —— VIP 曲只播试听片段（在手机上领「看广告免费听」后，下一首起播即生效）")
		return
	}
	d := time.Duration(r.RemainingMs) * time.Millisecond
	log.Printf("🎫 免费听权益：剩余 %dh%02dm（约到 %s）",
		int(d.Hours()), int(d.Minutes())%60,
		time.Now().Add(d).Format("01-02 15:04"))
}
