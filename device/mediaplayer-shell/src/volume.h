#ifndef MP_VOLUME_H
#define MP_VOLUME_H

/* 音量链：ubus 百分比 ↔ ALSA mysoftvol。
 * 设备上 mysoftvol 是 0..255；原厂的百分比映射走 ALSA mixer 的 step，
 * 所以这里直接让 amixer 做百分比设置（18% → 45，与原厂实测一致）。
 */

int volume_init(void);          /* 读当前 ALSA 值，换算成百分比 */
int volume_get_percent(void);
int volume_get_alsa(void);
int volume_set_percent(int pct); /* 0..100，日间按 volume_rate 映射 */
int volume_set_night_percent(int pct); /* 0..100，夜间按 night_volume_rate 映射 */
int volume_set_alsa(int raw);    /* 0..255，直接写设备 mixer（恢复用） */
int volume_set_alarm_percent(int pct);

/* 固件定制的百分比 ↔ mysoftvol 原始值换算（第二版，2026-11-22）。 */
int volume_percent_to_alsa(int pct, int night);
int volume_alsa_to_percent(int raw, int night);

#endif
