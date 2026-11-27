from __future__ import annotations

import logging

import aiohttp
import voluptuous as vol
from homeassistant import config_entries
from homeassistant.core import HomeAssistant
from homeassistant.helpers import config_validation as cv
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .const import CONF_PASSWORD, DOMAIN

_LOGGER = logging.getLogger(__name__)

DEFAULT_URL = "http://192.168.1.10:8088"


class _AuthFailed(Exception):
    """密码错误（401）。"""


class _PasswordRequired(Exception):
    """服务端还没设置访问密码（403 password_required），需要先去 WebUI 设置。"""


def _headers(password: str) -> dict[str, str]:
    password = (password or "").strip()
    return {"Authorization": f"Bearer {password}"} if password else {}


async def _fetch_speakers(
    hass: HomeAssistant, url: str, password: str
) -> list[dict]:
    session = async_get_clientsession(hass)
    timeout = aiohttp.ClientTimeout(total=10)
    async with session.get(
        f"{url.rstrip('/')}/api/speakers", headers=_headers(password), timeout=timeout
    ) as resp:
        if resp.status == 401:
            raise _AuthFailed
        if resp.status == 403:
            # 没设置密码时服务端对所有接口回 403 password_required
            try:
                body = await resp.json()
            except ValueError:
                body = {}
            if body.get("password_required"):
                raise _PasswordRequired
            raise _AuthFailed
        resp.raise_for_status()
        data = await resp.json()
    if not data.get("ok"):
        raise ValueError(data.get("error", "unknown error"))
    return data.get("speakers") or []


class XiaoAiConfigFlow(config_entries.ConfigFlow, domain=DOMAIN):
    """Configure one xiaoai-mb daemon and pick any subset of its speakers."""

    VERSION = 1

    def __init__(self) -> None:
        self._url = DEFAULT_URL
        self._password = ""
        self._speakers: list[dict] = []
        # 重新配置（reconfigure）时记住原条目与已选音箱
        self._reconfig_entry: config_entries.ConfigEntry | None = None
        self._current_speakers: list[str] = []

    # ---------- 首次添加 ----------

    async def async_step_user(self, user_input=None):
        errors: dict[str, str] = {}

        if user_input is not None:
            url = user_input["url"].strip().rstrip("/")
            password = str(user_input.get(CONF_PASSWORD, "") or "")
            try:
                speakers = await _fetch_speakers(self.hass, url, password)
            except _PasswordRequired:
                errors["base"] = "password_required"
            except _AuthFailed:
                errors["base"] = "invalid_auth"
            except Exception:  # noqa: BLE001
                errors["base"] = "cannot_connect"
            else:
                if not speakers:
                    errors["base"] = "no_speakers"
                else:
                    self._url = url
                    self._password = password
                    self._speakers = speakers
                    return await self.async_step_speakers()

        return self.async_show_form(
            step_id="user",
            data_schema=vol.Schema(
                {
                    vol.Required("url", default=DEFAULT_URL): str,
                    vol.Optional(CONF_PASSWORD, default=""): str,
                }
            ),
            errors=errors,
        )

    # ---------- 重新配置（改地址 / 改密码，不需要删了重加） ----------

    async def async_step_reconfigure(self, user_input=None):
        entry = self.hass.config_entries.async_get_entry(self.context["entry_id"])
        if entry is None:
            return self.async_abort(reason="unknown")
        self._reconfig_entry = entry
        self._url = entry.data.get("url", DEFAULT_URL)
        self._password = entry.data.get(CONF_PASSWORD, "") or ""
        self._current_speakers = list(entry.data.get("speakers") or [])

        errors: dict[str, str] = {}
        if user_input is not None:
            url = user_input["url"].strip().rstrip("/")
            password = str(user_input.get(CONF_PASSWORD, "") or "")
            try:
                speakers = await _fetch_speakers(self.hass, url, password)
            except _PasswordRequired:
                errors["base"] = "password_required"
            except _AuthFailed:
                errors["base"] = "invalid_auth"
            except Exception:  # noqa: BLE001
                errors["base"] = "cannot_connect"
            else:
                if not speakers:
                    errors["base"] = "no_speakers"
                else:
                    self._url = url
                    self._password = password
                    self._speakers = speakers
                    return await self.async_step_speakers()

        return self.async_show_form(
            step_id="reconfigure",
            data_schema=vol.Schema(
                {
                    vol.Required("url", default=self._url): str,
                    vol.Optional(CONF_PASSWORD, default=self._password): str,
                }
            ),
            errors=errors,
        )

    # ---------- 选择音箱（新建与重新配置共用） ----------

    async def async_step_speakers(self, user_input=None):
        errors: dict[str, str] = {}
        options = {
            s["id"]: f"{s.get('name', s['id'])} ({s.get('control', '?')})"
            for s in self._speakers
        }
        # 重新配置时默认保持原来的勾选（已被删掉的音箱自动忽略）
        default = [sid for sid in self._current_speakers if sid in options] or list(
            options
        )

        if user_input is not None:
            chosen = list(user_input.get("speakers") or [])
            if not chosen:
                errors["base"] = "no_speakers"
            else:
                names = {s["id"]: s.get("name", s["id"]) for s in self._speakers}
                data = {
                    "url": self._url,
                    "speakers": chosen,
                    "speaker_names": {sid: names.get(sid, sid) for sid in chosen},
                    CONF_PASSWORD: self._password,
                }
                if self._reconfig_entry is not None:
                    return self.async_update_reload_and_abort(
                        self._reconfig_entry, data=data
                    )
                await self.async_set_unique_id(self._url)
                self._abort_if_unique_id_configured()
                return self.async_create_entry(
                    title=f"xiaoai-mb @ {self._url}",
                    data=data,
                )

        return self.async_show_form(
            step_id="speakers",
            data_schema=vol.Schema(
                {
                    vol.Required("speakers", default=default): cv.multi_select(
                        options
                    )
                }
            ),
            errors=errors,
            description_placeholders={"count": str(len(options))},
        )
