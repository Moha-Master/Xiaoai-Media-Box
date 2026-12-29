/* mediaplayer-shell 片 1：ubus 骨架 + 只读状态 + 参数解析。
 *
 * 目标：
 *   - 注册与原厂同名的 39 个方法（对象名可用 -DMP_OBJECT_NAME 改，默认 mediaplayer_shell，
 *     避免与正在运行的原厂 mediaplayer 冲突）；
 *   - 只读方法按契约 §7 输出；
 *   - 写方法解析参数、更新内存状态、回 code（片 2 才接引擎）。
 *
 * 本片不碰 ALSA、不真正播放，也不写 /data（除了只读）。
 */
#define _GNU_SOURCE
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

#include <libubox/blobmsg.h>
#include <libubox/uloop.h>
#include <libubus.h>

#include "engine.h"
#include "queue.h"
#include "volume.h"
#include "report.h"
#include "loadmore.h"
#include "http.h"
#include "cJSON.h"

#ifndef MP_OBJECT_NAME
#define MP_OBJECT_NAME "mediaplayer_shell"
#endif

#define VOLUME_CFG "/data/player/volume.cfg"
#define NIGHT_VOLUME_CFG "/data/player/nightvolume.cfg"
#define ALARM_VOLUME_CFG "/data/player/alarmvolume.cfg"
#define DLNA_SWITCH_CFG "/data/etc/dlnaswitch.cfg"

/* ---------------- 内部状态 ---------------- */
static struct mp_state {
    int status;          /* 0 停止 / 1 播放 / 2 暂停 / 3 过渡 */
    int volume;          /* ubus 百分比 */
    int origin_volume;
    int loop_type;       /* 0 SINGLE / 1 LIST / 2 SEQUENCE / 3 RANDOM */
    int media_type;
    int position_ms;
    int duration_ms;
    char audio_id[128];
    int alarm_volume;
    int led_status;
    int dlna_status;
    int player_mode;
    int timed_shutoff;
    int is_alarm;
    int mdplay_type;
    int mdplay_status;
} st = {
    .volume = 24,
    .origin_volume = 24,
    .loop_type = 2,
};

/* ---------------- 小工具 ---------------- */
static int read_cfg_int(const char *path) {
    FILE *f = fopen(path, "r");
    if (!f) return -1;
    char line[160];
    int v = -1;
    while (fgets(line, sizeof(line), f)) {
        char *p = strchr(line, '=');
        if (!p) continue;
        char *q = p + 1;
        while (*q == ' ' || *q == '"') q++;
        v = atoi(q);
        break;
    }
    fclose(f);
    return v;
}

/* write_cfg_int 写原厂同款 `volume = "N"`（cfg_get_string_int 的格式）。 */
static int write_cfg_int(const char *path, int v) {
    FILE *f = fopen(path, "w");
    if (!f) return -1;
    fprintf(f, "volume = \"%d\"\n", v);
    fclose(f);
    return 0;
}

/* night_volume_active：原厂在落盘/恢复时要问 nightmode 当前是不是夜间音量档
 * （`ubus call nightmode current` 的 volume 字段是 "night"/"normal"）。
 * 用 popen 而不是 libubus invoke：本轮音量操作频率极低，命令简单可靠；
 * 从 uloop 回调里再 ubus_invoke 同一个 ctx 有递归跑 uloop 的风险。 */
