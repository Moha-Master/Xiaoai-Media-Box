package app

// TTS 覆盖层（overlay）：设备主引擎被 TTS/播报/闹钟临时借用期间，服务端的
// 音乐逻辑整体冻结。
//
// 为什么需要服务端闸门（不能只靠设备上报帧）：
//   - 覆盖层期间设备上报的是主曲 stash 冻结值（position/audio_id 都是覆盖层
//     开始前的），服务端若照常跑 syncWithDevice / advanceByTimer /
//     tracker.observe，会把「音乐其实没在放」的时间当成播放累计（写回网易云
//     的假记录），或在曲尾误判切歌/重推；
//   - 本服务下发的 TTS 在 dispatch 当拍就置位，不等第一帧（推送模式下帧最多
//     滞后一个采样周期，轮询模式更慢）；
//   - 设备原生覆盖层（整点报时/闹钟/音量播报）不经过本服务，只能靠上报帧里的
//     overlay=1 位识别——consumeDeviceFrame 覆盖这一路。
//
// 解除条件（先到先算）：
//   - 收到 overlay=0 的新帧，且已过最小保持时间（dispatch 前在途的旧帧不可信，
//     见 overlayMinHold）；
//   - 时限到期：duration+宽限 / 默认宽限；每收到一帧 overlay=1 顺延
//     overlayFrameGrace（覆盖闹钟循环响铃这类帧持续到达的场景）；
//   - 新内容接管（startCurrent / 切歌 / 直播 / 投屏 / 停止）——设备侧同样会
//     overlay_cancel，两边保持一致。
//
// 覆盖层**不改音乐队列真值一个字**：不 MarkPaused、不 Reset、不推窗。对外视图
// 只冻结位置（freezeView），恢复后设备把主曲锚回 stash 位置，进度条不会回跳。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

const (
	// overlayMinHold 是覆盖层闸门的最小保持时间：dispatch 后这个窗口内到达的
	// 普通帧可能是 dispatch 前在途的旧帧（设备在收到 TTS 指令前采的样），
	// 不能拿它解除闸门或对账。推送模式的事件帧（overlay=1）在 200ms 轮询内
	// 就会到，1.5s 足够覆盖。
	overlayMinHold = 1500 * time.Millisecond
	// overlayFrameGrace 是每收到一帧 overlay=1 就把时限顺延这么多。
	overlayFrameGrace = 60 * time.Second
	// overlayDefaultGrace 是 duration 未知时的兜底时限（覆盖层帧一直不来
	// 的最坏情况：状态通道坏了/none 模式，音乐逻辑不能永久冻结）。
	overlayDefaultGrace = 150 * time.Second
	// overlayDurGrace 是 duration 之后追加的宽限：恢复要现取直链+缓冲
	// （实测 2.5~4s），再加上一帧上报的滞后，留足余量。
	overlayDurGrace = 90 * time.Second
)

// ErrOverlayUnsupported 是播放器不支持覆盖层播报（control=noop 只打日志、
// 不出声）时的错误。HTTP 层把它映射成 501。
var ErrOverlayUnsupported = errors.New("当前播放器不支持 TTS 覆盖层播报（control=noop 不出声）")

// PlayTTS 让设备以覆盖层方式播报一段外部音频 URL（HA tts.speak / 通知音）。
// 音乐队列真值一个字不改：设备播完自动回原曲原位置；服务端只在覆盖层存续
// 期间冻结音乐推进/写回/对账（见文件头注释）。
//
// durationMs 可选：>0 时下发给设备并用于时限估算。
func (s *Session) PlayTTS(ctx context.Context, url string, durationMs int) error {
	op, ok := s.player.(player.OverlayPlayer)
	if !ok {
		return ErrOverlayUnsupported
	}
	// 与 pause/stop/intent 批次同一把锁：TTS 和其它设备命令按顺序执行。
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if err := s.dev(func() error { return op.PlayOverlay(ctx, url, durationMs) }); err != nil {
		return err
	}
	s.beginOverlay("tts", durationMs)
	// 轮询模式：立刻加密回读一次（播放器 opMu 保证排在 dispatch 之后），
	// 尽快拿到 overlay=1 帧；推送模式没有探针，这里是空操作。
	s.probeSoon("TTS 覆盖层")
	return nil
}

// beginOverlay 置位/顺延覆盖层闸门。source 只进日志（"tts"=本服务下发，
// "device"=设备上报帧发现的原生覆盖层）。重复置位（第二条 TTS 打断第一条）
// 只顺延时限：冻结位置与起始时刻保留第一次的——那才是音乐的真位置。
func (s *Session) beginOverlay(source string, durationMs int) {
	now := time.Now()
	until := now.Add(overlayDefaultGrace)
	if durationMs > 0 {
		until = now.Add(time.Duration(durationMs)*time.Millisecond + overlayDurGrace)
	}
	s.overlayMu.Lock()
	fresh := !s.overlayOn
	if fresh {
		s.overlayOn = true
		s.overlaySince = now
		// 冻结位置 = 当前队列位置（设备的 stash 也是引擎当前位置，
		// 两者在采样漂移内一致）。
		s.overlayPos = int64(s.q.View(0).PositionMs)
	}
	s.overlayUntil = until
	s.overlayMu.Unlock()
	if fresh {
		log.Printf("[%s] 🔊 覆盖层开始（%s），音乐推进/写回/对账冻结", s.speaker.Name, source)
	}
}

