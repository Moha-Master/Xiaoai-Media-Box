from __future__ import annotations

import logging
import time
from datetime import UTC, datetime
from typing import Any
from urllib.parse import quote, unquote

import aiohttp
from homeassistant.components import media_source
from homeassistant.components.media_player import (
    BrowseMedia,
    MediaClass,
    MediaPlayerEnqueue,
    MediaPlayerEntity,
    MediaPlayerEntityFeature,
    MediaPlayerState,
    MediaType,
    RepeatMode,
    SearchMedia,
    SearchMediaQuery,
    async_process_play_media_url,
)
from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.entity_platform import AddEntitiesCallback
from homeassistant.helpers.update_coordinator import CoordinatorEntity

from .const import DOMAIN
from .coordinator import XiaoAiCoordinator

_LOGGER = logging.getLogger(__name__)

FEATURES = (
    MediaPlayerEntityFeature.PLAY
    | MediaPlayerEntityFeature.PAUSE
    | MediaPlayerEntityFeature.STOP
    | MediaPlayerEntityFeature.NEXT_TRACK
    | MediaPlayerEntityFeature.PREVIOUS_TRACK
    | MediaPlayerEntityFeature.BROWSE_MEDIA
    | MediaPlayerEntityFeature.SEARCH_MEDIA
    | MediaPlayerEntityFeature.PLAY_MEDIA
    | MediaPlayerEntityFeature.VOLUME_SET
    | MediaPlayerEntityFeature.VOLUME_MUTE
    | MediaPlayerEntityFeature.SHUFFLE_SET
    | MediaPlayerEntityFeature.REPEAT_SET
    | MediaPlayerEntityFeature.SEEK
    | MediaPlayerEntityFeature.MEDIA_ENQUEUE
)

LOOP_TO_REPEAT = {
    "none": RepeatMode.OFF,
    "list": RepeatMode.ALL,
    "single": RepeatMode.ONE,
}

# `source` 是「当前内容来源」的稳定枚举，给自动化做条件用（英文、不随文案改）。
# 细分的具体内容不要塞进 source：音乐用 media_title / media_content_id，
# 直播用 media_content_id（live:c:<key>）。
SOURCE_LABELS = {
    "music": "网易云音乐",
    "live": "电视直播",
    "app": "米家音乐",
    "dlna": "DLNA 投屏",
    "bt": "蓝牙音频",
    "url": "外部音频",
    "unknown": "未知内容",
    "idle": "空闲",
}

REPEAT_ARG = {
    RepeatMode.OFF: "off",
    RepeatMode.ALL: "all",
    RepeatMode.ONE: "one",
}


def _parse_media_id(media_id: str) -> dict[str, Any]:
    """Map a BrowseMedia / Assist media id to xiaoai-mb's POST /api/play body."""
    s = (media_id or "").strip()
    if s in ("daily", "music:daily"):
        return {"daily": True}
    if ":" in s:
        prefix, rest = s.split(":", 1)
        prefix = prefix.lower()
        if prefix in ("song", "track"):
            try:
                return {"song_ids": [int(rest)]}
            except ValueError:
                pass
        elif prefix in ("playlist", "toplist"):
            # 浏览树把名字编码在 id 里（"playlist:123|名字"），播放只认前面的 id。
            return {"playlist_id": rest.split("|", 1)[0]}
        elif prefix == "album":
            return {"album_id": rest.split("|", 1)[0]}
        elif prefix == "search":
            return {"query": rest}
    # 纯文本：Assist / 手动调用都当搜索
    return {"query": s}


def _id_title(media_id: str, fallback: str) -> str:
    """取浏览 id 里编码的显示名（"playlist:123|名字"），没有就用兜底。"""
    if "|" in media_id:
        name = unquote(media_id.split("|", 1)[1]).strip()
        if name:
            return name
    return fallback


def _dir(
    content_id: str,
    title: str,
    children: list[BrowseMedia] | None = None,
    *,
    can_play: bool = False,
    can_search: bool = False,
) -> BrowseMedia:
    return BrowseMedia(
        media_class=MediaClass.DIRECTORY,
        media_content_id=content_id,
        media_content_type="directory",
        title=title,
        can_play=can_play,
        can_expand=True,
        can_search=can_search,
        search_media_classes=(
            [MediaClass.TRACK, MediaClass.PLAYLIST] if can_search else None
        ),
        children=children,
    )


