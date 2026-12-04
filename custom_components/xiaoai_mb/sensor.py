"""媒体信息实体：音乐时是「正在唱的那一行」，电视直播时是「当前频道」。

时间轴完全由 xiaoai-mb 算（它本来就有播放进度，探针每 status_poll 秒纠偏一次），
HA 这边不做任何时间推算、也不自己轮询——直接消费 coordinator 里的投影，
更新由 SSE 帧驱动（流断了才退回兜底轮询）。

**为什么叫「媒体信息」而不是「歌词」**：一台音箱同一时刻只归一个内容源，
音乐时给歌词、直播时给频道 + 节目，同一个实体才能让卡片/自动化只引用一次。

**历史记录**：歌词行是高频变化的长文本，写进 recorder 是纯噪声。集成侧能做的
只有 `_unrecorded_attributes = {MATCH_ALL}`（属性不入库）；state 本身仍会记录，
想要整个实体不进库需要在 configuration.yaml 的 recorder.exclude 里排除
（HA 没有给集成提供 per-entity 的「不记录 state」开关），README 有示例。
"""

from __future__ import annotations

import logging
from typing import Any

from homeassistant.components.sensor import SensorEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import MATCH_ALL
from homeassistant.core import HomeAssistant
from homeassistant.helpers import entity_registry as er
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.entity_platform import AddEntitiesCallback
from homeassistant.helpers.update_coordinator import CoordinatorEntity
from homeassistant.util import slugify

from .const import DOMAIN
from .coordinator import XiaoAiCoordinator

_LOGGER = logging.getLogger(__name__)

# 旧「歌词」实体的 unique_id 后缀 → 新「媒体信息」。
_OLD_UNIQUE_SUFFIX = "_lyric"
_UNIQUE_SUFFIX = "_media_info"


def _entity_id_for(speaker_name: str, speaker_id: str) -> str:
    """显式英文后缀：HA 按中文名自动 slug 会得到 *_mei_ti_xin_xi，容易和自动化对不上。"""
    base = slugify(f"{speaker_name or speaker_id} media_info") or speaker_id
    return f"sensor.{base}"


async def _async_migrate_lyric_entity(
    hass: HomeAssistant, entry: ConfigEntry, coordinator: XiaoAiCoordinator
) -> None:
    """把旧的「歌词」sensor 原地改名成「媒体信息」（唯一 id 与 entity_id 一起迁）。

    原地迁移（async_update_entity）不会留下孤儿实体，历史也保留；引用旧 entity_id
    的卡片/自动化需要用户自己改一次——这是改名的固有代价。
    """
    registry = er.async_get(hass)
    for speaker_id in coordinator.speakers:
        old_uid = f"{entry.entry_id}_{speaker_id}{_OLD_UNIQUE_SUFFIX}"
        entity_id = registry.async_get_entity_id("sensor", DOMAIN, old_uid)
        if not entity_id:
            continue
        name = coordinator.speaker_names.get(speaker_id, speaker_id)
        target = _entity_id_for(name, speaker_id)
        new_uid = f"{entry.entry_id}_{speaker_id}{_UNIQUE_SUFFIX}"
        updates: dict[str, Any] = {"new_unique_id": new_uid}
        existing = registry.async_get(target)
        if existing is None or existing.entity_id == entity_id:
            updates["new_entity_id"] = target
        try:
            registry.async_update_entity(entity_id, **updates)
        except ValueError as err:  # 目标 id 被占用/非法：至少把 unique_id 迁过来
            _LOGGER.warning("迁移媒体信息实体失败（%s → %s）：%s", entity_id, target, err)
        else:
            _LOGGER.info("媒体信息实体已迁移：%s → %s", entity_id, updates.get("new_entity_id", entity_id))


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: XiaoAiCoordinator = hass.data[DOMAIN][entry.entry_id]
    await _async_migrate_lyric_entity(hass, entry, coordinator)
    async_add_entities(
        [XiaoAiMediaInfoSensor(coordinator, entry, sid) for sid in coordinator.speakers]
    )


