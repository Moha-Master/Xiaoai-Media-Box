/* 引擎封装：消费厂商 wrapper `miplayer_create`（libxiaomimediaplayerlite.so）。
 *
 * 为什么不直接用裸 libVLC：
 *   这个 .so 是静态 VLC 2.2，厂商在库内部把「直播/网络流」需要的全部参数封装进了
 *   `miplayer_create` 返回的 424B 句柄（+0x00..0x48 是函数表）：
 *     - 实例参数 39 条：--network-caching=500 / --avcodec-threads=0 / --demux avformat,any
 *       / --no-stop-download-when-pause / --clock-jitter=60000 / --avcodec-skiploopfilter …
 *     - media 参数：:avio-options={…tls_verify=1,ca_file=…} + :avformat-options={quick_start=1}
 *       + :http-user-agent=stagefright/1.2 (Linux;Android 6.0)
 *   裸路径实测（2026-12-06）：同一 relay 流 FFmpeg 探针 5MB + 段缓存 + TLS 重连风暴，
 *   RSS 冲 10MB 被 SIGKILL(137)；wrapper 下同流 RSS 峰值 11MB 后回落并稳定 7.9MB，
 *   position 每秒 +1s 正常播放。
 *
 * 句柄槽位（动态探针 + 日志实证，偏移为 handle 内字节偏移）：
 *   +0x00 set_event_cb(void *)      +0x04 set_data_source(url, tracks, n)
 *   +0x08 prepare_async()           +0x0c reset()
 *   +0x10 start()                   +0x14 stop()
 *   +0x18 pause()                   +0x1c pre_pause()
 *   +0x20 seek(ms)                  +0x28 get_position(int *)
 *   +0x2c get_duration(int *)       +0x30 set_loop(int)
 *   +0x34 set_quiet(int)            +0x38/+0x3c aout 选择
 *   +0x40/+0x44/+0x48 fadein 参数
 *
 * 引擎态在 handle+0xfc（实证）：
 *   1 重连/未知  3 播放  4 暂停  5 打开中  6 结束(或已停)  8 已就绪(prepared)
 *
 * 时序（实证，缺一步不出声）：set_data_source → prepare_async → 等 core==8 → start。
 * 立即 start 会被吞掉，所以这里用 pending_start 在状态查询时补发。
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>
#include <time.h>

#include "engine.h"

#define MP_SO "/usr/lib/libxiaomimediaplayerlite.so"

/* wrapper 内部引擎态（handle+0xfc） */
enum {
    WC_UNKNOWN = 1,
    WC_PLAYING = 3,
    WC_PAUSED = 4,
    WC_OPENING = 5,
    WC_ENDED = 6,
    WC_PREPARED = 8,
};

/* wrapper 句柄槽位（字节偏移） */
enum {
    SLOT_SET_CB = 0x00,
    SLOT_SET_SRC = 0x04,
    SLOT_PREPARE = 0x08,
    SLOT_RESET = 0x0c,
    SLOT_START = 0x10,
    SLOT_STOP = 0x14,
    SLOT_PAUSE = 0x18,
    SLOT_PRE_PAUSE = 0x1c,
    SLOT_SEEK = 0x20,
    SLOT_GET_POS = 0x28,
    SLOT_GET_DUR = 0x2c,
    SLOT_SET_LOOP = 0x30,
};

static struct {
    void *lib;
    int *h;

    int *(*create)(void);
    void (*destroy)(int *);

    int (*set_cb)(int *, void *);
    int (*set_src)(int *, const char *, void *, int);
    int (*prepare)(int *);
    int (*reset)(int *);
    int (*start)(int *);
    int (*stop)(int *);
    int (*pause)(int *);
    int (*seek)(int *, int);
    int (*get_pos)(int *, int *);
    int (*get_dur)(int *, int *);
    int (*set_loop)(int *, int);

    /* prepare 是异步的：等 wrapper 把 core 推到 8（或 4）再 start，否则被吞 */
    int pending_start;
    long pending_deadline;
    /* 我们自己发起 stop 时置位，避免把「用户停」当成「自然播完」 */
    int user_stop;
    /* 已经成功发过 start：即便没观察到 3 也可以把 6 当播完（短音效/TTS） */
    int started;
    /* 显式停止态：wrapper 的 stop 只是暂停（core=4），reset 后是 core=5，
     * 没有独立的「已停止」值，必须自己记，否则状态会上报 3（过渡） */
    int stopped;
    int prev_core;
} E;

