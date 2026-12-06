/* 音量链：操作 ALSA mixer 'mysoftvol'。
 *
 * 固件历史（见 xiaoai-lx05/docs/FEATURE-MAP.md §5.1 与 MEDIA-ARCH.md §8.4.9）：
 *   - 原厂表是线性幅度 0,1,25,35…255（低端吵、90% 以上全饱和）；
 *   - 2026-11-21 第一版上限压到 85（偏小）；
 *   - 2026-11-22 第二版（现行固化值）整体 ×2.06（≈+6.3dB），写入 rootfs2 的
 *     `/usr/share/mico/player.cfg`：
 *       - volume_rate（日间）：31 项，上限 175（≈原厂 50% 刻度）
 *       - night_volume_rate（夜间）：31 项，上限 91（日/夜比例 0.52，再减半）
 *       - volume_step = 3
 *
 * 换算规则：档位 = round(pct / 3)，档位上限 30（90%~100% 饱和在最后一档）。
 */
#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "volume.h"

#define MIXER "mysoftvol"
#define CARD "0"

static int g_percent = 24;

/* 31 档日间音量表（上限 175） */
static const unsigned char vol_day[31] = {
    0, 4, 16, 25, 31, 37, 45, 51, 58, 66,
    72, 78, 86, 93, 99, 107, 113, 119, 128, 134,
    140, 144, 148, 150, 154, 159, 161, 165, 169, 171,
    175
};

/* 31 档夜间音量表（上限 91，日间 × 0.52） */
static const unsigned char vol_night[31] = {
    0, 2, 8, 12, 16, 19, 23, 27, 29, 33,
    37, 39, 43, 47, 49, 54, 58, 60, 64, 68,
    70, 72, 74, 76, 78, 80, 82, 84, 86, 89,
    91
};

/* 百分比 → 档位：round(pct / 3)，上限 30 */
static int pct_to_slot(int pct) {
    if (pct <= 0) return 0;
    if (pct >= 90) return 30;
    int slot = (pct + 1) / 3; /* 四舍五入：(pct + step/2)/step，step=3 */
    if (slot > 30) slot = 30;
    return slot;
}

static int read_mixer_value(const char *name) {
    char cmd[128];
    snprintf(cmd, sizeof(cmd),
             "amixer -c %s cget name=%s 2>/dev/null | sed -n 's/^ *: values=//p'", CARD, name);
    FILE *p = popen(cmd, "r");
    if (!p) return -1;
    char buf[64] = "";
    if (!fgets(buf, sizeof(buf), p)) {
        pclose(p);
        return -1;
    }
    pclose(p);
    return atoi(buf);
}

static void set_mixer_raw(const char *name, int raw) {
    if (raw < 0) raw = 0;
    if (raw > 255) raw = 255;
    char cmd[256];
    if (!strcmp(name, MIXER)) {
        /* 原厂契约（MEDIA-ARCH.md §8.4.9）：notifyvol 同步跟随 mysoftvol，
         * 确保提示音/TTS 的音量随当前媒体音量同值联动变化 */
        snprintf(cmd, sizeof(cmd),
                 "amixer -c %s cset name=mysoftvol %d >/dev/null 2>&1; "
                 "amixer -c %s cset name=notifyvol %d >/dev/null 2>&1",
                 CARD, raw, CARD, raw);
    } else {
        snprintf(cmd, sizeof(cmd),
                 "amixer -c %s cset name=%s %d >/dev/null 2>&1", CARD, name, raw);
    }
    system(cmd);
}

int volume_percent_to_alsa(int pct, int night) {
    int slot = pct_to_slot(pct);
    const unsigned char *tbl = night ? vol_night : vol_day;
    return tbl[slot];
}

int volume_alsa_to_percent(int raw, int night) {
    if (raw <= 0) return 0;
    const unsigned char *tbl = night ? vol_night : vol_day;
    if (raw >= tbl[30]) return 100;
    /* 找满足 tbl[slot] <= raw 的最大档位 */
    int slot = 0;
    for (int i = 1; i <= 30; i++) {
        if (tbl[i] > raw) break;
        slot = i;
    }
    return slot * 3;
}

int volume_init(void) {
    int alsa = read_mixer_value(MIXER);
    if (alsa < 0) {
        g_percent = 24;
        return -1;
    }
    g_percent = volume_alsa_to_percent(alsa, 0);
    return 0;
}

int volume_get_percent(void) {
    return g_percent;
}

int volume_get_alsa(void) {
    return read_mixer_value(MIXER);
}

int volume_set_percent(int pct) {
    if (pct < 0) pct = 0;
    if (pct > 100) pct = 100;
    g_percent = pct;
    set_mixer_raw(MIXER, volume_percent_to_alsa(pct, 0));
    return 0;
}

int volume_set_night_percent(int pct) {
    if (pct < 0) pct = 0;
    if (pct > 100) pct = 100;
    g_percent = pct;
    set_mixer_raw(MIXER, volume_percent_to_alsa(pct, 1));
    return 0;
}

int volume_set_alsa(int raw) {
    if (raw < 0) raw = 0;
    if (raw > 255) raw = 255;
    set_mixer_raw(MIXER, raw);
    g_percent = volume_alsa_to_percent(raw, 0);
    return 0;
}

int volume_set_alarm_percent(int pct) {
    if (pct < 0) pct = 0;
    if (pct > 100) pct = 100;
    set_mixer_raw(MIXER, volume_percent_to_alsa(pct, 0));
    return 0;
}