class XiaoAiMediaInfoSensor(CoordinatorEntity[XiaoAiCoordinator], SensorEntity):
    """一台音箱一个媒体信息实体：音乐=歌词行，直播=当前频道。"""

    _attr_has_entity_name = True
    _attr_name = "媒体信息"
    # 属性（next_line / program_* 等）变化频繁且没有长期价值，不写进历史。
    # 注意这**不**影响 state 本身：要连 state 一起排除，需要 recorder.exclude。
    _unrecorded_attributes = frozenset({MATCH_ALL})

    def __init__(
        self, coordinator: XiaoAiCoordinator, entry: ConfigEntry, speaker_id: str
    ) -> None:
        super().__init__(coordinator)
        self._entry = entry
        self._speaker_id = speaker_id
        self._speaker_name = coordinator.speaker_names.get(speaker_id, speaker_id)
        self._attr_unique_id = f"{entry.entry_id}_{speaker_id}{_UNIQUE_SUFFIX}"

    @property
    def suggested_object_id(self) -> str | None:
        # 新建实体也统一用英文后缀（HA 按中文名自动 slug 会得到 *_mei_ti_xin_xi）。
        # 这里自带设备名：suggested_object_id 不会再被设备名二次前缀。
        return f"{self._speaker_name} media_info"

    @property
    def device_info(self) -> DeviceInfo:
        return DeviceInfo(
            identifiers={(DOMAIN, f"{self._entry.entry_id}_{self._speaker_id}")}
        )

    @property
    def _data(self) -> dict[str, Any]:
        return (self.coordinator.data or {}).get(self._speaker_id) or {}

    @property
    def _live(self) -> dict[str, Any] | None:
        if (self._data.get("mode") or "music") != "live":
            return None
        return self._data.get("live") or None

    @property
    def _lyric(self) -> dict[str, Any]:
        return self._data.get("lyric") or {}

    @property
    def available(self) -> bool:
        # 统一走 coordinator.speaker_available（含 unreachable 判定）
        return self.coordinator.speaker_available(self._speaker_id)

    @property
    def icon(self) -> str:
        return "mdi:television-classic" if self._live else "mdi:card-text"

    @property
    def native_value(self) -> str | None:
        live = self._live
        if live is not None:
            # 直播：state 永远是当前频道名（节目名放属性，避免 state 随节目跳变）。
            return live.get("name") or None
        return self._lyric.get("line") or None

    @property
    def extra_state_attributes(self) -> dict[str, Any]:
        live = self._live
        if live is not None:
            prog = live.get("program") or {}
            now = prog.get("now") or {}
            nxt = prog.get("next") or {}
            return {
                "speaker_id": self._speaker_id,
                "mode": "live",
                "channel_key": live.get("key"),
                "channel": live.get("name"),
                "group": live.get("group"),
                "sub": live.get("sub"),
                "line": (live.get("line") or 0) + 1,
                "lines": live.get("lines"),
                "playing": bool(live.get("playing")),
                "fault": bool(live.get("fault")),
                "fault_reason": live.get("fault_reason") or None,
                "line_switches": live.get("line_switches") or 0,
                "probe_state": live.get("probe_state"),
                "program_title": now.get("title") or None,
                "program_next": nxt.get("title") or None,
                "program_start_ms": now.get("start_ms"),
                "program_stop_ms": now.get("stop_ms"),
            }

        snap = self._lyric
        total = snap.get("total") or 0
        # has_lyric 三态：
        #   True / False：后端已给过这首歌的歌词快照，total 判断有无歌词；
        #   None：还没拿到快照（没在播 / 轮询拉取失败 / SSE 未推过）。
        if snap.get("song_id"):
            has_lyric: bool | None = total > 0
        else:
            has_lyric = None
        return {
            "speaker_id": self._speaker_id,
            "mode": "music",
            "song_id": snap.get("song_id") or None,
            "has_lyric": has_lyric,
            "line_index": snap.get("index"),
            "line_count": total,
            "next_line": snap.get("next_line") or None,
            "position_ms": snap.get("position_ms"),
        }