// overlayActive 报告覆盖层是否仍在时限内（调度器/视图/状态签名共用）。
func (s *Session) overlayActive() bool {
	s.overlayMu.Lock()
	defer s.overlayMu.Unlock()
	return s.overlayOn && time.Now().Before(s.overlayUntil)
}

// overlayFlagged 报告闸门是否置位（不看时限：到期后仍需等一帧非覆盖层数据
// 或内容接管来解除，防止旧帧乱锚定）。
func (s *Session) overlayFlagged() bool {
	s.overlayMu.Lock()
	defer s.overlayMu.Unlock()
	return s.overlayOn
}

// overlayHeld 报告是否已过最小保持时间（在此之前普通帧按旧帧丢弃）。
func (s *Session) overlayHeld() bool {
	s.overlayMu.Lock()
	defer s.overlayMu.Unlock()
	return s.overlayOn && !time.Now().Before(s.overlaySince.Add(overlayMinHold))
}

// overlayFreezePos 返回对外视图的冻结位置（ok=false 表示无覆盖层）。
func (s *Session) overlayFreezePos() (int, bool) {
	s.overlayMu.Lock()
	defer s.overlayMu.Unlock()
	if !s.overlayOn || !time.Now().Before(s.overlayUntil) {
		return 0, false
	}
	return int(s.overlayPos), true
}

// clearOverlay 解除闸门。reason 只进日志。
func (s *Session) clearOverlay(reason string) {
	s.overlayMu.Lock()
	was := s.overlayOn
	s.overlayOn = false
	s.overlayMu.Unlock()
	if was {
		log.Printf("[%s] 🔊 覆盖层结束（%s），恢复音乐对账", s.speaker.Name, reason)
	}
}

// consumeDeviceFrame 消费一帧新的设备状态（runScheduler 在数据代次变化时调）。
// 覆盖层帧只做闸门记账；其余帧按 直播/投屏/音乐 三路对账，覆盖层闸门置位时
// 先解除再对账（恢复帧负责把主曲位置锚回来）。
func (s *Session) consumeDeviceFrame(ctx context.Context, st player.DeviceStatus) {
	if st.Overlay {
		// 这一帧的位置/曲目是主曲的 stash 冻结值，对账没有意义；只把闸门
		// 时限顺延（设备原生覆盖层：整点报时/闹钟/音量播报也走这里）。
		s.beginOverlay("device", 0)
		return
	}
	live, casting := s.isLive(), s.isDLNA()
	// 闸门解除的两个特例（都只在音乐路径生效；直播/投屏照常对账）：
	//  1. dispatch 前在途的旧帧（active 且未到最小保持时间）：丢弃，闸门保留，
	//     等下一帧 overlay=1 顺延或 overlay=0 解除；
	//  2. 恢复中的过渡帧（status=3 且无曲目数据：gap_hold/起播缓冲）：
	//     覆盖层结束到主曲真的响之间设备会经过这一档。此时解除闸门会让
	//     视图提前解冻，把覆盖层期间的本地插值漏出来——恢复帧一到又锚回
	//     stash 位置，进度条前跳一下再回跳（2026-12-22 实机复盘）。等一帧
	//     带数据的再解除，解除与重锚同拍完成。
	// 时限到期是最终保险丝：两个特例都不再拦。
	if s.overlayFlagged() && s.overlayActive() && !live && !casting {
		switch {
		case !s.overlayHeld():
			return
		case st.Status == 3 && st.TrackID() == 0:
			return
		}
	}
	if s.overlayFlagged() {
		s.clearOverlay("设备已恢复")
	}
	switch {
	case live:
		// 直播对账：认频道身份/播放态，绝不碰音乐队列（见 live.go）。
		s.liveSync(st)
	case casting:
		// 投屏对账：只更新投屏自己的状态，绝不碰音乐队列。
		s.dlnaSync(st)
	default:
		s.syncWithDevice(ctx, st)
	}
}

// ---------- HTTP ----------

// hTTS 让音箱以覆盖层方式播报一段外部音频（POST /api/tts）。
// HA 的 tts.speak / 通知音走这里；音乐队列不动，设备播完自动恢复。
//
// Body：{"url":"https://ha/api/tts_proxy/x.mp3","duration_ms":8000,
// "speaker":"living"}。url 必须 http(s)（设备直接拉流）。
// **日志不记完整 URL**：tts_proxy 的路径里带访问凭据，只记主机名。
func (a *App) hTTS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL        string `json:"url"`
		Speaker    string `json:"speaker"`
		DurationMs int    `json:"duration_ms"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, fmt.Errorf("请求体不是合法 JSON: %w", err))
		return
	}
	u, err := parseOverlayURL(req.URL)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s, err := a.pickSession(r, req.Speaker)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.PlayTTS(ctx, u, req.DurationMs); err != nil {
		if errors.Is(err, ErrOverlayUnsupported) {
			writeErr(w, http.StatusNotImplemented, err)
			return
		}
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "speaker": s.speaker.ID, "overlay": true})
}

// parseOverlayURL 校验播报地址：只收带 host 的 http(s)。
func parseOverlayURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("缺少 url（播报地址）")
	}
	if len(s) > 4096 {
		return "", fmt.Errorf("url 过长（上限 4096）")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("url 必须是 http(s) 地址（设备直接拉流）")
	}
	return s, nil
}
