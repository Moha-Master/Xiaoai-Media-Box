package app

import (
	"time"

	"github.com/Moha-Master/Xiaoai-Media-Box/internal/player"
)

// ExternalState 记录当前音箱上正在播放的外部内容 / 未知内容。
//
// 来源口径：
//   - 增强壳：上报明确的 source（"app" / "dlna" / "bt" / "url" / "idle" / "music"）。
//     非自有的外部媒体时标记精确来源（如“米家音乐”、“DLNA 投屏”等）。
//   - 原厂机：没有 source 字段。判据收窄为：只有当设备报出了确定不是我们队列里的
//     陌生 audio_id（有 CP 记账依据）时才报“未知内容”；无 audio_id（纯 TTS/报时/
//     闹钟/空闲）时什么都不宣称，不误报抢占。
type ExternalState struct {
	Active    bool      `json:"active"`
	Source    string    `json:"source"`     // "app" | "dlna" | "bt" | "url" | "unknown"
	Label     string    `json:"label"`      // "米家音乐" | "DLNA 投屏" | "蓝牙音频" | "外部音频" | "未知内容"
	AudioID   string    `json:"audio_id"`   // 设备回报的 audio_id（有则填）
	AudioType string    `json:"audio_type"` // "MUSIC" | "TTS" 等
	Playing   bool      `json:"playing"`
	Status    int       `json:"status"`
	SeenAt    time.Time `json:"seen_at"`
}

func externalLabel(src string) string {
	switch src {
	case "app":
		return "米家音乐"
	case "dlna":
		return "DLNA 投屏"
	case "bt":
		return "蓝牙音频"
	case "url":
		return "外部音频"
	case "unknown":
		return "未知内容"
	default:
		return "外部内容"
	}
}

// isExternalActive 报告当前音箱是否正被外部/未知内容占据。
func (s *Session) isExternalActive() bool {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	return s.ext != nil && s.ext.Active
}

// externalPayload 返回供 API/SSE 渲染的 external 快照。
func (s *Session) externalPayload() (map[string]any, bool) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	if s.ext == nil || !s.ext.Active {
		return nil, false
	}
	return map[string]any{
		"active":     true,
		"source":     s.ext.Source,
		"label":      s.ext.Label,
		"audio_id":   s.ext.AudioID,
		"audio_type": s.ext.AudioType,
		"playing":    s.ext.Playing,
		"status":     s.ext.Status,
	}, true
}

func (s *Session) setExternal(ext *ExternalState) {
	s.extMu.Lock()
	s.ext = ext
	s.extMu.Unlock()
}

func (s *Session) clearExternal() {
	s.extMu.Lock()
	s.ext = nil
	s.extMu.Unlock()
}

// syncExternal 由 syncWithDevice 在最前面调用。
//
// 返回 isExt：若当前音箱正被外部内容管辖，返回 true（调用方应跳过自有队列的对齐与续窗）。
func (s *Session) syncExternal(st player.DeviceStatus) bool {
	if s.isLive() {
		s.clearExternal()
		return false
	}

	// 覆盖层（TTS / 报时 / 闹钟）存续期间，主引擎被临时借用，不构成本质的内容抢占。
	if st.Overlay {
		return false
	}

	// 一、增强壳分支（带 source 字段）
	if st.Source != "" {
		switch st.Source {
		case "music":
			// 自有音乐播放中，清除外部状态
			s.clearExternal()
			return false
		case "idle":
			s.clearExternal()
			return false
		case "live":
			s.clearExternal()
			return false
		case "tts", "alarm":
			// 纯覆盖层播报，不抢占主内容
			return false
		case "app", "dlna", "bt", "url":
			// 明确的外部媒体入口
			if st.Status == 0 {
				s.clearExternal()
				return false
			}
			s.setExternal(&ExternalState{
				Active:    true,
				Source:    st.Source,
				Label:     externalLabel(st.Source),
				AudioID:   st.AudioID,
				AudioType: st.AudioType,
				Playing:   st.Playing(),
				Status:    st.Status,
				SeenAt:    time.Now(),
			})
			v := s.q.View(0)
			if v.Playing {
				s.q.MarkPaused()
				s.clearStartWait()
				s.markUnstable("外部内容抢占")
			}
			return true
		default:
			// 未知来源但非 music/idle，按外部内容处理
			if st.Status == 0 {
				s.clearExternal()
				return false
			}
			s.setExternal(&ExternalState{
				Active:    true,
				Source:    st.Source,
				Label:     externalLabel(st.Source),
				AudioID:   st.AudioID,
				AudioType: st.AudioType,
				Playing:   st.Playing(),
				Status:    st.Status,
				SeenAt:    time.Now(),
			})
			v := s.q.View(0)
			if v.Playing {
				s.q.MarkPaused()
				s.clearStartWait()
				s.markUnstable("外部内容抢占")
			}
			return true
		}
	}

	// 二、原厂机对照分支（无 source 字段）
	if st.Status == 0 {
		s.clearExternal()
		return false
	}

	devTrack := st.TrackID()
	if devTrack != 0 {
		// 有明确 audio_id（有 CP 记账依据）→ 引擎里确实有内容
		s.devEmpty.Store(false)
		_, _, inQueue := s.q.FindByID(devTrack)
		if inQueue {
			// 在自有队列里：是自有的音乐
			s.lastOwnID.Store(devTrack)
			s.clearExternal()
			return false
		}
		if devTrack == s.lastOwnID.Load() {
			// 队列里已经没有这枚 id，但它**是我们自己认领过的** → 自有内容残留，
			// 不是别人抢占。成因：`/api/stop` 会 `q.Reset()` 清空权威队列，而原厂壳的
			// `player_play_operation stop` 只回 `code 0`、状态可以长期停在 2、
			// `play_song_detail` 整段残留（2026-12-08 bedroom 实测，位置冻结不动）。
			// 不认这一步就会出现「用户点了停止 → 面板显示未知内容在播」。
			// 代价：之后若有人用机身键把这残留一首恢复播放，我们仍显示空闲——
			// 按「宁可漏报也不谎报抢占」的既定口径，这是有意选择。
			s.clearExternal()
			return false
		}
		// 不在自有队列里、也不是我们播过的：能确定不是我们的，一律报“未知内容”
		s.setExternal(&ExternalState{
			Active:    true,
			Source:    "unknown",
			Label:     externalLabel("unknown"),
			AudioID:   st.AudioID,
			AudioType: st.AudioType,
			Playing:   st.Playing(),
			Status:    st.Status,
			SeenAt:    time.Now(),
		})
		s.devEmpty.Store(false)
		v := s.q.View(0)
		if v.Playing {
			s.q.MarkPaused()
			s.clearStartWait()
			s.markUnstable("外部内容抢占")
		}
		return true
	}

	// 无 audio_id（纯 TTS / 报时 / 闹钟 / 裸流）：原厂机不可区分，无证据时什么都不宣称
	return false
}