static long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

static int core_state(void) {
    return E.h ? E.h[0xfc / 4] : 0;
}

/* 补发延迟 start：prepare 完成后（core 8=就绪 / 4=暂停态也可 start） */
static void pump(void) {
    if (!E.h || !E.pending_start) return;
    int c = core_state();
    if (c == WC_PREPARED || c == WC_PAUSED) {
        E.start(E.h);
        E.pending_start = 0;
        E.started = 1;
    } else if (c == WC_ENDED) {
        /* 极短音频（<200ms 的提示音）可能在第一次轮询前就播完了：
         * 认定「已 start 且已结束」，否则 TTS 覆盖层永远退不出去 */
        E.pending_start = 0;
        E.started = 1;
    } else if (now_ms() > E.pending_deadline) {
        E.pending_start = 0; /* 打开超时：交给上层看到 stopped/error */
    }
}

int engine_init(void) {
    E.lib = dlopen(MP_SO, RTLD_NOW | RTLD_GLOBAL);
    if (!E.lib) {
        fprintf(stderr, "engine: dlopen %s failed: %s\n", MP_SO, dlerror());
        return -1;
    }
    E.create = (int *(*)(void))dlsym(E.lib, "miplayer_create");
    E.destroy = (void (*)(int *))dlsym(E.lib, "miplayer_destroy");
    if (!E.create || !E.destroy) {
        fprintf(stderr, "engine: %s missing miplayer_create/destroy\n", MP_SO);
        dlclose(E.lib);
        E.lib = NULL;
        return -1;
    }
    E.h = E.create();
    if (!E.h) {
        fprintf(stderr, "engine: miplayer_create failed\n");
        dlclose(E.lib);
        E.lib = NULL;
        return -1;
    }

    E.set_cb = (int (*)(int *, void *))(long)E.h[SLOT_SET_CB / 4];
    E.set_src = (int (*)(int *, const char *, void *, int))(long)E.h[SLOT_SET_SRC / 4];
    E.prepare = (int (*)(int *))(long)E.h[SLOT_PREPARE / 4];
    E.reset = (int (*)(int *))(long)E.h[SLOT_RESET / 4];
    E.start = (int (*)(int *))(long)E.h[SLOT_START / 4];
    E.stop = (int (*)(int *))(long)E.h[SLOT_STOP / 4];
    E.pause = (int (*)(int *))(long)E.h[SLOT_PAUSE / 4];
    E.seek = (int (*)(int *, int))(long)E.h[SLOT_SEEK / 4];
    E.get_pos = (int (*)(int *, int *))(long)E.h[SLOT_GET_POS / 4];
    E.get_dur = (int (*)(int *, int *))(long)E.h[SLOT_GET_DUR / 4];
    E.set_loop = (int (*)(int *, int))(long)E.h[SLOT_SET_LOOP / 4];

    if (!E.set_src || !E.prepare || !E.start || !E.stop || !E.pause ||
        !E.seek || !E.get_pos || !E.get_dur) {
        fprintf(stderr, "engine: wrapper slot table incomplete\n");
        E.destroy(E.h);
        E.h = NULL;
        dlclose(E.lib);
        E.lib = NULL;
        return -1;
    }

    E.pending_start = 0;
    E.user_stop = 1;
    E.started = 0;
    E.stopped = 1;
    E.prev_core = core_state();
    fprintf(stderr, "engine: ready (wrapper handle=%p core=%d)\n", (void *)E.h, E.prev_core);
    return 0;
}

void engine_shutdown(void) {
    if (E.h) {
        E.pending_start = 0;
        if (E.stop) E.stop(E.h);
        if (E.reset) E.reset(E.h);
        E.destroy(E.h);
        E.h = NULL;
    }
    if (E.lib) {
        dlclose(E.lib);
        E.lib = NULL;
    }
}