static int night_volume_active(void) {
    FILE *p = popen("ubus -t 1 call nightmode current 2>/dev/null", "r");
    if (!p) return 0;
    char raw[512] = "";
    size_t n = fread(raw, 1, sizeof(raw) - 1, p);
    pclose(p);
    raw[n] = 0;
    /* 去掉空白，兼容 pretty / 紧凑两种 JSON 输出 */
    char compact[512];
    size_t j = 0;
    for (size_t i = 0; raw[i] && j < sizeof(compact) - 1; i++)
        if (raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r')
            compact[j++] = raw[i];
    compact[j] = 0;
    return strstr(compact, "\"volume\":\"night\"") != NULL;
}

/* ---------------- MIoT 授权串（App / AIVS locator） ----------------
 * 米家 App 与官方语音下发的 stream.url 是 cp_resource_locator（稳定 locator），
 * 必须再拼 auth=MIOT-TOKEN-V1 app_id:…,session_id:…,token:…,device_id:… 才能取流；
 * 不带 auth 是 401。原厂 mediaplayer 由 get_track_url 自己拼，四段凭据全在本地：
 *   app_id    = micocfg_appid
 *   session_id= /data/miio/miio_sessionid
 *   token     = /data/miio/miio_token
 *   device_id = micocfg_sn
 * 凭据 60 秒缓存（重新绑定/换 token 后一分钟内自愈）。
 * 失败返回空串：调用方按原样播放（会 401，但不影响自建内容）。
 * 注意：token 是凭据，任何日志都不得输出 auth 的明文。 */
static char g_auth_val[512];
static long long g_auth_ms;

static void trim_text(char *s) {
    size_t n = strlen(s);
    while (n > 0 && (s[n - 1] == '\n' || s[n - 1] == '\r' ||
                     s[n - 1] == ' ' || s[n - 1] == '\t'))
        s[--n] = 0;
    char *p = s;
    while (*p == ' ' || *p == '\t') p++;
    if (p != s) memmove(s, p, strlen(p) + 1);
}

static int read_text_file(const char *path, char *buf, size_t n) {
    FILE *f = fopen(path, "r");
    if (!f) { buf[0] = 0; return -1; }
    if (!fgets(buf, (int)n, f)) { fclose(f); buf[0] = 0; return -1; }
    fclose(f);
    trim_text(buf);
    return 0;
}

static int cmd_text(const char *cmd, char *buf, size_t n) {
    FILE *p = popen(cmd, "r");
    if (!p) { buf[0] = 0; return -1; }
    if (!fgets(buf, (int)n, p)) { pclose(p); buf[0] = 0; return -1; }
    pclose(p);
    trim_text(buf);
    return 0;
}

static const char *miot_auth_value(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    long long now = (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
    if (g_auth_val[0] && now - g_auth_ms < 60000) return g_auth_val;

    char appid[64] = "", sid[128] = "", token[128] = "", sn[64] = "";
    if (cmd_text("micocfg_appid 2>/dev/null", appid, sizeof(appid)) != 0 ||
        read_text_file("/data/miio/miio_sessionid", sid, sizeof(sid)) != 0 ||
        read_text_file("/data/miio/miio_token", token, sizeof(token)) != 0 ||
        cmd_text("micocfg_sn 2>/dev/null", sn, sizeof(sn)) != 0) {
        g_auth_val[0] = 0;
        return "";
    }
    snprintf(g_auth_val, sizeof(g_auth_val),
             "MIOT-TOKEN-V1 app_id:%s,session_id:%s,token:%s,device_id:%s",
             appid, sid, token, sn);
    g_auth_ms = now;
    return g_auth_val;
}

/* need_auth=0 或 URL 已带 auth= 时原样返回；否则拼 query 参数并返回 out。
 * auth 值按 RFC3986 全量百分号编码（原厂日志里空格=%20、冒号=%3A、逗号=%2C）。 */
static const char *auth_url(const char *url, int need_auth, char *out, size_t n) {
    if (!url) return NULL;
    if (!need_auth || strstr(url, "auth=")) return url;
    const char *auth = miot_auth_value();
    if (!auth[0]) {
        fprintf(stderr, "auth: MIoT credentials unavailable (App content will 401)\n");
        return url;
    }
    char enc[512];
    size_t j = 0;
    for (const char *p = auth; *p && j + 4 < sizeof(enc); p++) {
        unsigned char c = (unsigned char)*p;
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
            (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~') {
            enc[j++] = (char)c;
        } else {
            static const char hex[] = "0123456789ABCDEF";
            enc[j++] = '%';
            enc[j++] = hex[c >> 4];
            enc[j++] = hex[c & 15];
        }
    }
    enc[j] = 0;
    int len = snprintf(out, n, "%s%cauth=%s", url,
                       strchr(url, '?') ? '&' : '?', enc);
    if (len < 0 || (size_t)len >= n) {
        /* 宁可原样播（可能 401）也不要送一条被截断的 URL 给 VLC。 */
        fprintf(stderr, "auth: url too long, auth dropped\n");
        return url;
    }
    return out;
}

static struct queue g_q;
static struct loadmore g_lm;

/* 内容来源（第二批契约）：壳自己知道入口，原厂机靠 audio_meta 猜不出来。
 * 覆盖层期间报覆盖层来源，但 play_status_json 的 audio_id/position 仍报主曲。 */
/* 必须存副本，不能存指针：恢复时 set_source(g_stash.source, …) 若存指针，
 * g_source 与 g_stash.source 别名同一数组，下一次 overlay_start 的
 * snprintf(g_stash.source, …, "%s", g_source) 变成同缓冲自拷贝，
 * musl 实测把内容毁成空串 → 第二次覆盖层恢复后 source 永久卡在 tts
 * （2026-12-19 真机 ovdbg 钉死：gs 与 stash 数组地址相同）。 */
static char g_source[16] = "idle";
static char g_audio_type[16] = "MUSIC";
static void set_source(const char *src, const char *type) {
    snprintf(g_source, sizeof(g_source), "%s", src ? src : "idle");
    snprintf(g_audio_type, sizeof(g_audio_type), "%s", type ? type : "MUSIC");
}

static void start_current(void);
static void overlay_cancel(void);
static void maybe_loadmore(void);
static void live_status_suffix(char *out, size_t n);
static void live_report_sig(char *out, size_t n);

/* 覆盖层 stash 前置定义：play_status_json 要在覆盖层期间读主曲位置/audio_id。 */
struct stash_state {
    int valid;
    char url[QT_URL_MAX];
    char audio_id[QT_ID_MAX];
    /* 恢复时必须把来源/类型也还原：覆盖层期间 set_source("tts","TTS")，
     * 只恢复 URL 会让设备一直上报 source=tts / audio_type=TTS 而实际在放音乐
     * （2026-12-10 刷机后观察到的真实不一致）。 */
    char source[16];
    char audio_type[16];
    int position_ms;
    int status;
    int media_type;
    int direct; /* 1=被覆盖的是直连内容（含直播），结束后要恢复 g_direct */
};
static struct stash_state g_stash;

/* 音量落盘：原厂 set_persist_volume_times(2) = 最后一次改音量后 2 秒写
 * /data/player/volume.cfg（夜间写 nightvolume.cfg），存的是 ALSA 原始值。
 * 系统（ledserver）启动后会调 player_retore_last_volume 按日夜方向恢复。 */
static struct uloop_timeout g_vol_persist;

static void persist_volume_cb(struct uloop_timeout *t) {
    (void)t;
    int night = night_volume_active();
    int raw = volume_get_alsa();
    if (raw < 0) raw = volume_percent_to_alsa(volume_get_percent(), night);
    write_cfg_int(night ? NIGHT_VOLUME_CFG : VOLUME_CFG, raw);
}

static void schedule_persist_volume(void) {
    uloop_timeout_set(&g_vol_persist, 2000);
}

/* 直连模式（player_play_url 起播、不属于队列）：直播 m3u8 走这条路。
 * 直播暂停 = 停拉流，恢复 = 重发同一 URL 追直播边缘（与 NAS 侧
 * PauseLive/ResumeLive 语义对齐）。 */
static int g_direct;
static char g_cur_url[QT_URL_MAX];
static int g_live_paused;

static int url_is_live(const char *u) { return u && strstr(u, ".m3u8"); }

/* 自然播完检测：Playing(3) → Stopped/Ended/Error 的边沿。
 * 所有由我们自己发起的引擎动作都必须 reset_edge()，否则手动 stop
 * 会被当成「自然播完」而误触发自动下一首。 */
static int g_prev_raw = -1;
static void reset_edge(void) { g_prev_raw = -1; }

/* 覆盖层标志（TTS/报时/闹钟占用主引擎期间为 1）。定义提前到这里，
 * effective_status 需要在覆盖层语义下压掉 ENDED 瞬间的假 0。 */
static int g_overlay;

/* 唤醒避让标志（player_wakeup start → stop 期间为 1，见 h_wakeup）。
 * 与 g_overlay 正交：g_overlay=引擎正被播报借用；g_wakeup=对话抑制主内容，
 * 恢复由 wakeup stop 统一触发。两者可叠加（对话期间来 TTS），stash 槽共用
 * （契约 §10 单槽不叠加）。play_status_json 在两者任一定位时都报 overlay=1，
 * 服务端据此冻结音乐逻辑（不误判停止/切歌）。 */
static int g_wakeup;

/* 自动接歌/TTS 恢复的换曲瞬间，引擎 raw 会短暂停在 Ended/Stopped(5/6)，
 * 直接回报 status=0 会让服务端误判「用户停止」。在这个窗口内改报 3（过渡态），
  * 与原厂行为一致：原厂切歌回读看不到 0。 */
static long g_gap_until; /* CLOCK_MONOTONIC 毫秒 */
static void gap_hold_ms(long ms) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    g_gap_until = ts.tv_sec * 1000L + ts.tv_nsec / 1000000L + ms;
}
/* 常规换曲的过渡伪装窗口，维持原厂 3s 不变。 */
static void gap_hold(void) { gap_hold_ms(3000); }
static int effective_status(int s) {
    /* 覆盖层（报时/提示音/闹钟）自身播完 → 引擎进 ENDED 报 0，而 status_poll
     * 要等下一拍（200ms）才检测 ended 并走 overlay_finish——这个间隙里 gap 窗口
     * 还没被设置，0 会直接漏出去（实测 1s 采样的 daemon 约 1/5 概率抓到，
     * 服务端判"设备已停止"重下整窗 → 当前曲从头播）。覆盖层存续期间的 0
     * 一律是"播报刚完、恢复在路上"的过渡态：报 3。恢复真失败时
     * overlay_finish 已置 g_overlay=0，8s 窗口过期后照旧如实报 0。 */
    if (s == 0 && g_overlay) return 3;
    if (s != 0 || g_gap_until == 0) return s;
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    if (ts.tv_sec * 1000L + ts.tv_nsec / 1000000L >= g_gap_until) {
        g_gap_until = 0; /* 窗口过期：真的停了 */
        return 0;
    }
    return 3;
}

static struct blob_buf g_buf;

static void reply_reset(void) {
    memset(&g_buf, 0, sizeof(g_buf));
    blob_buf_init(&g_buf, 0);
}

static void reply_finish(struct ubus_context *ctx, struct ubus_request_data *req) {
    ubus_send_reply(ctx, req, g_buf.head);
    blob_buf_free(&g_buf);
}

static void reply_code(struct ubus_context *ctx, struct ubus_request_data *req, int code) {
    reply_reset();
    blobmsg_add_u32(&g_buf, "code", (uint32_t)code);
    reply_finish(ctx, req);
}

static void reply_code_info(struct ubus_context *ctx, struct ubus_request_data *req,
                            int code, const char *info) {
    reply_reset();
    blobmsg_add_u32(&g_buf, "code", (uint32_t)code);
    if (info) blobmsg_add_string(&g_buf, "info", info);
    reply_finish(ctx, req);
}

static int arg_str(struct blob_attr **tb, int idx, const char *name) {
    (void)name;
    return tb[idx] ? 1 : 0;
}

/* ---------------- policies ---------------- */
enum { W_ACTION, W_SOURCE, __W_MAX };
static const struct blobmsg_policy pol_wakeup[] = {
    [W_ACTION] = {.name = "action", .type = BLOBMSG_TYPE_STRING},
    [W_SOURCE] = {.name = "source", .type = BLOBMSG_TYPE_STRING},
};

enum { O_MEDIA, O_ACTION, O_MESSAGE, O_GROUP, O_DIALOG, O_INSTR, __O_MAX };
static const struct blobmsg_policy pol_operation[] = {
    [O_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
    [O_ACTION] = {.name = "action", .type = BLOBMSG_TYPE_STRING},
    [O_MESSAGE] = {.name = "message", .type = BLOBMSG_TYPE_STRING},
    [O_GROUP] = {.name = "group", .type = BLOBMSG_TYPE_STRING},
    [O_DIALOG] = {.name = "dialog_id", .type = BLOBMSG_TYPE_STRING},
    [O_INSTR] = {.name = "instruction_id", .type = BLOBMSG_TYPE_STRING},
};

enum { U_URL, U_TYPE, U_GROUP, U_MEDIA, U_SRC, U_DIALOG, U_ID, U_INSTR, U_DUR, U_AUTH,
       U_LIVE_SOURCES, U_LIVE_KEY, __U_MAX };
static const struct blobmsg_policy pol_play_url[] = {
    [U_URL] = {.name = "url", .type = BLOBMSG_TYPE_STRING},
    [U_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_INT32},
    [U_GROUP] = {.name = "group", .type = BLOBMSG_TYPE_STRING},
    [U_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
    [U_SRC] = {.name = "src", .type = BLOBMSG_TYPE_STRING},
    [U_DIALOG] = {.name = "dialog_id", .type = BLOBMSG_TYPE_STRING},
    [U_ID] = {.name = "id", .type = BLOBMSG_TYPE_STRING},
    [U_INSTR] = {.name = "instruction_id", .type = BLOBMSG_TYPE_STRING},
    [U_DUR] = {.name = "duration", .type = BLOBMSG_TYPE_INT32},
    [U_AUTH] = {.name = "auth", .type = BLOBMSG_TYPE_BOOL},
    [U_LIVE_SOURCES] = {.name = "live_sources", .type = BLOBMSG_TYPE_STRING},
    [U_LIVE_KEY] = {.name = "live_key", .type = BLOBMSG_TYPE_STRING},
};

enum { L_STATUS, __L_MAX };
static const struct blobmsg_policy pol_status[] = {
    [L_STATUS] = {.name = "status", .type = BLOBMSG_TYPE_INT32},
};

enum { LA_ACTION, __LA_MAX };
static const struct blobmsg_policy pol_action[] = {
    [LA_ACTION] = {.name = "action", .type = BLOBMSG_TYPE_STRING},
};

enum { P_POS, P_MEDIA, __P_MAX };
static const struct blobmsg_policy pol_position[] = {
    [P_POS] = {.name = "position", .type = BLOBMSG_TYPE_INT32},
    [P_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { LP_TYPE, LP_MEDIA, __LP_MAX };
static const struct blobmsg_policy pol_loop[] = {
    [LP_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_INT32},
    [LP_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { M_MUSIC, M_STARTID, M_STARTOFF, M_GROUP, M_MEDIA, M_SRC, M_DIALOG, M_ID, M_INSTR, M_DUR, __M_MAX };
static const struct blobmsg_policy pol_play_music[] = {
    [M_MUSIC] = {.name = "music", .type = BLOBMSG_TYPE_STRING},
    [M_STARTID] = {.name = "startaudioid", .type = BLOBMSG_TYPE_STRING},
    [M_STARTOFF] = {.name = "startOffset", .type = BLOBMSG_TYPE_INT32},
    [M_GROUP] = {.name = "group", .type = BLOBMSG_TYPE_STRING},
    [M_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
    [M_SRC] = {.name = "src", .type = BLOBMSG_TYPE_STRING},
    [M_DIALOG] = {.name = "dialog_id", .type = BLOBMSG_TYPE_STRING},
    [M_ID] = {.name = "id", .type = BLOBMSG_TYPE_STRING},
    [M_INSTR] = {.name = "instruction_id", .type = BLOBMSG_TYPE_STRING},
    [M_DUR] = {.name = "duration", .type = BLOBMSG_TYPE_INT32},
};

enum { V_VOLUME, V_MEDIA, V_BEEP, V_TYPE, V_UNIT, V_SILENCE, V_LEDNUM, __V_MAX };
static const struct blobmsg_policy pol_set_volume[] = {
    [V_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
    [V_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
    [V_BEEP] = {.name = "beep", .type = BLOBMSG_TYPE_INT32},
    [V_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_STRING},
    [V_UNIT] = {.name = "unit", .type = BLOBMSG_TYPE_STRING},
    [V_SILENCE] = {.name = "tts_silence", .type = BLOBMSG_TYPE_BOOL},
    [V_LEDNUM] = {.name = "lednum", .type = BLOBMSG_TYPE_INT32},
};

enum { CV_VOLUME, CV_MEDIA, __CV_MAX };
static const struct blobmsg_policy pol_cont_volume[] = {
    [CV_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
    [CV_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { MV_UP, MV_VALUE, MV_TYPE, MV_UNIT, MV_SILENCE, __MV_MAX };
static const struct blobmsg_policy pol_modify_volume[] = {
    [MV_UP] = {.name = "isVolumeUp", .type = BLOBMSG_TYPE_INT32},
    [MV_VALUE] = {.name = "value", .type = BLOBMSG_TYPE_INT32},
    [MV_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_STRING},
    [MV_UNIT] = {.name = "unit", .type = BLOBMSG_TYPE_STRING},
    [MV_SILENCE] = {.name = "tts_silence", .type = BLOBMSG_TYPE_BOOL},
};

enum { I_INDEX, I_MEDIA, __I_MAX };
static const struct blobmsg_policy pol_index[] = {
    [I_INDEX] = {.name = "index", .type = BLOBMSG_TYPE_INT32},
    [I_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { AR_ID, AR_TYPE, AR_REMINDER, AR_VOLUME, AR_TIME, AR_QUERY, __AR_MAX };
static const struct blobmsg_policy pol_alarm_reminder[] = {
    [AR_ID] = {.name = "id", .type = BLOBMSG_TYPE_STRING},
    [AR_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_INT32},
    [AR_REMINDER] = {.name = "reminder", .type = BLOBMSG_TYPE_STRING},
    [AR_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
    [AR_TIME] = {.name = "timeReminder", .type = BLOBMSG_TYPE_STRING},
    [AR_QUERY] = {.name = "query", .type = BLOBMSG_TYPE_STRING},
};

enum { R_MESSAGE, R_SRC, R_VOLUME, __R_MAX };
static const struct blobmsg_policy pol_resource[] = {
    [R_MESSAGE] = {.name = "message", .type = BLOBMSG_TYPE_STRING},
    [R_SRC] = {.name = "src", .type = BLOBMSG_TYPE_STRING},
    [R_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
};

enum { AP_TYPE, AP_ID, AP_OFF, AP_MEDIA, __AP_MAX };
static const struct blobmsg_policy pol_album[] = {
    [AP_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_INT32},
    [AP_ID] = {.name = "id", .type = BLOBMSG_TYPE_STRING},
    [AP_OFF] = {.name = "startOffset", .type = BLOBMSG_TYPE_INT32},
    [AP_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { C_CMD, C_DIALOG, C_MSGS, __C_MAX };
static const struct blobmsg_policy pol_command[] = {
    [C_CMD] = {.name = "command", .type = BLOBMSG_TYPE_STRING},
    [C_DIALOG] = {.name = "dialogid", .type = BLOBMSG_TYPE_STRING},
    [C_MSGS] = {.name = "messages", .type = BLOBMSG_TYPE_STRING},
};

enum { MC_PLAYER, MC_ACTION, MC_VOLUME, __MC_MAX };
static const struct blobmsg_policy pol_media_control[] = {
    [MC_PLAYER] = {.name = "player", .type = BLOBMSG_TYPE_STRING},
    [MC_ACTION] = {.name = "action", .type = BLOBMSG_TYPE_STRING},
    [MC_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
};

enum { S_ACTION, S_HOUR, S_MIN, S_SEC, S_MEDIA, __S_MAX };
static const struct blobmsg_policy pol_shutdown[] = {
    [S_ACTION] = {.name = "action", .type = BLOBMSG_TYPE_STRING},
    [S_HOUR] = {.name = "hour", .type = BLOBMSG_TYPE_INT32},
    [S_MIN] = {.name = "minute", .type = BLOBMSG_TYPE_INT32},
    [S_SEC] = {.name = "second", .type = BLOBMSG_TYPE_INT32},
    [S_MEDIA] = {.name = "media", .type = BLOBMSG_TYPE_STRING},
};

enum { VOIP_STATUS, __VOIP_MAX };
static const struct blobmsg_policy pol_voip[] = {
    [VOIP_STATUS] = {.name = "voip_status", .type = BLOBMSG_TYPE_STRING},
};

enum { Q_QUIET, __Q_MAX };
static const struct blobmsg_policy pol_quiet[] = {
    [Q_QUIET] = {.name = "quiet", .type = BLOBMSG_TYPE_BOOL},
};

enum { PR_RATE, __PR_MAX };
static const struct blobmsg_policy pol_rate[] = {
    [PR_RATE] = {.name = "rate", .type = BLOBMSG_TYPE_STRING},
};

enum { AX_OP, AX_TIP, __AX_MAX };
static const struct blobmsg_policy pol_aux[] = {
    [AX_OP] = {.name = "aux_operation", .type = BLOBMSG_TYPE_STRING},
    [AX_TIP] = {.name = "aux_tip", .type = BLOBMSG_TYPE_INT32},
};

enum { NM_STATUS, NM_TYPE, __NM_MAX };
static const struct blobmsg_policy pol_notify_mdplay[] = {
    [NM_STATUS] = {.name = "status", .type = BLOBMSG_TYPE_INT32},
    [NM_TYPE] = {.name = "type", .type = BLOBMSG_TYPE_INT32},
};

enum { MI_VOLUME, MI_PLAY, MI_LOOP, MI_MEDIA, MI_AID, MI_POS, MI_LEN, MI_CPNAME, MI_CPID, __MI_MAX };
static const struct blobmsg_policy pol_mdplay_info[] = {
    [MI_VOLUME] = {.name = "volume", .type = BLOBMSG_TYPE_INT32},
    [MI_PLAY] = {.name = "play_status", .type = BLOBMSG_TYPE_INT32},
    [MI_LOOP] = {.name = "loop_type", .type = BLOBMSG_TYPE_INT32},
    [MI_MEDIA] = {.name = "media_type", .type = BLOBMSG_TYPE_INT32},
    [MI_AID] = {.name = "audio_id", .type = BLOBMSG_TYPE_STRING},
    [MI_POS] = {.name = "audio_pos", .type = BLOBMSG_TYPE_INT32},
    [MI_LEN] = {.name = "audio_length", .type = BLOBMSG_TYPE_INT32},
    [MI_CPNAME] = {.name = "cp_name", .type = BLOBMSG_TYPE_STRING},
    [MI_CPID] = {.name = "cp_id", .type = BLOBMSG_TYPE_STRING},
};

/* ---------------- JSON 输出 ---------------- */
static char g_info[2048];

static const char *status_json(void) {
    snprintf(g_info, sizeof(g_info),
             "{ \"status\": %d, \"volume\": %d, \"loop_type\": %d }",
             st.status, st.volume, st.loop_type);
    return g_info;
}

static const char *play_status_json(void) {
    int status = effective_status(engine_get_status());
    int pos = engine_get_time_ms();
    int dur = engine_get_length_ms();

    /* 唤醒避让（非 TTS）：主内容被对话抑制（引擎已停），对外报「暂停」+
     * stash 里冻结的主曲位置——与覆盖层上报同形，服务端按 overlay=1 冻结
     * 音乐逻辑，不会误判停止/切歌后重下整窗（恢复后从头播）。
     * TTS 仍在播（g_overlay）走下面既有逻辑：status 反映引擎、detail 报 stash。 */
    if (g_wakeup && !g_overlay && g_stash.valid) {
        status = 2;
        pos = g_stash.position_ms;
    }
    st.status = status;
    st.position_ms = pos;
    st.duration_ms = dur;

    /* 覆盖层（TTS/报时/闹钟）或唤醒避让期间引擎位置是播放条的 0~4 秒（或已停），
     * audio_id 也会被 overlay_start 换成播报 id。服务端拿它 SyncPosition 会把
     * 主曲进度拉回 0。stash 里保存的正是起播前的主曲位置/audio_id：
     * 这里只改上报，不改引擎。 */
    char rep_id[sizeof(st.audio_id)];
    snprintf(rep_id, sizeof(rep_id), "%s", st.audio_id);
    int rep_pos = pos;
    if ((g_overlay || g_wakeup) && g_stash.valid) {
        rep_pos = g_stash.position_ms;
        snprintf(rep_id, sizeof(rep_id), "%s", g_stash.audio_id);
    }
    char lsuf[224];
    live_status_suffix(lsuf, sizeof(lsuf));
    if (status == 1 || status == 2) {
        char tl[512] = "";
        if (g_q.count > 0) {
            int off = snprintf(tl, sizeof(tl), ", \"track_list\": [");
            for (int i = 0; i < g_q.count && i < 20 && off < (int)sizeof(tl) - 80; i++)
                off += snprintf(tl + off, sizeof(tl) - off, "%s\"%s\"",
                                i ? ", " : "", g_q.items[i].audio_id);
            snprintf(tl + off, sizeof(tl) - off, "]");
        }
        snprintf(g_info, sizeof(g_info),
                 "{ \"status\": %d, \"volume\": %d, \"loop_type\": %d, \"media_type\": %d, "
                 "\"play_song_detail\": { \"audio_id\": \"%s\", \"position\": %d, \"duration\": %d }%s, "
                 "\"window_pull\": 1, \"source\": \"%s\", \"audio_type\": \"%s\", "
                 "\"overlay\": %d, \"loadmore\": \"%s\"%s }",
                 status, st.volume, st.loop_type, st.media_type,
                 rep_id, rep_pos, dur, tl,
                 g_source, g_audio_type, (g_overlay || g_wakeup) ? 1 : 0,
                 loadmore_source_name(&g_lm), lsuf);
    } else {
        snprintf(g_info, sizeof(g_info),
                 "{ \"status\": %d, \"volume\": %d, \"loop_type\": %d, "
                 "\"window_pull\": 1, \"source\": \"%s\", \"audio_type\": \"%s\", "
                 "\"overlay\": %d, \"loadmore\": \"%s\"%s }",
                 status, st.volume, st.loop_type,
                 g_source, g_audio_type, (g_overlay || g_wakeup) ? 1 : 0,
                 loadmore_source_name(&g_lm), lsuf);
    }
    return g_info;
}

static const char *context_json(void) {
    int off = snprintf(g_info, sizeof(g_info),
             "{ \"status\": %d, \"volume\": %d, \"origin_volume\": %d, "
             "\"device_player_status\": { \"player_volume\": %d }, "
             "\"player_mode\": %d, \"timed_shutoff\": %d, \"is_alarm\": %d, "
             "\"mdplay_type\": %d, \"mdplay_status\": %d",
             st.status, st.volume, st.origin_volume, st.volume,
             st.player_mode, st.timed_shutoff, st.is_alarm,
             st.mdplay_type, st.mdplay_status);
    /* audio_meta 形状对齐原厂：audio_id / cp{name} / favorites_id / audio_type(字符串)。
     * 无内容时整个字段不存在——服务端与 HA 靠“字段在不在”判，别给空对象。 */
    char rep_id[sizeof(st.audio_id)];
    snprintf(rep_id, sizeof(rep_id), "%s", st.audio_id);
    if ((g_overlay || g_wakeup) && g_stash.valid)
        snprintf(rep_id, sizeof(rep_id), "%s", g_stash.audio_id);
    if (off > 0 && rep_id[0] && (st.status == 1 || st.status == 2 || st.status == 3 || g_overlay || g_wakeup)) {
        const char *cp = !strcmp(g_source, "app") ? "xiaomi" :
                         (!strcmp(g_source, "music") ? "wangyiyun" : "");
        off += snprintf(g_info + off, sizeof(g_info) - (size_t)off,
                        ", \"audio_meta\": { \"audio_id\": \"%s\", \"cp\": { \"name\": \"%s\" }, "
                        "\"favorites_id\": 0, \"audio_type\": \"%s\" }",
                        rep_id, cp, g_audio_type);
    }
    snprintf(g_info + (off > 0 ? off : 0), sizeof(g_info) - (off > 0 ? (size_t)off : 0), " }");
    return g_info;
}

/* 覆盖层/唤醒避让/直播期间不取批；只有队列在播才会在 queue_next 之后触发。 */
static void maybe_loadmore(void) {
    if (g_overlay || g_wakeup || g_direct) return;
    loadmore_maybe(&g_lm);
}

/* 服务端报 unknown_after：本地队列已经对不上服务端，丢弃结果、用当前曲重新起播，
 * 等服务端下一次整窗把权威列表推下来（壳没有主动请求 REPLACE_ALL 的 ubus 方法）。 */
static void reset_window_cb(void) {
    start_current();
}

static void start_current(void) {
    const char *url = queue_current_url(&g_q);
    if (!url) return;
    /* App/AIVS 的 locator 需要现拼 auth（token 会轮换，不能只在解析时拼一次）。 */
    char aurl[QT_URL_MAX];
    const char *play = auth_url(url, g_q.items[g_q.index].auth, aurl, sizeof(aurl));
    /* 正常曲目起播前先作废覆盖层：否则旧的 TTS/闹钟结束事件会把 stale stash
     * 恢复回来，或把新内容当成“播完”推进队列。 */
    overlay_cancel();
    snprintf(st.audio_id, sizeof(st.audio_id), "%s", g_q.items[g_q.index].audio_id);
    st.media_type = g_q.items[g_q.index].media_type;
    g_direct = 0;
    g_live_paused = 0;
    engine_play_url(play);
    snprintf(g_cur_url, sizeof(g_cur_url), "%s", play);
    st.status = 1;
    reset_edge();
    gap_hold();
}

/* 单 stash 槽：覆盖层（TTS/闹钟）期间保存主播放器，结束后原位置恢复。
 * 与契约 §10 对齐：不叠加，后覆盖前。 */
static int g_resume_seek_ms = -1;
static int g_resume_pause;
static int g_alarm;
static char g_alarm_url[QT_URL_MAX];

/* 同一条 player_play_resource 里的多段覆盖层（整点报时 = notify.opus 叮 + TTS）
 * 必须按顺序播：逐条直接 overlay_start 会让后一段立刻停掉前一段（叮声消失）。
 * 这只管单条 message 内的排队；跨调用的语义仍是不叠加、后覆盖前
 * （overlay_start / overlay_cancel 会清空队列）。 */
#define OV_QUEUE_MAX 8
struct ov_item {
    char url[QT_URL_MAX];
    char audio_id[QT_ID_MAX];
    int media_type;
    int alarm;
};
static struct ov_item g_ovq[OV_QUEUE_MAX];
static int g_ovq_len;

static void overlay_queue_clear(void) { g_ovq_len = 0; }

static void overlay_queue_push(const char *url, int media_type,
                               const char *audio_id, int alarm) {
    if (!url || !*url || g_ovq_len >= OV_QUEUE_MAX) return;
    struct ov_item *it = &g_ovq[g_ovq_len++];
    snprintf(it->url, sizeof(it->url), "%s", url);
    snprintf(it->audio_id, sizeof(it->audio_id), "%s", audio_id ? audio_id : "");
    it->media_type = media_type;
    it->alarm = alarm;
}
/* 闹钟/报时用独立的音量档位，结束后恢复媒体音量（原厂行为）。
 * 档位是临时的：只改 mixer，不写 volume.cfg（落盘只由 schedule_persist_volume
 * 在用户主动调音量的 handler 里触发，闹钟路径不碰它）。 */
static int g_alarm_vol_active;
static int g_alarm_prev_vol;

/* req_vol = play_resource 随调用下发的 volume 参数；<= 0 时回退 st.alarm_volume，
 * 仍 <= 0 就不改音量（保持媒体音量现状）。g_alarm_vol_active 防重复 stash。 */
static void alarm_volume_apply(int req_vol) {
    if (g_alarm_vol_active) return;
    int vol = req_vol > 0 ? req_vol : st.alarm_volume;
    if (vol <= 0) return;
    g_alarm_prev_vol = st.volume;
    volume_set_percent(vol);
    g_alarm_vol_active = 1;
}

/* ---------------- 直播多线路：设备侧切源（增强壳） ----------------
 * 服务端通过 player_play_url 的 live_sources（JSON 数组，顺序与快照一致）
 * 下发整组线路；url 是本次起播线路。设备自己看真实播放结果判活，失败时
 * 先把当前线路标失败、立即 GET /api/device/live-sources?key=… 拉一次最新线路，
 * 再切下一条不在本轮已试集合里的线路；全失败本地退避。原厂/旧壳没有这套字段，
 * 仍走服务端单 URL（仅手动选线）。 */
#define LIVE_MAX_SOURCES 8
#define LIVE_STALL_MS 15000
#define LIVE_STABLE_MS 60000

enum { LS_IDLE = 0, LS_PLAYING, LS_SWITCHING, LS_BACKOFF, LS_PAUSED, LS_STOPPED };

static struct {
    int active;            /* 1=有直播会话（含 stopped，供上报） */
    int gen;               /* 世代：新会话/停止后作废在途拉取回调 */
    char key[QT_ID_MAX];   /* 频道 Key，拉最新线路时带回去 */
    char audio_id[QT_ID_MAX];
    int media_type;
    int count;
    char urls[LIVE_MAX_SOURCES][QT_URL_MAX];
    int index;             /* 当前线路下标 */
    int switches;          /* 本会话自动换线次数（不含同线重载） */
    unsigned tried_mask;   /* 本轮已失败的线路 */
    int state;
    int backoff_step;
    long next_retry_at;    /* CLOCK_MONOTONIC 毫秒 */
    long last_progress_at;
    long stable_since;
    int last_pos;
    int http_inflight;
} L;
static struct http_txn LHTTP;
static int g_live_http_ok;
static char g_live_query[96]; /* 派生自 report_url 的查询串（含前导 ?，可为空） */

static long live_now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

static const char *live_state_name(void) {
    switch (L.state) {
    case LS_PLAYING: return "playing";
    case LS_SWITCHING: return "switching";
    case LS_BACKOFF: return "backoff";
    case LS_PAUSED: return "paused";
    case LS_STOPPED: return "stopped";
    default: return "";
    }
}

static void live_http_abort(void) {
    if (g_live_http_ok && http_busy(&LHTTP)) http_cancel(&LHTTP);
    L.http_inflight = 0;
}

/* 新内容/换台：直播会话整体作废（含已停止状态，避免旧 live_* 字段继续上报）。 */
static void live_session_reset(void) {
    L.gen++;
    live_http_abort();
    int keep_gen = L.gen;
    memset(&L, 0, sizeof(L));
    L.gen = keep_gen;
    L.state = LS_IDLE;
    g_direct = 0;
    g_live_paused = 0;
}

static void live_apply_sources_json(const char *body, size_t len) {
    if (!body || len == 0) return;
    char *buf = malloc(len + 1);
    if (!buf) return;
    memcpy(buf, body, len);
    buf[len] = 0;
    cJSON *root = cJSON_Parse(buf);
    free(buf);
    if (!root) return;
    const cJSON *arr = cJSON_GetObjectItemCaseSensitive(root, "lines");
    if (!cJSON_IsArray(arr)) { cJSON_Delete(root); return; }
    char old[LIVE_MAX_SOURCES][QT_URL_MAX];
    int old_count = L.count;
    memcpy(old, L.urls, sizeof(old));
    int n = 0;
    cJSON *it = NULL;
    cJSON_ArrayForEach(it, arr) {
        if (n >= LIVE_MAX_SOURCES) break;
        if (!cJSON_IsString(it) || !it->valuestring[0]) continue;
        snprintf(L.urls[n], sizeof(L.urls[n]), "%s", it->valuestring);
        /* 地址变了（订阅刷新/重新签名）说明这条线值得再试一次 */
        if (n >= old_count || strcmp(old[n], L.urls[n]) != 0)
            L.tried_mask &= ~(1u << n);
        n++;
    }
    cJSON_Delete(root);
    if (n <= 0) return;
    L.count = n;
    if (L.index >= n) L.index = n - 1;
    if (L.index < 0) L.index = 0;
    L.tried_mask &= n >= 32 ? ~0u : ((1u << n) - 1u);
}

static void live_choose_next(void);
static void live_enter_backoff(void);

static void live_start_index(int idx) {
    if (L.count <= 0 || idx < 0 || idx >= L.count) return;
    L.index = idx;
    L.state = LS_PLAYING;
    L.last_pos = -1;
    L.last_progress_at = live_now_ms();
    L.stable_since = 0;
    g_direct = 1;
    g_live_paused = 0;
    snprintf(st.audio_id, sizeof(st.audio_id), "%s", L.audio_id);
    st.media_type = L.media_type;
    snprintf(g_cur_url, sizeof(g_cur_url), "%s", L.urls[idx]);
    engine_stop();
    engine_play_url(L.urls[idx]);
    st.status = 1;
    reset_edge();
    fprintf(stderr, "live: playing line %d/%d\n", idx + 1, L.count);
}

static void live_http_cb(struct http_txn *t, int ok, const char *body, size_t len, void *arg) {
    (void)t;
    int gen = (int)(intptr_t)arg;
    if (gen != L.gen || !L.active || L.state != LS_SWITCHING) return;
    L.http_inflight = 0;
    if (ok && body && len > 0)
        live_apply_sources_json(body, len);
    else
        fprintf(stderr, "live: refresh sources failed, trying cached list\n");
    /* 覆盖层（TTS/报时）期间不抢引擎；等 overlay_finish 回来再继续切源 */
    if (g_overlay) return;
    live_choose_next();
}

static void live_request_sources(void) {
    if (!L.active || L.state != LS_SWITCHING) return;
    if (L.http_inflight) return;
    if (!g_live_http_ok || !L.key[0]) {
        live_choose_next();
        return;
    }
    char path[384];
    const char *q = g_live_query;
    char sep = strchr(q, '?') ? '&' : '?';
    /* sep 是单字符（'&' 或 '?'），必须用 %c；写成 %s 会把字符值当指针
     * 解引用（'&'=0x26），musl vfprintf 立刻 SIGSEGV。2026-12-28 直播换线
     * 实机崩溃即此：上游卡顿 → live_fail_now → 这里 → r5=0x26。 */
    snprintf(path, sizeof(path), "/api/device/live-sources%s%ckey=%s", q, sep, L.key);
    L.http_inflight = 1;
    if (http_get(&LHTTP, path, live_http_cb, (void *)(intptr_t)L.gen) != 0) {
        L.http_inflight = 0;
        fprintf(stderr, "live: refresh request failed, trying cached list\n");
        live_choose_next();
    }
}

static void live_enter_backoff(void) {
    static const long steps[] = {30000, 60000, 120000, 300000};
    if (L.backoff_step < (int)(sizeof(steps) / sizeof(steps[0]))) L.backoff_step++;
    int idx = L.backoff_step - 1;
    if (idx >= (int)(sizeof(steps) / sizeof(steps[0])))
        idx = (int)(sizeof(steps) / sizeof(steps[0])) - 1;
    L.state = LS_BACKOFF;
    L.next_retry_at = live_now_ms() + steps[idx];
    L.tried_mask = 0;
    g_direct = 0;
    engine_stop();
    reset_edge();
    st.status = 0;
    fprintf(stderr, "live: all %d lines failed, backoff %ld ms\n", L.count, steps[idx]);
}

static void live_choose_next(void) {
    if (!L.active || L.state != LS_SWITCHING) return;
    if (L.count <= 0) { live_enter_backoff(); return; }
    unsigned full = L.count >= 32 ? ~0u : ((1u << L.count) - 1u);
    if ((L.tried_mask & full) == full) { live_enter_backoff(); return; }
    int prev = L.index;
    int next = -1;
    int i;
    for (i = 1; i <= L.count; i++) {
        int c = (prev + i) % L.count;
        if (c < 0) c += L.count;
        if (!(L.tried_mask & (1u << c)) && L.urls[c][0]) { next = c; break; }
    }
    if (next < 0) { live_enter_backoff(); return; }
    if (next != prev) L.switches++;
    live_start_index(next);
}

static void live_fail_now(const char *why) {
    if (!L.active || L.state != LS_PLAYING) return;
    if (L.index >= 0 && L.index < L.count)
        L.tried_mask |= (1u << L.index);
    fprintf(stderr, "live: line %d/%d failed (%s), refreshing sources\n",
            L.index + 1, L.count, why);
    g_direct = 0;
    engine_stop();
    reset_edge();
    st.status = 0;
    L.state = LS_SWITCHING;
    live_request_sources();
}

static void live_resume_after_overlay(void) {
    if (!L.active) return;
    if (L.state == LS_STOPPED || L.state == LS_PAUSED) return;
    if (L.state == LS_BACKOFF) return; /* 退避计时由 status_poll 接管 */
    if (L.state == LS_SWITCHING) {
        if (!L.http_inflight) live_request_sources();
        return;
    }
    if (L.index >= 0 && L.index < L.count) {
        g_direct = 1;
        g_live_paused = 0;
        set_source("live", "MUSIC");
        snprintf(st.audio_id, sizeof(st.audio_id), "%s", L.audio_id);
        st.media_type = L.media_type;
        snprintf(g_cur_url, sizeof(g_cur_url), "%s", L.urls[L.index]);
        engine_stop();
        engine_play_url(L.urls[L.index]);
        st.status = 1;
        L.last_pos = -1;
        L.last_progress_at = live_now_ms();
        L.stable_since = 0;
        reset_edge();
        gap_hold_ms(8000);
    }
}

/* 启动一个新的直播会话（h_play_url 调用前已经 overlay_cancel 清过旧会话）。 */
static void live_session_start(const char *aid, int media_type, const char *play,
                               const char *sources_json, const char *key) {
    live_session_reset();
    L.active = 1;
    L.state = LS_PLAYING;
    snprintf(L.audio_id, sizeof(L.audio_id), "%s", aid ? aid : "");
    L.media_type = media_type;
    snprintf(L.key, sizeof(L.key), "%s", key ? key : "");
    int n = 0;
    if (sources_json && *sources_json) {
        cJSON *root = cJSON_Parse(sources_json);
        if (root) {
            if (cJSON_IsArray(root)) {
                cJSON *it = NULL;
                cJSON_ArrayForEach(it, root) {
                    if (n >= LIVE_MAX_SOURCES) break;
                    if (!cJSON_IsString(it) || !it->valuestring[0]) continue;
                    snprintf(L.urls[n], sizeof(L.urls[n]), "%s", it->valuestring);
                    n++;
                }
            }
            cJSON_Delete(root);
        }
    }
    if (n == 0 && play && *play) {
        snprintf(L.urls[0], sizeof(L.urls[0]), "%s", play);
        n = 1;
    }
    L.count = n;
    L.index = 0;
    int i;
    for (i = 0; i < n; i++) {
        if (!strcmp(L.urls[i], play)) { L.index = i; break; }
    }
    L.switches = 0;
    L.tried_mask = 0;
    L.backoff_step = 0;
    L.next_retry_at = 0;
    if (n <= 0) {
        L.state = LS_STOPPED;
        return;
    }
    live_start_index(L.index);
}

/* 直播状态上报（play_status_json 追加字段）与上报键。 */
static void live_status_suffix(char *out, size_t n) {
    out[0] = 0;
    if (!L.active) return;
    snprintf(out, n,
             ", \"live_state\": \"%s\", \"live_line\": %d, \"live_lines\": %d, "
             "\"live_line_switches\": %d, \"live_tried_mask\": %u",
             live_state_name(), L.index, L.count, L.switches, L.tried_mask);
}

static void live_report_sig(char *out, size_t n) {
    out[0] = 0;
    if (!L.active) return;
    snprintf(out, n, "%d|%s|%d|%d|%u",
             L.active, live_state_name(), L.index, L.switches, L.tried_mask);
}

/* 从 mediaplayer_shell.conf 读取 report_url / report_token，派生拉线路的 HTTP 客户端。
 * 与 loadmore 的 window 拉取同一套约定：token 复用 report_token（Bearer）；只支持 http://。 */
static void live_init(const char *conf_path) {
    char report_url[256] = "";
    char token[96] = "";
    if (conf_path) {
        FILE *f = fopen(conf_path, "r");
        if (f) {
            char line[320];
            while (fgets(line, sizeof(line), f)) {
                char *eq = strchr(line, '=');
                if (!eq) continue;
                *eq = 0;
                char *k = line;
                while (*k == ' ' || *k == '\t') k++;
                char *v = eq + 1;
                while (*v == ' ' || *v == '\t') v++;
                size_t vl = strlen(v);
                while (vl && (v[vl-1] == '\n' || v[vl-1] == '\r' || v[vl-1] == ' ' || v[vl-1] == '\t'))
                    v[--vl] = 0;
                if (!strcmp(k, "report_url")) snprintf(report_url, sizeof(report_url), "%s", v);
                else if (!strcmp(k, "report_token")) snprintf(token, sizeof(token), "%s", v);
            }
            fclose(f);
        }
    }
    const char *q = strchr(report_url, '?');
    if (q) snprintf(g_live_query, sizeof(g_live_query), "%s", q);
    if (report_url[0] && http_client_init(&LHTTP, report_url, token, 8000) == 0) {
        g_live_http_ok = 1;
        fprintf(stderr, "live: sources refresh enabled(%s)\n", g_live_query);
    } else {
        g_live_http_ok = 0;
        fprintf(stderr, "live: sources refresh disabled (no valid report_url)\n");
    }
}

/* 新内容起播时作废覆盖层状态，但**不恢复** stash。
 * 与 overlay_finish 的区别：finish 是“覆盖层正常结束 → 回到原内容”，
 * cancel 是“原内容已被替换/用户另起了内容 → 旧 stash 作废”。 */
static void overlay_cancel(void) {
    live_session_reset();
    overlay_queue_clear();
    if (!g_overlay && !g_stash.valid && !g_alarm && !g_wakeup) return;
    g_overlay = 0;
    g_stash.valid = 0;
    g_resume_seek_ms = -1;
    g_alarm = 0;
    /* 新内容接管：唤醒避让一并作废——对话结束后不再恢复旧主曲
     *（现在播的是新内容；wakeup stop 到达时 g_wakeup 已清，自然空操作）。 */
    g_wakeup = 0;
    if (g_alarm_vol_active) {
        volume_set_percent(g_alarm_prev_vol);
        g_alarm_vol_active = 0;
    }
}

/* 调试埋点（-DOV_DEBUG 才编译）：procd 不接 stderr，落 /tmp 文件。
 * 定位 stash/restore 的 source 异常用；发布镜像不带这个宏。 */
#ifdef OV_DEBUG
#include <stdarg.h>
static void ovdbg(const char *fmt, ...) {
    FILE *f = fopen("/tmp/ovdbg.log", "a");
    if (!f) return;
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    fprintf(f, "[%ld.%03ld] ", (long)ts.tv_sec, ts.tv_nsec / 1000000L);
    va_list ap;
    va_start(ap, fmt);
    vfprintf(f, fmt, ap);
    va_end(ap);
    fputc('\n', f);
    fclose(f);
}
#else
#define ovdbg(...) ((void)0)
#endif

/* 把当前主内容（队列曲目或直连内容）存进 g_stash，返回 1 表示 stash 已有效。
 * 只在引擎真的在播/暂停（status 1/2）时才存：空闲（0）时队列里还留着上一首的
 * URL（stop 不清队列），若照样 stash，overlay_finish / wakeup stop 会把它
 * “恢复”成正在播放——表现为空队列下语音调音量/播报时凭空放起音乐
 *（2026-12-06 实机复现）。overlay_start 与 wakeup_start 共用。 */
static int stash_current(void) {
    if (g_stash.valid) return 1;
    int cur_status = engine_get_status();
    if (cur_status != 1 && cur_status != 2) return 0;
    const char *cur = queue_current_url(&g_q);
    if (cur && *cur) {
        /* 恢复时必须仍带 auth：App 内容播到一半被 TTS 打断，
         * 存裸 locator 会让恢复那一下 401（实测 303 时代就靠这个串）。
         * 注意 auth_url 在 need_auth=0（我们推的 locator 即如此）时
         * 原样返回入参、不写 out，必须显式拷贝——否则 g_stash.url
         * 空串，overlay_finish 的 engine_play_url("") 静默返回，
         * 报时结束后主曲永远恢复不了（服务端判停→重下整窗→从头播）。
         * su == g_stash.url 时是 auth_url 已写入 out，不能重叠 snprintf。 */
        const char *su = auth_url(cur, g_q.items[g_q.index].auth,
                                  g_stash.url, sizeof(g_stash.url));
        if (su != g_stash.url)
            snprintf(g_stash.url, sizeof(g_stash.url), "%s", su ? su : "");
        snprintf(g_stash.source, sizeof(g_stash.source), "%s", g_source);
        snprintf(g_stash.audio_type, sizeof(g_stash.audio_type), "%s", g_audio_type);
        snprintf(g_stash.audio_id, sizeof(g_stash.audio_id), "%s", st.audio_id);
        g_stash.position_ms = engine_get_time_ms();
        g_stash.status = cur_status;
        g_stash.media_type = st.media_type;
        g_stash.direct = 0;
        g_stash.valid = 1;
        ovdbg("stash(q): src=%s status=%d pos=%d aid=%s",
              g_stash.source, g_stash.status, g_stash.position_ms, g_stash.audio_id);
        return 1;
    }
    if (g_direct && g_cur_url[0]) {
        /* 直播/TTS 打断直连内容：位置 0 = 恢复时重发 URL 追直播边缘 */
        snprintf(g_stash.url, sizeof(g_stash.url), "%s", g_cur_url);
        snprintf(g_stash.source, sizeof(g_stash.source), "%s", g_source);
        snprintf(g_stash.audio_type, sizeof(g_stash.audio_type), "%s", g_audio_type);
        snprintf(g_stash.audio_id, sizeof(g_stash.audio_id), "%s", st.audio_id);
        g_stash.position_ms = url_is_live(g_cur_url) ? 0 : engine_get_time_ms();
        g_stash.status = cur_status;
        g_stash.media_type = st.media_type;
        g_stash.direct = 1;
        g_stash.valid = 1;
        ovdbg("stash(d): src=%s status=%d pos=%d", g_stash.source, g_stash.status,
              g_stash.position_ms);
        return 1;
    }
    return 0;
}

static int overlay_start(const char *url, int media_type, const char *audio_id) {
    if (!url || !*url) return 0;
    overlay_queue_clear();
    int cur_status = engine_get_status();
    ovdbg("start: cur_status=%d g_source=%s stash.valid=%d qcnt=%d",
          cur_status, g_source, g_stash.valid, g_q.count);
    /* 3 = 已经处于覆盖层/过渡态：保留最早的 stash，绝不把 TTS 自己当原内容。 */
    if (g_stash.valid) {
        /* 引擎已经停了，旧 stash 不再有意义（别在 TTS 结束后复活它）。
         * 例外：唤醒避让期间引擎停着正是 wakeup 干的，stash 里是 wakeup
         * 要恢复的主曲——此时不能作废（play_wakeup_first 就是 start 后
         * 紧跟着一条 type=1，走到这里引擎必为 0）。 */
        if (cur_status == 0 && !g_wakeup) g_stash.valid = 0;
    } else {
        stash_current();
    }
    g_direct = 0;
    g_live_paused = 0;
    engine_stop();
    engine_play_url(url);
    snprintf(st.audio_id, sizeof(st.audio_id), "%s", audio_id ? audio_id : "");
    st.media_type = media_type;
    st.status = 1;
    g_overlay = 1;
    reset_edge();
    return 1;
}

/* 覆盖层队列里还有下一段时接着播，返回 1；队空返回 0 交给 overlay_finish 收尾。 */
static int overlay_play_queued(void) {
    if (g_ovq_len <= 0) return 0;
    struct ov_item it = g_ovq[0];
    g_ovq_len--;
    if (g_ovq_len > 0)
        memmove(&g_ovq[0], &g_ovq[1], (size_t)g_ovq_len * sizeof(g_ovq[0]));
    engine_stop();
    engine_play_url(it.url);
    snprintf(st.audio_id, sizeof(st.audio_id), "%s", it.audio_id);
    st.media_type = it.media_type;
    st.status = 1;
    g_overlay = 1;
    g_alarm = it.alarm;
    if (it.alarm)
        snprintf(g_alarm_url, sizeof(g_alarm_url), "%s", it.url);
    reset_edge();
    return 1;
}

/* 覆盖层/唤醒结束后恢复主内容：直播会话 → 重开当前线路；否则按 g_stash
 * 恢复位置与播放/暂停态。overlay_finish 与 wakeup stop 共用
 *（调用方已清各自的标志并 engine_stop）。 */
static void restore_main_content(void) {
    /* 直播会话在跑时：恢复的是"当前线路"（可能已在覆盖层期间换过），不是旧 stash URL；
     * 若覆盖层开始前在切源/退避，则交回 live_resume_after_overlay 继续状态机。 */
    if (L.active && L.state != LS_STOPPED && L.state != LS_PAUSED) {
        snprintf(st.audio_id, sizeof(st.audio_id), "%s", L.audio_id);
        st.media_type = L.media_type;
        set_source("live", "MUSIC");
        g_stash.valid = 0;
        g_resume_seek_ms = -1;
        g_resume_pause = 0;
        live_resume_after_overlay();
        return;
    }
    if (!g_stash.valid) { ovdbg("finish: no-stash g_source=%s", g_source); return; }
    if (!g_stash.url[0]) {
        /* 不应发生（stash 失败即 valid=0）；留一条日志，别让恢复再次静默消失。 */
        fprintf(stderr, "overlay: stash url empty, skip restore\n");
        g_stash.valid = 0;
        return;
    }
    snprintf(st.audio_id, sizeof(st.audio_id), "%s", g_stash.audio_id);
    snprintf(g_cur_url, sizeof(g_cur_url), "%s", g_stash.url);
    st.media_type = g_stash.media_type;
    g_direct = g_stash.direct;
    if (g_stash.source[0])
        set_source(g_stash.source, g_stash.audio_type);
    int resume_status = g_stash.status;
    /* 暂停曲恢复**绝不能**「先开播再补暂停」：引擎 start 后要到 core=3 才吃
     * pause，pre_pause(+0x1c) 实测拦不住出声——歌曲开头会漏响一瞬
     * （2026-12-19 probe/prepause_probe.c 在 living 实测：prepared→pre_pause→
     * start 照样进 3、pos 前进）。改用 armed：prepare+seek 就绪但**不 start**，
     * 对外维持 status=2 / position=stash 位置，零漏声；用户按播放时
     * engine_resume 正常补 start，从 stash 位置落点（probe D 实证 seek 保留）。
     * 在播曲走同一条路：arm 完当场 resume，start 落点=seek 位，不再从 0 闪头。
     * arm 失败（URL 坏/prepare 报错）退回下面的旧路径。 */
    int arm_rc = engine_arm(g_stash.url, g_stash.position_ms);
    ovdbg("restore: arm_rc=%d resume_status=%d g_source=%s", arm_rc, resume_status, g_source);
    if (arm_rc == 0) {
        g_stash.valid = 0;
        g_resume_pause = 0;
        reset_edge();
        if (resume_status == 2) {
            st.status = 2;
            st.position_ms = g_stash.position_ms;
            g_resume_seek_ms = -1;
            return;
        }
        engine_resume();
        st.status = 1;
        /* 兜底：prepared 阶段的 seek 对网络流不保证吃下，首拍若没落在 P 附近
         * 再补一次（落在位时 seek 同值是无害的，见 status_poll 的容差判断）。 */
        g_resume_seek_ms = g_stash.position_ms;
        /* 恢复主播放器要现拉 302 直链 + 缓冲（实测 2.5~4s，网络慢时更久），
         * 3s 窗口会漏出一帧 status=0 被服务端判"设备已停止"→ 重下整窗 → 当前曲从头播。
         * 这里放宽到 8s；effective_status expire 后照旧如实报 0，真失败仍能判停。 */
        gap_hold_ms(8000);
        return;
    }
    engine_play_url(g_stash.url);
    g_resume_seek_ms = g_stash.position_ms; /* 0 = 不 seek（直播追边缘） */
    g_resume_pause = (g_stash.status == 2);
    g_stash.valid = 0;
    reset_edge();
    /* 恢复主播放器要现拉 302 直链 + 缓冲（实测 2.5~4s，网络慢时更久），
     * 3s 窗口会漏出一帧 status=0 被服务端判"设备已停止"→ 重下整窗 → 当前曲从头播。
     * 这里放宽到 8s；effective_status expire 后照旧如实报 0，真失败仍能判停。 */
    gap_hold_ms(8000);
}

static void overlay_finish(void) {
    g_overlay = 0;
    engine_stop();
    ovdbg("finish: valid=%d src=%s status=%d pos=%d L=%d wakeup=%d",
          g_stash.valid, g_stash.source, g_stash.status, g_stash.position_ms, L.active,
          g_wakeup);
    if (g_alarm_vol_active) {
        volume_set_percent(g_alarm_prev_vol);
        g_alarm_vol_active = 0;
    }
    /* 唤醒避让仍 active：主内容正被对话抑制（wakeup stop 才会统一恢复）。
     * 这里提前恢复 = 对话还没结束音乐就响了（play_wakeup_first 的开场白
     * 一播完主曲立刻盖过 mipns 的对话音频——唤醒避让修复前的经典症状）。 */
    if (g_wakeup) return;
    restore_main_content();
}

/* ---------------- 唤醒避让（player_wakeup） ---------------- */

/* 唤醒开始（固件 /bin/wakeup.sh：play_wakeup / play_wakeup_first /
 * play_wakeup_oneshot / multirounds 都发 action=start）：抑制主内容。
 * 对齐原厂 wakeup 状态机（rootfs1 反汇编 0x15c20 → 0x1e044）：置 is_wakeup、
 * lock_start、按当前曲目类型暂停/避让。
 * - TTS/播报正占用引擎（g_overlay）：主内容已在 stash（或本无主内容），
 *   wakeup 只置「延迟恢复」标记，不动 stash 与引擎；
 * - 否则引擎在播/暂停：stash 主内容并停引擎。reset_edge 防止这次主动停
 *   被 status_poll 当成「自然播完」而误触发自动接歌（= 屏蔽自动续播）。
 * 重复 start 幂等：不覆盖已有 stash。 */
static void wakeup_start(const char *source) {
    if (g_wakeup) return;
    g_wakeup = 1;
    ovdbg("wakeup start: source=%s overlay=%d status=%d stash=%d",
          source ? source : "", g_overlay, engine_get_status(), g_stash.valid);
    if (g_overlay) return;
    int cur = engine_get_status();
    if (cur == 1 || cur == 2) {
        stash_current();
        engine_stop();
        reset_edge();
    }
}

/* 唤醒结束（ready / ready_delay / continous_md_end / stop）：从原位置恢复主内容，
 * 对齐原厂 restoreCurrentPlayer（位置/播放态/暂停态都按 stash 还原）。
 * TTS 还在播 → 交给 overlay_finish（它结束时 g_wakeup 已清，会正常恢复）；
 * 无 stash（主内容本就没被抑制）→ 什么都不做，绝不复活队列残留。 */
static void wakeup_stop(void) {
    if (!g_wakeup) return;
    g_wakeup = 0;
    ovdbg("wakeup stop: overlay=%d stash=%d", g_overlay, g_stash.valid);
    if (g_overlay || !g_stash.valid) return;
    engine_stop();
    reset_edge();
    restore_main_content();
}

/* ---------------- 只读 handler ---------------- */
static int h_test(struct ubus_context *ctx, struct ubus_object *obj,
                  struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code(ctx, req, 0);
    return 0;
}

static int h_get_play_status(struct ubus_context *ctx, struct ubus_object *obj,
                             struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code_info(ctx, req, 0, play_status_json());
    return 0;
}

static int h_play_status(struct ubus_context *ctx, struct ubus_object *obj,
                         struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code_info(ctx, req, 0, status_json());
    return 0;
}

static int h_mdc_status(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_reset();
    blobmsg_add_u32(&g_buf, "code", 0);
    blobmsg_add_u8(&g_buf, "status", 0);
    reply_finish(ctx, req);
    return 0;
}

static int h_latest_playlist(struct ubus_context *ctx, struct ubus_object *obj,
                             struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code_info(ctx, req, 0, "");
    return 0;
}

static int h_led_status(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_reset();
    blobmsg_add_u32(&g_buf, "code", 0);
    blobmsg_add_u32(&g_buf, "info", (uint32_t)st.led_status);
    reply_finish(ctx, req);
    return 0;
}

static int h_dlna_status(struct ubus_context *ctx, struct ubus_object *obj,
                         struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    int v = read_cfg_int(DLNA_SWITCH_CFG);
    if (v >= 0) st.dlna_status = (v == 1);
    reply_reset();
    blobmsg_add_u32(&g_buf, "code", 0);
    blobmsg_add_u8(&g_buf, "info", (uint8_t)(st.dlna_status ? 1 : 0));
    reply_finish(ctx, req);
    return 0;
}

static int h_context(struct ubus_context *ctx, struct ubus_object *obj,
                     struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code_info(ctx, req, 0, context_json());
    return 0;
}

static int h_shutdown_timer(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code_info(ctx, req, 0, "{ \"type\": 0 }");
    return 0;
}

static int h_media_volume(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    int v = volume_get_alsa();
    if (v < 0) v = read_cfg_int(VOLUME_CFG);
    if (v < 0) v = 0;
    reply_reset();
    blobmsg_add_u32(&g_buf, "volume", (uint32_t)v);
    reply_finish(ctx, req);
    return 0;
}

static int h_alarm_volume(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    int v = read_cfg_int(ALARM_VOLUME_CFG);
    if (v < 0) v = st.alarm_volume;
    reply_reset();
    blobmsg_add_u32(&g_buf, "volume", (uint32_t)v);
    reply_finish(ctx, req);
    return 0;
}

static int h_private_fm(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code(ctx, req, 0);
    return 0;
}

static int h_reset(struct ubus_context *ctx, struct ubus_object *obj,
                   struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    st.status = 0;
    reply_code(ctx, req, 0);
    return 0;
}

/* ---------------- 写 handler（片 1 只更新内存） ---------------- */
#define PARSE(pol, maxn) \
    struct blob_attr *tb[maxn] = {0}; \
    if (msg) blobmsg_parse(pol, maxn, tb, blob_data(msg), blob_len(msg))

static int h_wakeup(struct ubus_context *ctx, struct ubus_object *obj,
                    struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_wakeup, __W_MAX);
    if (!tb[W_ACTION]) { reply_code(ctx, req, 1); return 0; }
    const char *act = blobmsg_get_string(tb[W_ACTION]);
    const char *src = tb[W_SOURCE] ? blobmsg_get_string(tb[W_SOURCE]) : "";
    if (!act || !*act) { reply_code(ctx, req, 1); return 0; }

    /* 唤醒避让（对齐原厂 wakeup 状态机：rootfs1 反汇编方法表 0x31950 →
     * handler 0x15c20 → 0x1e044，字符串印证 is_set_wakeup / lock_start /
     * restoreCurrentPlayer）。固件 /bin/wakeup.sh 在唤醒/多轮开始发
     * action=start（play_wakeup / play_wakeup_first / play_wakeup_oneshot /
     * multirounds→multistart），对话结束发 action=stop（ready /
     * ready_delay / continous_md_end / stop）。壳此前在此空转回 0，
     * 整个「听 + 想」阶段背景音乐照常播（2026-12-22 修复）。 */
    if (!strcmp(act, "start") || !strcmp(act, "multistart")) {
        wakeup_start(src);
    } else if (!strcmp(act, "stop")) {
        wakeup_stop();
    } else if (!strcmp(act, "stopalarm")) {
        /* wakeup.sh 不调它（原厂有这一支：停闹钟响铃）。壳的闹钟也走
         * 覆盖层机制：停 = 结束覆盖层；唤醒仍 active 时 overlay_finish
         * 会延迟恢复主内容（与 TTS 语义一致）。 */
        if (g_alarm) { g_alarm = 0; overlay_finish(); }
    } else {
        reply_code(ctx, req, 1);
        return 0;
    }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_play_operation(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_operation, __O_MAX);
    if (!tb[O_MEDIA] || !tb[O_ACTION]) { reply_code(ctx, req, 1); return 0; }
    const char *act = blobmsg_get_string(tb[O_ACTION]);
    const char *media = blobmsg_get_string(tb[O_MEDIA]);
    if (!act || !*act) { reply_code(ctx, req, 2); return 0; }

    /* 原厂契约（MEDIAPLAYER-CONTRACT.md §4）：
     * AIVS 或语音 Agent 发起多轮连续追问对话时，通知麦克风阵列开麦。 */
    if (!strcmp(media, "expectSpeech") || !strcmp(act, "expectSpeech")) {
        system("ubus -t 1 call pnshelper event_notify '{\"src\":0,\"event\":0}' >/dev/null 2>&1 &");
        reply_code(ctx, req, 0);
        return 0;
    }

    if (!strcasecmp(act, "pause")) {
        if (L.active && !g_overlay && L.state != LS_STOPPED && L.state != LS_PAUSED) {
            /* 直播暂停 = 停拉流（不是把流冻在缓冲位置）；暂停期间不跑自动切源 */
            L.gen++;
            live_http_abort();
            engine_stop();
            reset_edge();
            L.state = LS_PAUSED;
            g_direct = 0;
            g_live_paused = 1;
            st.status = 0;
        } else if (g_direct && url_is_live(g_cur_url)) {
            engine_stop();
            g_live_paused = 1;
        } else if (engine_get_status() == 1) {
            engine_pause();
        }
    } else if (!strcasecmp(act, "play") || !strcasecmp(act, "continueplaying")) {
        if (L.active && !g_overlay && L.state == LS_PAUSED) {
            /* 恢复用当前线路地址重开（HLS 追最新边缘）；过期则由看门狗触发换源 */
            live_start_index(L.index);
        } else if (g_live_paused && g_cur_url[0]) {
            engine_play_url(g_cur_url); /* 重发同一 m3u8，HLS 滑到最新边缘 */
            g_live_paused = 0;
        } else if (engine_get_status() == 2) {
            /* armed 管线若已死（stop/播完边沿），resume 会失败——退回重新起播，
             * 否则按钮看着没反应（服务端 startack 拿不到认领证据只会报失败，救不回）。 */
            if (engine_resume() != 0 && !g_overlay && g_q.count > 0)
                start_current();
        } else if (engine_get_status() == 0 && !g_overlay && g_q.count > 0) {
            /* 契约：play 的语义是“2/3 恢复，否则 play()”。
             * 设备被停成 0（TTS 收尾、外部 stop）时，用户点播放必须能重新起播，
             * 否则按钮看起来完全没反应（2026-12-06 实机复现）。 */
            start_current();
        }
    } else if (!strcasecmp(act, "toggle")) {
        /* 原厂契约 §4：toggle = 1→暂停、2→恢复、3→恢复（我们这里 3 是过渡态，
         * 不去打断；0 且队列非空时按“重新播放当前曲”处理）。
         * 机身按键（mphelper play_toggle）走的就是 action=toggle，缺了它按键
         * 会被静默忽略（2026-12-06 实机复现）。直播要按“停拉流/重发 m3u8”处理，
         * 否则会把 HLS 冻在缓冲区位置。 */
        int stt = engine_get_status();
        if (L.active && !g_overlay) {
            if (L.state == LS_PLAYING || L.state == LS_SWITCHING || L.state == LS_BACKOFF) {
                L.gen++;
                live_http_abort();
                engine_stop();
                reset_edge();
                L.state = LS_PAUSED;
                g_direct = 0;
                g_live_paused = 1;
                st.status = 0;
            } else if (L.state == LS_PAUSED) {
                live_start_index(L.index);
            }
        } else if (g_direct && url_is_live(g_cur_url) && !g_overlay) {
            if (stt == 1) {
                engine_stop();
                g_live_paused = 1;
            } else if (g_live_paused) {
                engine_play_url(g_cur_url);
                g_live_paused = 0;
            }
        } else if (stt == 1) {
            engine_pause();
        } else if (stt == 2) {
            if (engine_resume() != 0 && !g_overlay && g_q.count > 0)
                start_current(); /* 同 play：armed 已死时重新起播 */
        } else if (stt == 0 && g_q.count > 0) {
            start_current();
        }
    } else if (!strcasecmp(act, "stop")) {
        g_live_paused = 0;
        g_gap_until = 0; /* 主动停止：过渡窗口作废，如实报 0 */
        overlay_queue_clear();
        /* 用户主动停止接管一切：唤醒避让一并作废（对话结束后不再恢复旧主曲）。 */
        g_wakeup = 0;
        if (g_alarm) {
            g_alarm = 0;
            overlay_finish();
        } else if (L.active) {
            /* 用户主动停：显式标记 stopped，服务端据此 halted，不再猜 */
            L.gen++;
            live_http_abort();
            L.state = LS_STOPPED;
            L.tried_mask = 0;
            g_direct = 0;
            g_overlay = 0;
            g_stash.valid = 0;
            g_resume_seek_ms = -1;
            engine_stop();
        } else {
            g_direct = 0;
            g_overlay = 0;
            g_stash.valid = 0;
            g_resume_seek_ms = -1;
            engine_stop();
        }
    } else if (!strcasecmp(act, "next")) {
        if (queue_next(&g_q) == 0) {
            start_current();
            maybe_loadmore(); /* 提前一批，避免末曲尾部空档 */
        }
    } else if (!strcasecmp(act, "prev")) {
        if (queue_prev(&g_q) == 0) start_current();
    } else if (!strcasecmp(act, "startover")) {
        engine_seek_ms(0);
        engine_pause();
    }
    st.status = engine_get_status();
    reset_edge();
    reply_code(ctx, req, 0);
    return 0;
}

static int h_play_url(struct ubus_context *ctx, struct ubus_object *obj,
                      struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_play_url, __U_MAX);
    if (!tb[U_URL] || !tb[U_TYPE]) { reply_code(ctx, req, 1); return 0; }
    int type = (int)blobmsg_get_u32(tb[U_TYPE]);
    if (type > 19) type = 1;
    const char *url = blobmsg_get_string(tb[U_URL]);
    if (!url || !*url) { reply_code(ctx, req, 120); return 0; }
    const char *aid = tb[U_ID] ? blobmsg_get_string(tb[U_ID]) : "";
    const char *media = tb[U_MEDIA] ? blobmsg_get_string(tb[U_MEDIA]) : "";
    /* 原厂契约：player_play_url 的 auth(Boolean) 表示「给这条 URL 拼设备授权」。
     * App 的单曲直连走这条路时必须拼，否则 cp_resource_locator 401。 */
    int need_auth = tb[U_AUTH] ? blobmsg_get_bool(tb[U_AUTH]) : 0;
    char aurl[QT_URL_MAX];
    const char *play = auth_url(url, need_auth, aurl, sizeof(aurl));

    /* 直播（m3u8）优先于覆盖层判定：服务端 PlayType 默认 1，若先按 type==1 判成
     * TTS 覆盖层，直播会被记成 source=tts/overlay=1 且丢掉暂停/恢复语义。 */
    if (url_is_live(url)) {
        const char *sources = tb[U_LIVE_SOURCES] ? blobmsg_get_string(tb[U_LIVE_SOURCES]) : "";
        const char *lkey = tb[U_LIVE_KEY] ? blobmsg_get_string(tb[U_LIVE_KEY]) : "";
        overlay_cancel();
        queue_init(&g_q); /* 清掉遗留音乐队列：停直播后按机键播放不该复活旧歌单 */
        set_source("live", "MUSIC");
        loadmore_set_source(&g_lm, LM_NONE); /* 直播不参与队列续页 */
        live_session_start(aid, type, play, sources, lkey);
        if (L.state == LS_STOPPED) { reply_code(ctx, req, 120); return 0; }
        reply_code(ctx, req, 0);
        return 0;
    }

    int is_overlay = (type == 1 || type == 11 ||
                      !strcmp(media, "alarm") || !strcmp(media, "chimehourly"));
    if (is_overlay) {
        /* 覆盖层来源：报时属于播报（TTS），alarmmd 的循环响铃才是 alarm。
         * 先起播再改 source —— overlay_start 要拿改动前的 source 存进 stash，
         * 否则恢复时无法还原（见 stash_state 注释）。 */
        if (overlay_start(play, type, aid))
            set_source(!strcmp(media, "alarm") ? "alarm" : "tts", "TTS");
        if (!strcmp(media, "alarm")) {
            g_alarm = 1;
            snprintf(g_alarm_url, sizeof(g_alarm_url), "%s", play);
            alarm_volume_apply(0); /* play_url 无 volume 参数，回退 st.alarm_volume */
        } else {
            g_alarm = 0;
            if (!strcmp(media, "chimehourly"))
                alarm_volume_apply(0); /* 整点报时也用闹钟档位，但不循环 */
        }
    } else {
        overlay_cancel();
        set_source("url", "MUSIC");
        loadmore_set_source(&g_lm, LM_NONE); /* 单 URL 不参与队列续页 */
        snprintf(st.audio_id, sizeof(st.audio_id), "%s", aid ? aid : "");
        st.media_type = type;
        g_direct = 1;
        g_live_paused = 0;
        snprintf(g_cur_url, sizeof(g_cur_url), "%s", play);
        int rc = engine_play_url(play);
        st.status = rc == 0 ? 1 : 0;
        reset_edge();
        if (rc != 0) { reply_code(ctx, req, 120); return 0; }
    }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_led_status(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_status, __L_MAX);
    if (!tb[L_STATUS]) { reply_code(ctx, req, 1); return 0; }
    st.led_status = (int)blobmsg_get_u32(tb[L_STATUS]);
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_led_action(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_action, __LA_MAX);
    if (!tb[LA_ACTION]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_dlna_status(struct ubus_context *ctx, struct ubus_object *obj,
                             struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_status, __L_MAX);
    if (!tb[L_STATUS]) { reply_code(ctx, req, 1); return 0; }
    st.dlna_status = (int)blobmsg_get_u32(tb[L_STATUS]);
    if (st.dlna_status) {
        set_source("dlna", "MUSIC");
        loadmore_set_source(&g_lm, LM_NONE);
    }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_position(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_position, __P_MAX);
    if (!tb[P_POS]) { reply_code(ctx, req, 1); return 0; }
    st.position_ms = (int)blobmsg_get_u32(tb[P_POS]);
    engine_seek_ms(st.position_ms);
    reset_edge();
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_loop(struct ubus_context *ctx, struct ubus_object *obj,
                      struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_loop, __LP_MAX);
    if (!tb[LP_TYPE]) { reply_code(ctx, req, 1); return 0; }
    st.loop_type = (int)blobmsg_get_u32(tb[LP_TYPE]);
    g_q.loop_type = st.loop_type;
    reply_code(ctx, req, 0);
    return 0;
}

/* payload 里的 play_behavior 决定这次是整体换窗还是增量追加：
 * 只有 REPLACE_ALL（含缺省）才让在途取批结果作废。 */
static int music_behavior_is_replace(const char *music) {
    cJSON *root = cJSON_Parse(music);
    if (!root) return 1;
    cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
    if (!payload) payload = root;
    const cJSON *b = cJSON_GetObjectItemCaseSensitive(payload, "play_behavior");
    int repl = !(cJSON_IsString(b) && b->valuestring &&
                 (!strcasecmp(b->valuestring, "APPEND") ||
                  !strcasecmp(b->valuestring, "INSERT_FRONT")));
    cJSON_Delete(root);
    return repl;
}

/* 来源判定不能只看 list_params：DLNA 渲染器下发的 AIVS payload 没有
 * list_params，会被误记成 source=music，服务端 external.go 按 source 精确
 * 分流，于是 DLNA 内容被当成自有音乐队列（2026-12-21 排查 DLNA 无法
 * 起播时顺带发现）。payload 里 item_id.cp.name="dlna" 是明确标识。 */
static const char *payload_source(const char *music) {
    if (queue_payload_has_list_params(music)) return "app";
    if (!music) return "music";
    cJSON *root = cJSON_Parse(music);
    if (!root) return "music";
    const char *src = "music";
    cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
    if (!payload) payload = root;
    cJSON *items = cJSON_GetObjectItemCaseSensitive(payload, "audio_items");
    if (cJSON_IsArray(items)) {
        cJSON *it = cJSON_GetArrayItem(items, 0);
        cJSON *item_id = it ? cJSON_GetObjectItemCaseSensitive(it, "item_id") : NULL;
        cJSON *cp = item_id ? cJSON_GetObjectItemCaseSensitive(item_id, "cp") : NULL;
        cJSON *nm = cp ? cJSON_GetObjectItemCaseSensitive(cp, "name") : NULL;
        if (cJSON_IsString(nm) && nm->valuestring &&
            !strcasecmp(nm->valuestring, "dlna"))
            src = "dlna";
    }
    cJSON_Delete(root);
    return src;
}

static int h_play_music(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_play_music, __M_MAX);
    if (!tb[M_MUSIC]) { reply_code(ctx, req, 1); return 0; }
    const char *music = blobmsg_get_string(tb[M_MUSIC]);

    int was_playing = (engine_get_status() == 1 || engine_get_status() == 2);
    char old_id[QT_ID_MAX] = "";
    if (g_q.count > 0 && g_q.index >= 0 && g_q.index < g_q.count)
        snprintf(old_id, sizeof(old_id), "%s", g_q.items[g_q.index].audio_id);

    int repl = music_behavior_is_replace(music);
    int n = queue_apply_payload(&g_q, music, NULL);
    if (n < 0) { reply_code(ctx, req, 1); return 0; }
    st.loop_type = g_q.loop_type;
    /* 来源必须显式记下来：App 的 19 位 audio_id 走云端 matool，
     * 我们自己的 /s/<id> 走服务端 window 端点，不能混。 */
    loadmore_from_payload(&g_lm, music, repl);
    live_session_reset();
    set_source(payload_source(music), "MUSIC");

    /* App 点播某一首时用 startaudioid 指定起始曲：列表通常已按该曲旋转，
     * 但契约允许不旋转，必须按 id 定位，不能一律从 index 0 起。 */
    if (tb[M_STARTID]) {
        int idx = queue_find_audio_id(&g_q, blobmsg_get_string(tb[M_STARTID]));
        if (idx >= 0) queue_set_index(&g_q, idx);
    }

    int same = old_id[0] && g_q.index < g_q.count &&
               !strcmp(g_q.items[g_q.index].audio_id, old_id);
    if (!was_playing || !same) start_current();
    reply_code(ctx, req, 0);
    return 0;
}

static void play_volume_tts(int pct) {
    char text[128];
    snprintf(text, sizeof(text), "好的，音量调到百分之%d", pct);
    char cmd[256];
    snprintf(cmd, sizeof(cmd), "ubus -t 2 call mibrain text_to_speech '{\"text\":\"%s\"}' 2>/dev/null", text);
    FILE *p = popen(cmd, "r");
    if (!p) return;
    char buf[512] = "";
    size_t n = fread(buf, 1, sizeof(buf) - 1, p);
    pclose(p);
    buf[n] = 0;

    char *p1 = strstr(buf, "\\\"path\\\":");
    if (!p1) p1 = strstr(buf, "\"path\":");
    if (!p1) return;
    char *u1 = strchr(p1, 'h');
    if (!u1) return;
    char url[256] = "";
    int ui = 0;
    while (*u1 && *u1 != '\"' && *u1 != '\\' && ui < (int)sizeof(url) - 1) {
        url[ui++] = *u1++;
    }
    url[ui] = 0;
    if (url[0] && overlay_start(url, 0, "volume_tts"))
        set_source("tts", "TTS");
}

static void trigger_volume_feedback(int silence) {
    /* 亮起单灯音量光效（LX05 是单灯硬件，原厂单灯型号按键/音量灯效为 12，1 秒自动消隐） */
    system("export LED_PARENT=player; /bin/show_led 12 >/dev/null 2>&1 &");
    /* 播放音量短提示音（独立 qplayer 通道，notifyvol 随媒体音量同值联动） */
    if (!silence) {
        system("ubus -t 1 call qplayer play '{\"play\":\"/usr/share/common_sound/volume.opus\"}' >/dev/null 2>&1 &");
    }
}

static int h_set_volume(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_set_volume, __V_MAX);
    if (!tb[V_VOLUME]) { reply_code(ctx, req, 1); return 0; }
    int v = (int)blobmsg_get_u32(tb[V_VOLUME]);
    if (v < 0) v = 0;
    if (v > 100) v = 100;
    const char *media = tb[V_MEDIA] ? blobmsg_get_string(tb[V_MEDIA]) : "";
    const char *type = tb[V_TYPE] ? blobmsg_get_string(tb[V_TYPE]) : "";
    if (!strcmp(media, "alarm") || !strcmp(type, "alarm")) {
        /* 闹钟音量是独立档位（0-100 百分比），只在响铃/预览时套用。
         * alarmd 发来的是 media="no_need", type="alarm"，必须同时判定 type，
         * 否则后台闹钟同步会把媒体音量误杀成 0。 */
        st.alarm_volume = v;
        write_cfg_int(ALARM_VOLUME_CFG, v);
        reply_code(ctx, req, 0);
        return 0;
    }
    st.volume = v;
    if (night_volume_active())
        volume_set_night_percent(v);
    else
        volume_set_percent(v);
    int silence = tb[V_SILENCE] ? blobmsg_get_bool(tb[V_SILENCE]) : 0;
    if (!strcmp(media, "mibrain") && !silence) {
        /* 原厂契约（MEDIAPLAYER-CONTRACT.md §8.1）：
         * 语音控制来源（media="mibrain"）调音时，通过 TTS 人声播报档位词 */
        play_volume_tts(v);
        system("export LED_PARENT=player; /bin/show_led 12 >/dev/null 2>&1 &");
    } else {
        /* 常规按键 / 远程调音：提示音（跟随媒体音量同值）+ 单灯音量光弧 */
        trigger_volume_feedback(silence);
    }
    schedule_persist_volume();
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_cont_volume(struct ubus_context *ctx, struct ubus_object *obj,
                             struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_cont_volume, __CV_MAX);
    if (!tb[CV_VOLUME]) { reply_code(ctx, req, 1); return 0; }
    int v = (int)blobmsg_get_u32(tb[CV_VOLUME]);
    if (v < 0) v = 0;
    if (v > 100) v = 100;
    const char *media = tb[CV_MEDIA] ? blobmsg_get_string(tb[CV_MEDIA]) : "";
    if (!strcmp(media, "alarm")) {
        st.alarm_volume = v;
        write_cfg_int(ALARM_VOLUME_CFG, v);
        reply_code(ctx, req, 0);
        return 0;
    }
    st.volume = v;
    if (night_volume_active())
        volume_set_night_percent(st.volume);
    else
        volume_set_percent(st.volume);
    trigger_volume_feedback(0);
    schedule_persist_volume();
    reply_code(ctx, req, 0);
    return 0;
}

static int h_modify_volume(struct ubus_context *ctx, struct ubus_object *obj,
                           struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_modify_volume, __MV_MAX);
    if (!tb[MV_UP] || !tb[MV_VALUE]) { reply_code(ctx, req, 1); return 0; }
    int val = (int)blobmsg_get_u32(tb[MV_VALUE]);
    if (val < 0) { reply_code(ctx, req, 1); return 0; }
    int up = (int)blobmsg_get_u32(tb[MV_UP]);
    const char *type = tb[MV_TYPE] ? blobmsg_get_string(tb[MV_TYPE]) : "";
    if (!strcmp(type, "alarm")) {
        st.alarm_volume += up ? val : -val;
        if (st.alarm_volume < 0) st.alarm_volume = 0;
        if (st.alarm_volume > 100) st.alarm_volume = 100;
        write_cfg_int(ALARM_VOLUME_CFG, st.alarm_volume);
        reply_code(ctx, req, 0);
        return 0;
    }
    st.volume += up ? val : -val;
    if (st.volume < 0) st.volume = 0;
    if (st.volume > 100) st.volume = 100;
    if (night_volume_active())
        volume_set_night_percent(st.volume);
    else
        volume_set_percent(st.volume);
    int silence = tb[MV_SILENCE] ? blobmsg_get_bool(tb[MV_SILENCE]) : 0;
    trigger_volume_feedback(silence);
    schedule_persist_volume();
    reply_code(ctx, req, 0);
    return 0;
}

/* player_retore_last_volume：ledserver 在开机后调用一次，按日夜方向恢复音量。
 *
 * 与原厂 restore_last_volume 的取舍一致：白天只调高、夜间只调低，避免任何
 * 方向上的「突然变响」；当前值已经满足就不动。 */
static int h_restore_volume(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    int night = night_volume_active();
    int saved = read_cfg_int(night ? NIGHT_VOLUME_CFG : VOLUME_CFG);
    int cur = volume_get_alsa();
    if (saved >= 0 && cur >= 0) {
        int apply = night ? (saved < cur) : (saved > cur);
        if (apply) {
            volume_set_alsa(saved);
            st.volume = volume_get_percent();
        }
    }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_play_index(struct ubus_context *ctx, struct ubus_object *obj,
                        struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_index, __I_MAX);
    if (!tb[I_INDEX]) { reply_code(ctx, req, 1); return 0; }
    int idx = (int)blobmsg_get_u32(tb[I_INDEX]);
    if (queue_set_index(&g_q, idx) != 0) { reply_code(ctx, req, 141); return 0; }
    start_current();
    reply_code(ctx, req, 0);
    return 0;
}

static int h_alarm_reminder(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code(ctx, req, 0); /* 原厂是空实现 */
    return 0;
}

static int h_play_resource(struct ubus_context *ctx, struct ubus_object *obj,
                           struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_resource, __R_MAX);
    if (!tb[R_MESSAGE]) { reply_code(ctx, req, 134); return 0; }
    const char *message = blobmsg_get_string(tb[R_MESSAGE]);
    const char *src = tb[R_SRC] ? blobmsg_get_string(tb[R_SRC]) : "";
    /* 报时/闹钟档位由 alarmd 作为独立 int 参数随调用下发；缺省回退 st.alarm_volume。 */
    int req_vol = tb[R_VOLUME] ? (int)blobmsg_get_u32(tb[R_VOLUME]) : 0;

    cJSON *root = cJSON_Parse(message);
    if (!root) { reply_code(ctx, req, 134); return 0; }
    cJSON *cmd = cJSON_GetObjectItemCaseSensitive(root, "command");
    if (!cJSON_IsArray(cmd)) { cJSON_Delete(root); reply_code(ctx, req, 135); return 0; }

    /* 先收集整条 message 里的 speak / audio_player，再按顺序播放：
     * 原厂把数组内每条依次播完（整点报时 = notify.opus 叮 + chime.mp3 语音）。 */
    struct ov_item items[OV_QUEUE_MAX];
    memset(items, 0, sizeof(items));
    int n_items = 0;
    cJSON *it = NULL;
    cJSON_ArrayForEach(it, cmd) {
        const cJSON *name = cJSON_GetObjectItemCaseSensitive(it, "name");
        const cJSON *dialog = cJSON_GetObjectItemCaseSensitive(it, "dialog_id");
        const cJSON *res = cJSON_GetObjectItemCaseSensitive(it, "resource");
        const char *n = cJSON_IsString(name) ? name->valuestring : "";
        const char *did = cJSON_IsString(dialog) ? dialog->valuestring : "";
        const char *url = NULL;
        if (cJSON_IsObject(res)) {
            const cJSON *u = cJSON_GetObjectItemCaseSensitive(res, "url");
            if (cJSON_IsString(u)) url = u->valuestring;
        }
        if (!url) continue;
        int is_speak = !strcmp(n, "speak");
        int is_ap = !strcmp(n, "audio_player");
        if ((!is_speak && !is_ap) || n_items >= OV_QUEUE_MAX) continue;
        struct ov_item *qi = &items[n_items++];
        snprintf(qi->url, sizeof(qi->url), "%s", url);
        snprintf(qi->audio_id, sizeof(qi->audio_id), "%s", did);
        qi->media_type = is_speak ? 1 : 0;
        /* 整点报时（speak）只应用档位不循环；alarm 的 audio_player 才循环响铃 */
        qi->alarm = (!is_speak && !strcmp(src, "alarm")) ? 1 : 0;
    }
    cJSON_Delete(root);
    int handled = 0;
    if (n_items > 0 && overlay_start(items[0].url, items[0].media_type, items[0].audio_id)) {
        set_source(!strcmp(src, "alarm") ? "alarm" : "tts", "TTS");
        g_alarm = items[0].alarm;
        if (items[0].alarm)
            snprintf(g_alarm_url, sizeof(g_alarm_url), "%s", items[0].url);
        if (!strcmp(src, "chimehourly") || !strcmp(src, "alarm"))
            alarm_volume_apply(req_vol);
        int i;
        for (i = 1; i < n_items; i++)
            overlay_queue_push(items[i].url, items[i].media_type,
                               items[i].audio_id, items[i].alarm);
        handled = 1;
    }
    reply_code(ctx, req, handled ? 0 : 1);
    return 0;
}

static int h_album_playlist(struct ubus_context *ctx, struct ubus_object *obj,
                            struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_album, __AP_MAX);
    int bad = (!tb[AP_TYPE] || !tb[AP_ID] || !tb[AP_OFF]);
    reply_code(ctx, req, bad ? 1 : 0);
    return 0;
}

static int h_play_command(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method; (void)msg;
    reply_code(ctx, req, 0);
    return 0;
}

static int h_media_control(struct ubus_context *ctx, struct ubus_object *obj,
                           struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_media_control, __MC_MAX);
    if (!tb[MC_PLAYER] || !tb[MC_ACTION]) { reply_code(ctx, req, 1); return 0; }
    const char *player = blobmsg_get_string(tb[MC_PLAYER]);
    if (player && (strstr(player, "bluetooth") || !strcasecmp(player, "bt")))
        set_source("bt", "MUSIC");
    else
        set_source("dlna", "MUSIC");
    loadmore_set_source(&g_lm, LM_NONE);
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_shutdown(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_shutdown, __S_MAX);
    if (!tb[S_ACTION]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_voip(struct ubus_context *ctx, struct ubus_object *obj,
                      struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_voip, __VOIP_MAX);
    if (!tb[VOIP_STATUS]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_quiet(struct ubus_context *ctx, struct ubus_object *obj,
                       struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_quiet, __Q_MAX);
    if (!tb[Q_QUIET]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_playrate(struct ubus_context *ctx, struct ubus_object *obj,
                          struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_rate, __PR_MAX);
    if (!tb[PR_RATE]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_aux(struct ubus_context *ctx, struct ubus_object *obj,
                 struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_aux, __AX_MAX);
    if (!tb[AX_OP]) { reply_code(ctx, req, 1); return 0; }
    reply_code(ctx, req, 0);
    return 0;
}

static int h_notify_mdplay(struct ubus_context *ctx, struct ubus_object *obj,
                           struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_notify_mdplay, __NM_MAX);
    if (!tb[NM_STATUS]) { reply_code(ctx, req, 1); return 0; }
    st.mdplay_status = (int)blobmsg_get_u32(tb[NM_STATUS]);
    if (tb[NM_TYPE]) st.mdplay_type = (int)blobmsg_get_u32(tb[NM_TYPE]);
    reply_code(ctx, req, 0);
    return 0;
}

static int h_set_mdplay_info(struct ubus_context *ctx, struct ubus_object *obj,
                             struct ubus_request_data *req, const char *method, struct blob_attr *msg) {
    (void)obj; (void)method;
    PARSE(pol_mdplay_info, __MI_MAX);
    reply_code(ctx, req, 0);
    return 0;
}

/* ---------------- 方法表 ---------------- */
static const struct ubus_method mp_methods[] = {
    UBUS_METHOD("player_wakeup", h_wakeup, pol_wakeup),
    UBUS_METHOD("player_play_operation", h_play_operation, pol_operation),
    UBUS_METHOD("player_play_url", h_play_url, pol_play_url),
    UBUS_METHOD("set_playled_status", h_set_led_status, pol_status),
    UBUS_METHOD("set_playled_action", h_set_led_action, pol_action),
    UBUS_METHOD("set_dlna_status", h_set_dlna_status, pol_status),
    UBUS_METHOD_NOARG("player_get_play_status", h_get_play_status),
    UBUS_METHOD_NOARG("player_play_status", h_play_status),
    UBUS_METHOD_NOARG("media_control_play_status", h_mdc_status),
    UBUS_METHOD_NOARG("player_play_private_fm", h_private_fm),
    UBUS_METHOD_NOARG("player_get_latest_playlist", h_latest_playlist),
    UBUS_METHOD_NOARG("get_playled_status", h_led_status),
    UBUS_METHOD_NOARG("get_dlna_status", h_dlna_status),
    UBUS_METHOD("player_set_positon", h_set_position, pol_position),
    UBUS_METHOD("player_set_loop", h_set_loop, pol_loop),
    UBUS_METHOD("player_play_music", h_play_music, pol_play_music),
    UBUS_METHOD("player_set_volume", h_set_volume, pol_set_volume),
    UBUS_METHOD("player_set_continuous_volume", h_set_cont_volume, pol_cont_volume),
    UBUS_METHOD("player_modify_volume", h_modify_volume, pol_modify_volume),
    UBUS_METHOD_NOARG("player_get_context", h_context),
    UBUS_METHOD("player_play_index", h_play_index, pol_index),
    UBUS_METHOD("player_play_alarm_reminder", h_alarm_reminder, pol_alarm_reminder),
    UBUS_METHOD("player_play_resource", h_play_resource, pol_resource),
    UBUS_METHOD("player_play_album_playlist", h_album_playlist, pol_album),
    UBUS_METHOD("player_play_commad", h_play_command, pol_command),
    UBUS_METHOD("media_control", h_media_control, pol_media_control),
    UBUS_METHOD("player_set_shutdown_timer", h_set_shutdown, pol_shutdown),
    UBUS_METHOD_NOARG("test", h_test),
    UBUS_METHOD_NOARG("get_shutdown_timer", h_shutdown_timer),
    UBUS_METHOD_NOARG("get_media_volume", h_media_volume),
    UBUS_METHOD_NOARG("get_alarm_volume", h_alarm_volume),
    UBUS_METHOD_NOARG("player_reset", h_reset),
    UBUS_METHOD_NOARG("player_retore_last_volume", h_restore_volume),
    UBUS_METHOD("set_voip_status", h_set_voip, pol_voip),
    UBUS_METHOD("set_player_quiet", h_set_quiet, pol_quiet),
    UBUS_METHOD("set_playrate", h_set_playrate, pol_rate),
    UBUS_METHOD("player_aux_operation", h_aux, pol_aux),
    UBUS_METHOD("notify_mdplay_status", h_notify_mdplay, pol_notify_mdplay),
    UBUS_METHOD("set_mdplay_info", h_set_mdplay_info, pol_mdplay_info),
};

static struct ubus_object_type mp_obj_type =
    UBUS_OBJECT_TYPE(MP_OBJECT_NAME, mp_methods);

static struct ubus_object mp_obj = {
    .name = MP_OBJECT_NAME,
    .type = &mp_obj_type,
    .methods = mp_methods,
    .n_methods = ARRAY_SIZE(mp_methods),
};

static struct uloop_timeout g_poll;

/* 上报体 = {"code":0,"info":"<player_get_play_status 的 info>"}，
 * 与 state_reporter.sh POST 的原始 ubus 回复同形，服务端 ParseStatus 直接吃。 */
static const char *report_body(void) {
    static char out[6144];
    cJSON *o = cJSON_CreateObject();
    if (!o) return "";
    cJSON_AddNumberToObject(o, "code", 0);
    cJSON_AddStringToObject(o, "info", play_status_json());
    char *s = cJSON_PrintUnformatted(o);
    cJSON_Delete(o);
    if (!s) return "";
    snprintf(out, sizeof(out), "%s", s);
    free(s);
    return out;
}

static void status_poll(struct uloop_timeout *t) {
    int raw = engine_get_raw_state();

    /* 自然播完：EndReached 事件（若厂商库发）或 Playing(3)→Stopped/Ended/Error 边沿 */
    int ended = engine_take_ended() ||
                (g_prev_raw == 3 && (raw == 5 || raw == 6 || raw == 7));
    g_prev_raw = raw;

    if (ended) {
        if (g_overlay) {
            if (g_alarm && g_alarm_url[0]) {
                engine_play_url(g_alarm_url); /* 闹钟循环响铃 */
                reset_edge();
                /* 循环响铃重放的是本地缓存文件，不走 302 现取直链，3s 足够；
                 * 且循环间隙短，不无故拉长过渡伪装以免掩盖真实的停止态。 */
                gap_hold();
            } else if (overlay_play_queued()) {
                /* 同一条 message 的下一段（如报时：叮 → 语音） */
            } else {
                overlay_finish(); /* TTS 结束 → 恢复主播放器 */
            }
        } else if (L.active && L.state == LS_PLAYING) {
            /* 直播会话：流结束/错误 → 设备侧自动换源（先拉最新线路） */
            live_fail_now("播放结束或错误");
        } else if (g_direct) {
            if (!g_live_paused) {
                /* 非直播直连：标停，等上层重新下发 */
                g_direct = 0;
                g_cur_url[0] = 0;
            }
        } else if (g_q.count > 0) {
            if (queue_next(&g_q) == 0) {
                start_current();
                maybe_loadmore(); /* 同上：离队尾 <=2 首时提前取下一批 */
            }
        }
        g_prev_raw = -1;
        raw = engine_get_raw_state();
    }

    /* >= 0 而非 > 0：-1 才是「无待恢复」哨兵。旧条件在 stash 位置=0 时
     * （刚起播就暂停）永远不成立，g_resume_pause 从未执行，音乐直接续播
     * （2026-12-19 与漏声同批修的雷）。arm 成功路径也可能挂兜底 seek：
     * 已落在目标附近就跳过，不做无谓的同值 seek。 */
    if (g_resume_seek_ms >= 0 && (raw == 3 || raw == 4)) {
        if (g_resume_seek_ms > 0) {
            int cur = engine_get_time_ms();
            if (cur < g_resume_seek_ms - 800 || cur > g_resume_seek_ms + 5000)
                engine_seek_ms(g_resume_seek_ms);
        }
        g_resume_seek_ms = -1;
        if (g_resume_pause) {
            engine_pause();
            g_resume_pause = 0;
        }
    }

    st.status = effective_status(engine_get_status());
    st.position_ms = engine_get_time_ms();
    st.duration_ms = engine_get_length_ms();
    if (!g_overlay && !g_direct && g_q.count <= 0)
        set_source("idle", "MUSIC");

    /* 直播看门狗：200ms 轮询里只做本地时间/位置比较；无进展 15s 触发换源。
     * 覆盖层（TTS/报时）与唤醒避让期间整体暂停，避免把抑制/覆盖层位置
     * 当成直播卡顿而误换源。 */
    if (L.active && !g_overlay && !g_wakeup) {
        long now = live_now_ms();
        if (L.state == LS_PLAYING) {
            if (st.position_ms != L.last_pos) {
                L.last_pos = st.position_ms;
                L.last_progress_at = now;
                if (L.stable_since == 0) L.stable_since = now;
            }
            if (L.stable_since && now - L.stable_since >= LIVE_STABLE_MS) {
                L.tried_mask = 0;
                L.backoff_step = 0;
                L.stable_since = now;
            }
            if (now - L.last_progress_at >= LIVE_STALL_MS)
                live_fail_now("播放无进展");
        } else if (L.state == LS_BACKOFF && now >= L.next_retry_at) {
            L.state = LS_SWITCHING;
            live_request_sources();
        }
    }

    if (report_active()) {
        char sig[64];
        live_report_sig(sig, sizeof(sig));
        report_check(st.status, st.volume, st.audio_id, st.position_ms, sig, report_body);
    }

    uloop_timeout_set(t, 200);
}

int main(int argc, char **argv) {
    const char *conf = "/data/etc/mediaplayer_shell.conf";
    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "-c") && i + 1 < argc) conf = argv[++i];
        /* 其余参数（procd 传的空选项等）忽略 */
    }
    signal(SIGPIPE, SIG_IGN);

    uloop_init();

    struct ubus_context *ctx = ubus_connect(NULL);
    if (!ctx) {
        fprintf(stderr, "ubus connect failed\n");
        return 1;
    }
    ubus_add_uloop(ctx);

    if (ubus_add_object(ctx, &mp_obj) != 0) {
        fprintf(stderr, "ubus_add_object(%s) failed\n", MP_OBJECT_NAME);
        return 1;
    }

    queue_init(&g_q);
    loadmore_init(&g_lm, &g_q, conf);
    g_lm.reset_window = reset_window_cb;
    live_init(conf);
    if (volume_init() == 0) {
        st.volume = volume_get_percent();
        st.origin_volume = st.volume;
    }
    st.alarm_volume = read_cfg_int(ALARM_VOLUME_CFG);
    if (st.alarm_volume < 0) st.alarm_volume = 0;
    g_vol_persist.cb = persist_volume_cb;
    if (report_init(conf) == 0)
        fprintf(stderr, "report: enabled -> %s\n", conf);
    else
        fprintf(stderr, "report: disabled\n");
    if (engine_init() == 0) {
        g_poll.cb = status_poll;
        uloop_timeout_set(&g_poll, 200);
    } else {
        fprintf(stderr, "mediaplayer-shell: engine unavailable, read-only mode\n");
    }

    fprintf(stderr, "mediaplayer-shell ready as '%s' (%d methods)\n",
            MP_OBJECT_NAME, (int)ARRAY_SIZE(mp_methods));
    uloop_run();
    engine_shutdown();
    return 0;
}