def _track_title(t: dict) -> str:
    title = t.get("name") or "未知曲目"
    if t.get("artists"):
        title = f"{title} - {t['artists']}"
    return title


def _track_browse(t: dict) -> BrowseMedia:
    return BrowseMedia(
        media_class=MediaClass.TRACK,
        media_content_id=f"song:{t.get('id')}",
        media_content_type=MediaType.TRACK,
        title=_track_title(t),
        can_play=True,
        can_expand=False,
        thumbnail=t.get("cover"),
    )


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: XiaoAiCoordinator = hass.data[DOMAIN][entry.entry_id]
    async_add_entities(
        [XiaoAiMusicPlayer(coordinator, entry, sid) for sid in coordinator.speakers]
    )


class XiaoAiMusicPlayer(CoordinatorEntity[XiaoAiCoordinator], MediaPlayerEntity):
    """One speaker driven by one xiaoai-mb session."""

    _attr_has_entity_name = True
    _attr_name = None
    _attr_supported_features = FEATURES

    def __init__(
        self, coordinator: XiaoAiCoordinator, entry: ConfigEntry, speaker_id: str
    ) -> None:
        super().__init__(coordinator)
        self._entry = entry
        self._speaker_id = speaker_id
        self._speaker_name = coordinator.speaker_names.get(speaker_id, speaker_id)
        self._attr_unique_id = f"{entry.entry_id}_{speaker_id}"

    # ---------- 基础状态 ----------

    @property
    def available(self) -> bool:
        # 可用性判断统一收在 coordinator.speaker_available，
        # 四个实体类型共用一条，避免出现"播放器不可用但歌词还在跳"
        return self.coordinator.speaker_available(self._speaker_id)

    @property
    def device_info(self) -> DeviceInfo:
        return DeviceInfo(
            identifiers={(DOMAIN, f"{self._entry.entry_id}_{self._speaker_id}")},
            name=self._speaker_name,
            manufacturer="Xiaomi",
            model="Xiaoai Media Box",
            configuration_url=self.coordinator.base_url,
        )

    @property
    def _data(self) -> dict:
        return (self.coordinator.data or {}).get(self._speaker_id) or {}

    @property
    def _queue(self) -> dict:
        return self._data.get("queue") or {}

    @property
    def _device(self) -> dict:
        return self._data.get("device") or {}

    @property
    def _current(self) -> dict | None:
        return self._queue.get("current")

    @property
    def _dlna(self) -> dict | None:
        """在播投屏（mode=dlna 时才有）；否则 None。"""
        if (self._data.get("mode") or "music") != "dlna":
            return None
        return self._data.get("dlna") or None

    @property
    def _live(self) -> dict | None:
        """在播直播（mode=live 时才有）；否则 None。"""
        if (self._data.get("mode") or "music") != "live":
            return None
        return self._data.get("live") or None

    @property
    def _external(self) -> dict | None:
        """在播外部内容（mode=external 或 dlna 时才有）；否则 None。"""
        if (self._data.get("mode") or "music") not in ("external", "dlna"):
            return None
        ext = self._data.get("external")
        if ext:
            return ext
        # 服务端投屏模式同时带 dlna 块；老版本/裁剪响应没有 external 时兜底。
        dlna = self._data.get("dlna")
        if not dlna:
            return None
        return {
            "active": True,
            "source": "dlna",
            "label": dlna.get("title") or "DLNA 投屏",
            "playing": bool(dlna.get("playing")),
            "status": 1 if dlna.get("playing") else 2,
        }

    @property
    def _live_media(self) -> dict:
        """服务端派生好的三行元数据（口径由服务端的 live.display 决定）。"""
        live = self._live or {}
        media = live.get("media") or {}
        return {
            "title": media.get("title") or live.get("name"),
            "artist": media.get("artist") or live.get("group"),
            "album": media.get("album") or live.get("sub"),
        }

    @property
    def _live_program_now(self) -> dict:
        return ((self._live or {}).get("program") or {}).get("now") or {}

    @property
    def supported_features(self) -> MediaPlayerEntityFeature:
        # 直播没有可拖动的时间轴：去掉 SEEK（进度条仍会显示节目进度，
        # 因为 HA 前端的「显示进度」和「允许拖动」是两件事）。
        if self._live is not None:
            return FEATURES & ~MediaPlayerEntityFeature.SEEK
        # 外部内容：没有我们维护的队列和进度条，只保留启停/音量控制。
        if self._external is not None:
            return (
                MediaPlayerEntityFeature.PLAY
                | MediaPlayerEntityFeature.PAUSE
                | MediaPlayerEntityFeature.STOP
                | MediaPlayerEntityFeature.VOLUME_SET
                | MediaPlayerEntityFeature.VOLUME_MUTE
                | MediaPlayerEntityFeature.VOLUME_STEP
            )
        return FEATURES

    @property
    def state(self) -> MediaPlayerState | None:
        # 设备不可达 → 未知。绝不能回落到「暂停」或「空闲」：那会把
        # 「问不到」谎报成「知道它没在放」，自动化会据此做错决定。
        if self._data.get("unreachable"):
            return None
        live = self._live
        if live is not None:
            return (
                MediaPlayerState.PLAYING
                if live.get("playing")
                else MediaPlayerState.PAUSED
            )
        external = self._external
        if external is not None:
            return (
                MediaPlayerState.PLAYING
                if external.get("playing")
                else MediaPlayerState.PAUSED
            )
        device = self._device
        queue = self._queue
        if device.get("playing") or queue.get("playing"):
            return MediaPlayerState.PLAYING
        if device.get("status") == 2:
            return MediaPlayerState.PAUSED
        if queue.get("current"):
            return MediaPlayerState.PAUSED
        return MediaPlayerState.IDLE

    @property
    def media_title(self) -> str | None:
        if self._live is not None:
            return self._live_media["title"]
        dlna = self._dlna
        if dlna is not None:
            return dlna.get("title") or "DLNA 投屏"
        if self._external is not None:
            return self._external.get("label") or "外部内容"
        cur = self._current
        return cur.get("name") if cur else None

    @property
    def media_artist(self) -> str | None:
        if self._live is not None:
            return self._live_media["artist"]
        if self._external is not None:
            src = self._external.get("source")
            if src and src != "unknown":
                return f"音箱外部播放 ({src})"
            return "音箱外部播放"
        cur = self._current
        return cur.get("artists") if cur else None

    @property
    def media_album_name(self) -> str | None:
        if self._live is not None:
            return self._live_media["album"]
        if self._external is not None:
            aid = self._external.get("audio_id")
            return f"ID: {aid}" if aid else None
        cur = self._current
        return cur.get("album") if cur else None

    @property
    def media_playlist(self) -> str | None:
        if self._live is not None:
            return (self._live or {}).get("group") or None
        return self._queue.get("source") or None

    @property
    def source(self) -> str | None:
        """当前内容来源（稳定枚举）：music / live / app / dlna / bt / url / unknown / idle。

        这是 HA 的「输入源」语义，但本集成没有可切换的输入，只读不提供
        source_list / select_source。自动化里用 `attribute: source` 判断
        「正在放什么类型的内容」；具体是哪首歌用 media_content_id。
        """
        if self._live is not None:
            return "live"
        ext = self._external
        if ext is not None:
            return ext.get("source") or "unknown"
        if self._current or self._queue.get("playing"):
            return "music"
        return "idle"

    @property
    def entity_picture(self) -> str | None:
        if self._live is not None:
            return (self._live or {}).get("logo") or None
        cur = self._current
        return cur.get("cover") if cur else None

    @property
    def media_duration(self) -> float | None:
        dlna = self._dlna
        if dlna is not None:
            ms = dlna.get("duration_ms") or 0
            return ms / 1000 if ms else None
        if self._live is not None or self._external is not None:
            now = self._live_program_now
            start, stop = now.get("start_ms"), now.get("stop_ms")
            if (
                isinstance(start, (int, float))
                and isinstance(stop, (int, float))
                and stop > start
            ):
                return (stop - start) / 1000
            return None
        cur = self._current
        if not cur:
            return None
        ms = cur.get("duration_ms") or self._queue.get("duration_ms") or 0
        return ms / 1000 if ms else None

    @property
    def media_position(self) -> float | None:
        dlna = self._dlna
        if dlna is not None:
            ms = dlna.get("position_ms")
            if not isinstance(ms, (int, float)):
                ms = self._device.get("position_ms")
            return ms / 1000 if isinstance(ms, (int, float)) else None
        if self._external is not None:
            return None
        if self._live is not None:
            now = self._live_program_now
            start, stop = now.get("start_ms"), now.get("stop_ms")
            if (
                not isinstance(start, (int, float))
                or not isinstance(stop, (int, float))
                or stop <= start
            ):
                return None
            anchor = self.coordinator.state_updated_at(self._speaker_id)
            ts_ms = anchor.timestamp() * 1000 if anchor is not None else time.time() * 1000
            return max(0.0, min((ts_ms - start) / 1000, (stop - start) / 1000))
        if not self._current:
            return None
        return (self._queue.get("position_ms") or 0) / 1000

    @property
    def media_position_updated_at(self):
        # 锚点 = 最近一次收到「带 position_ms 的 state 快照」的时刻。
        # 不能用 coordinator 通知时间：歌词帧（几秒一帧）也会通知，
        # 但它不带新位置，会把进度反复拉回旧值。
        return self.coordinator.state_updated_at(self._speaker_id)

    @property
    def volume_level(self) -> float | None:
        volume = self._data.get("volume")
        if not isinstance(volume, (int, float)):
            volume = self._device.get("volume")
        return volume / 100 if isinstance(volume, (int, float)) else None

    @property
    def is_volume_muted(self) -> bool:
        return bool(self._data.get("muted"))

    @property
    def media_content_id(self) -> str | None:
        if self._live is not None:
            key = (self._live or {}).get("key")
            return f"live:c:{key}" if key else None
        if self._external is not None:
            # 外部内容的 audio_id 是设备回报的原始 id（云端通道可能为空）。
            aid = self._external.get("audio_id")
            return f"external:{aid}" if aid else None
        cur = self._current
        return f"song:{cur.get('id')}" if cur else None

    @property
    def media_content_type(self) -> MediaType | None:
        if self._live is not None:
            return MediaType.CHANNEL
        return MediaType.MUSIC if self._current else None

    @property
    def extra_state_attributes(self) -> dict[str, Any]:
        cur = self._current or {}
        hot = self._data.get("hotmode") or {}
        err = self._data.get("play_error") or {}
        ext = self._external or {}
        dlna = self._dlna or {}
        mode = (
            "live" if self._live is not None
            else "dlna" if dlna
            else "external" if self._external is not None
            else "music"
        )
        attrs: dict[str, Any] = {
            "mode": mode,
            # source 由 MediaPlayerEntity.source 自动进属性（英文稳定枚举），
            # 这里补一个中文展示值给通知/卡片用，不参与自动化判断。
            # 未知的外部来源回退到服务端算好的 label（如「蓝牙音频」）。
            "source_label": SOURCE_LABELS.get(self.source or "") or ext.get("label"),
            "dlna_title": dlna.get("title"),
            "dlna_stream_id": dlna.get("stream_id"),
            "dlna_mode": dlna.get("mode"),
            "external_active": bool(self._external),
            "external_source": ext.get("source"),
            "external_label": ext.get("label"),
            "external_audio_id": ext.get("audio_id"),
            # 覆盖层（TTS/播报）进行中：服务端音乐逻辑冻结，队列/进度不变。
            # 自动化可用它判断「现在是不是正在播报」。
            "overlay": bool(self._data.get("overlay")),
            "speaker_id": self._speaker_id,
            "speaker_name": self._speaker_name,
            "daemon_url": self.coordinator.base_url,
            "queue_source": self._queue.get("source"),
            "device_status": self._device.get("status"),
            "device_poll_sec": self._device.get("poll_sec"),
            "volume": self._data.get("volume"),
            "queue_index": self._queue.get("index"),
            "queue_total": self._queue.get("total"),
            "repeat_mode": self._queue.get("repeat") or self._queue.get("loop"),
            "shuffle": self.shuffle,
            "liked": bool(self._queue.get("liked")),
            # 心动续杯：on / 累计续杯次数 / 停止原因（give-up 后 UI 能说清“为什么没了”）
            "hotmode_on": bool(hot.get("on")),
            "hotmode_extended": hot.get("extended") or 0,
            "hotmode_stop_reason": hot.get("stop_reason") or None,
            # 起播失败：下发后设备始终没真的播这首歌（版权/VIP 取不到直链、
            # 设备卡死等）。与 unreachable 不同——设备是可达的，只是没出声，
            # 所以实体保持可用，方便自动化告警 + 人工点重试。
            "play_error": bool(err),
            "play_error_song": err.get("song_id") or None,
            "play_error_label": err.get("label") or None,
            "play_error_reason": err.get("reason") or None,
            "play_error_at": (
                datetime.fromtimestamp(err["at"], tz=UTC).isoformat()
                if err.get("at")
                else None
            ),
            # 当前曲试听区间（原曲时间轴毫秒；null = 全曲可播）。
            # media_position / media_duration 同样用原曲轴，与服务端一致。
            "trial_start_ms": cur.get("trial_start_ms") or None,
            "trial_end_ms": cur.get("trial_end_ms") or None,
            # poll（回读节奏档位）只在 daemon 的 /api/state 与 WebUI 看，
            # 放进实体属性会带来无意义的 state_changed 写入
            "event_stream": "connected" if self.coordinator.stream_ok else "polling",
        }
        live = self._live
        if live is not None:
            # 直播元数据：媒体卡片只看 media_* 与封面，这里额外把频道/节目细节
            # 暴露给自动化（换台、故障、线路、节目切换都能直接触发）。
            now = self._live_program_now
            nxt = (live.get("program") or {}).get("next") or {}
            attrs.update(
                {
                    "live_channel": live.get("name"),
                    "live_channel_key": live.get("key"),
                    "live_group": live.get("group"),
                    "live_sub": live.get("sub"),
                    "live_line": (live.get("line") or 0) + 1,
                    "live_lines": live.get("lines"),
                    "live_group_index": live.get("group_index"),
                    "live_group_total": live.get("group_total"),
                    "live_playing": bool(live.get("playing")),
                    "live_program_title": now.get("title") or None,
                    "live_program_next": nxt.get("title") or None,
                    "live_program_start_ms": now.get("start_ms"),
                    "live_program_stop_ms": now.get("stop_ms"),
                    "live_fault": bool(live.get("fault")),
                    "live_fault_reason": live.get("fault_reason") or None,
                    "live_line_switches": live.get("line_switches") or 0,
                    "live_state": live.get("state") or None,
                }
            )
        return attrs

    @property
    def shuffle(self) -> bool | None:
        queue = self._queue
        if "shuffle" in queue:
            return bool(queue.get("shuffle"))
        # 兼容老版本 daemon：只有 loop=shuffle 这一个容器
        return queue.get("loop") == "shuffle"

    @property
    def repeat(self) -> RepeatMode:
        queue = self._queue
        # 新 daemon 的 "repeat" 与随机正交；老版本只有 "loop"（shuffle 会盖住循环语义）
        mode = (queue.get("repeat") or queue.get("loop") or "list").lower()
        return LOOP_TO_REPEAT.get(mode, RepeatMode.ALL)

    # ---------- HTTP helpers ----------

    async def _get(self, path: str, params: dict | None = None) -> dict:
        timeout = aiohttp.ClientTimeout(total=20)
        async with self.coordinator.session.get(
            f"{self.coordinator.base_url}{path}",
            params=params,
            headers=self.coordinator.auth_headers,
            timeout=timeout,
        ) as resp:
            if resp.status != 200:
                text = await resp.text()
                raise HomeAssistantError(f"xiaoai-mb {path} HTTP {resp.status}: {text[:200]}")
            return await resp.json()

    async def _post(self, path: str, body: dict | None = None) -> dict:
        sep = "&" if "?" in path else "?"
        url = (
            f"{self.coordinator.base_url}{path}{sep}"
            f"speaker={quote(self._speaker_id, safe='')}"
        )
        timeout = aiohttp.ClientTimeout(total=25)
        async with self.coordinator.session.post(
            url,
            json=body or {},
            headers=self.coordinator.auth_headers,
            timeout=timeout,
        ) as resp:
            if resp.status >= 400:
                text = await resp.text()
                raise HomeAssistantError(f"xiaoai-mb {path} HTTP {resp.status}: {text[:200]}")
            return await resp.json()

    # ---------- 传输控制 ----------

    async def async_media_play(self) -> None:
        await self._post("/api/resume")
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_media_pause(self) -> None:
        await self._post("/api/pause")
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_media_stop(self) -> None:
        await self._post("/api/stop")
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_media_next_track(self) -> None:
        await self._post("/api/next")
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_media_previous_track(self) -> None:
        await self._post("/api/prev")
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_set_volume_level(self, volume: float) -> None:
        # 拖动期间会连续调用；服务端按时间窗口合并，只在最后落地下发。
        # 不要在这里逐次 async_refresh_fresh：fresh=1 会阻塞等设备真值，
        # 既把一次拖动放大成 N 次强拉，也会让滑块被旧状态来回拉扯。
        value = max(0, min(100, round(volume * 100)))
        await self._post("/api/volume", {"value": value})

    async def async_mute_volume(self, mute: bool) -> None:
        await self._post("/api/mute", {"value": mute})
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_media_seek(self, position: float) -> None:
        if self._live is not None:
            raise HomeAssistantError("电视直播没有可拖动的时间轴（进度只是节目剩余时间）")
        # 服务端自己会做下发/回读确认（轮询）或登记待核验（推送），
        # HA 这边不再追加一次 fresh 强拉，状态由 SSE 回流。
        await self._post("/api/seek", {"position_ms": max(0, round(position * 1000))})

    async def async_set_shuffle(self, shuffle: bool) -> None:
        await self._post("/api/mode", {"shuffle": shuffle})
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_set_repeat(self, repeat: RepeatMode) -> None:
        mode = REPEAT_ARG.get(repeat)
        if mode is None:
            raise HomeAssistantError(f"不支持的播放模式: {repeat}")
        await self._post("/api/mode", {"repeat": mode})
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def _play_tts_overlay(self, media_id: str) -> None:
        """把 TTS 媒体源解析成绝对地址，走设备覆盖层播报（/api/tts）。

        - `media_source.async_resolve_media` 把 `media-source://tts/…` 解析成
          播放地址（通常是相对路径 `/api/tts_proxy/…`）；
        - `async_process_play_media_url` 给指向 HA 的相对地址补上对外地址与
          访问签名，音箱在局域网里就能直接拉流；
        - 服务端只下发覆盖层，音乐队列不受影响（播完自动恢复原曲）。
        """
        try:
            resolved = await media_source.async_resolve_media(
                self.hass, media_id, self.entity_id
            )
        except media_source.Unresolvable as err:
            raise HomeAssistantError(f"无法解析 TTS 媒体源 {media_id}: {err}") from err
        url = async_process_play_media_url(self.hass, resolved.url)
        await self._post("/api/tts", {"url": url})
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    async def async_play_media(
        self, media_type: MediaType | str, media_id: str, **kwargs: Any
    ) -> None:
        # TTS / 播报（tts.speak 等）：media-source:// id → 解析成音箱可直接
        # 拉取的音频地址，走设备覆盖层（/api/tts），**不动音乐队列**——设备
        # 播完自动回原曲原位置。普通媒体路径（歌单/搜索/直播/心动）不变。
        if media_id and media_source.is_media_source_id(media_id):
            await self._play_tts_overlay(media_id)
            return
        if kwargs.get("announce"):
            raise HomeAssistantError(
                "播报（announce）需要 media-source id（media-source://…），"
                "普通媒体请去掉 announce"
            )
        if media_id.startswith("live:"):
            key = media_id[len("live:c:") :] if media_id.startswith("live:c:") else media_id[len("live:") :]
            key = key.split("|", 1)[0].strip()
            if not key:
                raise HomeAssistantError(f"无效的频道 id: {media_id}")
            # 直播没有"加入队列"的语义：起播就是接管设备。
            await self._post("/api/live/play", {"key": key, "line": 0})
        elif media_id.startswith("hotmode:"):
            seed = media_id.split(":", 1)[1].strip() or "current"
            if seed not in ("current", "liked"):
                raise HomeAssistantError(f"无效的心动种子: {seed}")
            await self._post("/api/hotmode", {"seed": seed})
        elif media_id.startswith("jump:"):
            try:
                index = int(media_id.split(":", 1)[1])
            except ValueError as err:
                raise HomeAssistantError(f"无效的队列下标: {media_id}") from err
            await self._post("/api/jump", {"index": index})
        else:
            body = _parse_media_id(media_id)
            enqueue = kwargs.get("enqueue")
            if enqueue in (MediaPlayerEnqueue.NEXT, MediaPlayerEnqueue.ADD):
                body["next"] = enqueue == MediaPlayerEnqueue.NEXT
                await self._post("/api/enqueue", body)
            else:
                await self._post("/api/play", body)
        await self.coordinator.async_refresh_fresh(self._speaker_id)

    # ---------- 浏览 / 搜索 ----------

    async def async_browse_media(
        self,
        media_content_type: MediaType | str | None = None,
        media_content_id: str | None = None,
    ) -> BrowseMedia:
        """两层目录：网易云音乐 / 电视直播。

        id 约定（旧 id 仍兼容，见下面的 legacy 映射）：
          music / live                       根下的两个文件夹
          music:search|queue|daily           搜索 / 当前队列 / 每日推荐
          music:toplists|newalbums|hotmode|playlists
          toplist:<id>|<名字>                榜单（可展开、可整单播放）
          album:<id>|<名字>                  专辑（可展开、可整张播放）
          playlist:<id>|<名字>               歌单（可展开、可整单播放）
          hotmode:liked|current              心动模式入口（点一下即播）
          live:g:<分组名>                    直播分类
          live:c:<频道 key>                  直播频道（点一下即播）
        """
        mid = (media_content_id or "root").strip() or "root"
        # 兼容升级前的 id：卡片/自动化里可能还写着 daily/search/queue/playlists。
        mid = {
            "search": "music:search",
            "queue": "music:queue",
            "daily": "music:daily",
            "playlists": "music:playlists",
        }.get(mid, mid)

        if mid == "root":
            return _dir(
                "root",
                self._speaker_name,
                [_dir("music", "网易云音乐"), _dir("live", "电视直播")],
            )

        if mid == "music":
            return _dir(
                "music",
                "网易云音乐",
                [
                    _dir("music:search", "搜索", can_search=True),
                    _dir("music:queue", "当前队列"),
                    _dir("music:daily", "每日推荐", can_play=True),
                    _dir("music:toplists", "排行榜"),
                    _dir("music:newalbums", "新碟上架"),
                    _dir("music:hotmode", "心动模式"),
                    _dir("music:playlists", "我的歌单"),
                ],
            )

        if mid == "music:search":
            # 搜索框由前端在进入这个节点后渲染；结果由 async_search_media 给。
            return _dir("music:search", "搜索", [], can_search=True)

        if mid == "music:queue":
            data = await self._get(
                "/api/queue", params={"speaker": self._speaker_id}
            )
            q = data.get("queue") or {}
            tracks = q.get("tracks") or []
            index = q.get("index", -1)
            children = []
            for i, t in enumerate(tracks):
                title = _track_title(t)
                if i == index:
                    title = "▶ " + title
                children.append(
                    BrowseMedia(
                        media_class=MediaClass.TRACK,
                        media_content_id=f"jump:{i}",
                        media_content_type=MediaType.TRACK,
                        title=title,
                        can_play=True,
                        can_expand=False,
                        thumbnail=t.get("cover"),
                    )
                )
            return _dir("music:queue", "当前队列", children)

        if mid == "music:daily":
            data = await self._get("/api/daily")
            tracks = data.get("tracks", [])
            return _dir(
                "music:daily",
                "每日推荐",
                [_track_browse(t) for t in tracks],
                can_play=True,
            )

        if mid == "music:toplists":
            data = await self._get("/api/toplist")
            children = [
                BrowseMedia(
                    media_class=MediaClass.PLAYLIST,
                    media_content_id=(
                        f"toplist:{t.get('id')}|"
                        f"{quote(str(t.get('name') or t.get('id')), safe='')}"
                    ),
                    media_content_type=MediaType.PLAYLIST,
                    title=t.get("name") or str(t.get("id")),
                    can_play=True,
                    can_expand=True,
                    thumbnail=t.get("cover"),
                )
                for t in data.get("toplist", [])
            ]
            return _dir("music:toplists", "排行榜", children)

        if mid == "music:newalbums":
            data = await self._get("/api/newalbums")
            children = []
            for a in data.get("albums", []):
                title = a.get("name") or str(a.get("id"))
                if a.get("artist"):
                    title = f"{title} · {a['artist']}"
                children.append(
                    BrowseMedia(
                        media_class=MediaClass.ALBUM,
                        media_content_id=(
                            f"album:{a.get('id')}|"
                            f"{quote(str(a.get('name') or a.get('id')), safe='')}"
                        ),
                        media_content_type=MediaType.ALBUM,
                        title=title,
                        can_play=True,
                        can_expand=True,
                        thumbnail=a.get("pic_url"),
                    )
                )
            return _dir("music:newalbums", "新碟上架", children)

        if mid == "music:hotmode":
            return _dir(
                "music:hotmode",
                "心动模式",
                [
                    BrowseMedia(
                        media_class=MediaClass.PLAYLIST,
                        media_content_id="hotmode:liked",
                        media_content_type=MediaType.PLAYLIST,
                        title="从红心歌单出发",
                        can_play=True,
                        can_expand=False,
                    ),
                    BrowseMedia(
                        media_class=MediaClass.PLAYLIST,
                        media_content_id="hotmode:current",
                        media_content_type=MediaType.PLAYLIST,
                        title="从当前歌曲出发",
                        can_play=True,
                        can_expand=False,
                    ),
                ],
            )

        if mid == "music:playlists":
            data = await self._get("/api/user/playlists")
            children = [
                BrowseMedia(
                    media_class=MediaClass.PLAYLIST,
                    media_content_id=(
                        f"playlist:{p.get('id')}|"
                        f"{quote(str(p.get('name') or p.get('id')), safe='')}"
                    ),
                    media_content_type=MediaType.PLAYLIST,
                    title=p.get("name") or str(p.get("id")),
                    can_play=True,
                    can_expand=True,
                    thumbnail=p.get("cover"),
                )
                for p in data.get("playlists", [])
            ]
            return _dir("music:playlists", "我的歌单", children)

        if mid.startswith(("playlist:", "toplist:")):
            kind, rest = mid.split(":", 1)
            item_id = rest.split("|", 1)[0]
            fallback = f"{'榜单' if kind == 'toplist' else '歌单'} {item_id}"
            data = await self._get(f"/api/playlist/{quote(item_id, safe='')}")
            return BrowseMedia(
                media_class=MediaClass.PLAYLIST,
                media_content_id=mid,
                media_content_type=MediaType.PLAYLIST,
                title=_id_title(mid, fallback),
                can_play=True,
                can_expand=True,
                children=[_track_browse(t) for t in data.get("tracks", [])],
            )

        if mid.startswith("album:"):
            item_id = mid.split(":", 1)[1].split("|", 1)[0]
            data = await self._get(f"/api/album/{quote(item_id, safe='')}")
            return BrowseMedia(
                media_class=MediaClass.ALBUM,
                media_content_id=mid,
                media_content_type=MediaType.ALBUM,
                title=_id_title(mid, f"专辑 {item_id}"),
                can_play=True,
                can_expand=True,
                children=[_track_browse(t) for t in data.get("tracks", [])],
            )

        if mid == "live":
            data = await self._get(
                "/api/live/channels", params={"speaker": self._speaker_id}
            )
            children = [
                _dir(
                    f"live:g:{quote(str(g.get('name') or ''), safe='')}",
                    str(g.get("name") or "未分组"),
                )
                for g in data.get("groups") or []
            ]
            return _dir("live", "电视直播", children)

        if mid.startswith("live:g:"):
            group_name = unquote(mid[len("live:g:") :])
            data = await self._get(
                "/api/live/channels", params={"speaker": self._speaker_id}
            )
            for g in data.get("groups") or []:
                if str(g.get("name") or "") != group_name:
                    continue
                live = self._live or {}
                children = []
                for c in g.get("channels") or []:
                    title = str(c.get("name") or "")
                    if live and live.get("key") == c.get("key"):
                        title = "▶ " + title
                    now = ((c.get("program") or {}).get("now") or {}).get("title")
                    if now:
                        title = f"{title} · {now}"
                    children.append(
                        BrowseMedia(
                            media_class=MediaClass.CHANNEL,
                            media_content_id=f"live:c:{c.get('key')}",
                            media_content_type=MediaType.CHANNEL,
                            title=title,
                            can_play=True,
                            can_expand=False,
                            thumbnail=c.get("logo"),
                        )
                    )
                return _dir(mid, group_name, children)
            return _dir(mid, group_name, [])

        return _dir(mid, "未知项")

    async def async_search_media(self, query: SearchMediaQuery) -> SearchMedia:
        data = await self._get(
            "/api/search", params={"q": query.search_query, "limit": 30}
        )
        return SearchMedia(result=[_track_browse(t) for t in data.get("tracks", [])])