int engine_play_url(const char *url) {
    if (!E.h || !url || !*url) return -1;

    E.pending_start = 0;
    E.user_stop = 0;
    E.started = 0;
    E.stopped = 0;

    /* set_data_source 内部会 stop+release 旧 media/player（切曲不泄漏，实测 15 次
     * 反复切换 RSS 稳定 6.0~6.7MB），prep 前必须重新 prepare 才会重建管线 */
    if (E.set_src(E.h, url, NULL, 0) != 0) return -1;
    if (E.prepare(E.h) != 0) {
        /* auth=… 是设备 MIoT 凭据（App locator 会带），绝不能落日志。 */
        const char *a = strstr(url, "auth=");
        if (a)
            fprintf(stderr, "engine: prepare failed for %.*s auth=<redacted>\n",
                    (int)(a - url), url);
        else
            fprintf(stderr, "engine: prepare failed for %s\n", url);
        return -1;
    }
    E.pending_start = 1;
    E.pending_deadline = now_ms() + 15000;
    pump(); /* 本地文件通常即刻就绪；网络流等到状态轮询再补 */
    return 0;
}

int engine_pause(void) {
    if (!E.h) return -1;
    E.pending_start = 0;
    return E.pause(E.h) == 0 ? 0 : -1;
}

int engine_resume(void) {
    if (!E.h) return -1;
    E.started = 1;
    E.stopped = 0;
    return E.start(E.h) == 0 ? 0 : -1;
}

int engine_stop(void) {
    if (!E.h) return -1;
    E.pending_start = 0;
    E.user_stop = 1;
    E.started = 0;
    E.stopped = 1;
    /* wrapper 的 stop 只是 pause（core=4），必须 reset 才真正停（core=5、pos=0） */
    E.stop(E.h);
    if (E.reset) E.reset(E.h);
    E.prev_core = WC_ENDED;
    return 0;
}

int engine_seek_ms(int ms) {
    if (!E.h || ms < 0) return -1;
    return E.seek(E.h, ms) == 0 ? 0 : -1;
}

int engine_get_time_ms(void) {
    if (!E.h) return 0;
    pump();
    int v = 0;
    if (E.get_pos(E.h, &v) != 0) return 0;
    return v > 0 ? v : 0;
}

int engine_get_length_ms(void) {
    if (!E.h) return 0;
    pump();
    int v = 0;
    if (E.get_dur(E.h, &v) != 0) return 0;
    return v > 0 ? v : 0;
}

int engine_is_playing(void) {
    if (!E.h) return 0;
    pump();
    return !E.stopped && core_state() == WC_PLAYING;
}

/* 映射到契约里的 libvlc_state_t 语义（shell.c 的边沿检测依赖它）：
 *   3 播放 / 4 暂停 / 5 停止 / 6 播完 / 1 打开中 / 2 缓冲
 * core==6 既可能是自然播完也可能是我们主动 stop，用 user_stop/started 区分。 */
int engine_get_raw_state(void) {
    if (!E.h) return 0;
    pump();
    if (E.stopped) return 5;
    int c = core_state();
    switch (c) {
    case WC_PLAYING:
        E.started = 1;
        E.user_stop = 0;
        return 3;
    case WC_PAUSED:
        return 4;
    case WC_OPENING:
        return 1;
    case WC_PREPARED:
        return 2; /* 已就绪待 start：按缓冲/过渡上报 */
    case WC_ENDED:
        return (E.started && !E.user_stop) ? 6 : 5;
    case WC_UNKNOWN:
        return 2; /* 网络流重连中（relay 实测会短暂出现 1 又自行恢复），不能报 error */
    default:
        return 5;
    }
}

int engine_get_status(void) {
    if (!E.h) return 0;
    pump();
    if (E.stopped) return 0;
    switch (core_state()) {
    case WC_PLAYING:
        return 1;
    case WC_PAUSED:
        return 2;
    case WC_OPENING:
    case WC_PREPARED:
    case WC_UNKNOWN:
        return 3;
    default:
        return 0;
    }
}

/* 自然播完：core==6 且不是我们主动 stop。用内部边沿保证只报一次
 * （短音效可能从未被采样到 core==3，所以不能只靠 status_poll 的 3→6 边沿）。 */
int engine_take_ended(void) {
    if (!E.h || E.stopped) return 0;
    pump();
    int c = core_state();
    int ended = 0;
    if (E.started && !E.user_stop && c == WC_ENDED && E.prev_core != WC_ENDED)
        ended = 1;
    E.prev_core = c;
    return ended;
}
