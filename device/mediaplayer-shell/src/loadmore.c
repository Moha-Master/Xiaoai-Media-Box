/* 窗口续页统一状态机（详见 loadmore.h）。
 * LM_SERVER：http.c 的独立实例 GET /api/device/window；
 * LM_CLOUD ：fork/exec matool_get_loadmorev2_list，用 uloop_process_add 等 SIGCHLD。
 * 两条路的 items 都经 queue_append_tracks 落地；在途结果靠 gen 作废。 */
#include <ctype.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "cJSON.h"
#include "loadmore.h"

#ifndef LOADMORE_PURE
#include <fcntl.h>
#include <signal.h>
#include <sys/wait.h>
#include <unistd.h>

#include <libubox/uloop.h>

#include "http.h"

#define CLOUD_BIN "/usr/bin/matool_get_loadmorev2_list"
#define CLOUD_OUT "/tmp/xmb_lm.json"
#define CLOUD_TIMEOUT_MS 25000
#define GET_TIMEOUT_MS 8000

static struct http_txn LMHTTP;
static struct uloop_process LMPROC;
static struct uloop_timeout LMTIMER;
static char g_base_path[256];
static char g_window_url[256];
static char g_token[96];

static long mono_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long)ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}
#endif /* !LOADMORE_PURE */

static const char *jstr(const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    return cJSON_IsString(it) ? it->valuestring : NULL;
}

static long jlong(const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    if (!it) return 0;
    if (cJSON_IsNumber(it)) return (long)it->valuedouble;
    if (cJSON_IsString(it)) return atol(it->valuestring);
    return 0;
}

static int jbool(const cJSON *obj, const char *key) {
    return cJSON_IsTrue(cJSON_GetObjectItemCaseSensitive(obj, key)) ? 1 : 0;
}

const char *loadmore_source_name(const struct loadmore *lm) {
    switch (lm ? lm->src : LM_NONE) {
    case LM_SERVER: return "server";
    case LM_CLOUD:  return "cloud";
    default:        return "none";
    }
}

long loadmore_backoff_ms(int fails) {
    if (fails <= 1) return 5000;
    if (fails == 2) return 15000;
    return 60000;
}

int loadmore_drop_stale(const struct loadmore *lm, unsigned gen) {
    return gen != lm->gen || !lm->inflight;
}

const char *loadmore_derive_window_url(const char *report_url, const char *window_url,
                                       char *out, size_t n) {
    if (!out || n == 0) return NULL;
    out[0] = 0;
    if (window_url && *window_url) {
        snprintf(out, n, "%s", window_url);
        return out;
    }
    if (!report_url || strncmp(report_url, "http://", 7) != 0) return NULL;
    /* 只换 path，host/port/查询串原样沿用：
     * http://host:8907/api/device/state?speaker=living
     *   → http://host:8907/api/device/window?speaker=living
     * 不另存凭据，token 仍复用 report_token。 */
    const char *u = report_url + 7;
    const char *slash = strchr(u, '/');
    size_t auth_len = slash ? (size_t)(slash - u) : strlen(u);
    const char *query = strchr(report_url, '?');
    snprintf(out, n, "http://%.*s/api/device/window%s",
             (int)auth_len, u, query ? query : "");
    return out;
}

char *loadmore_quote_numeric_ids(const char *in, char *out, size_t n) {
    if (!in || !out || n == 0) return out;
    size_t j = 0;
    for (size_t i = 0; in[i]; ) {
        if (j + 12 >= n) break;
        /* 可能直接来自 matool 的 JSON，也可能来自外层 data 字符串（引号被转义成
         * \"audio_id\"）。只看键名本身，把前后的引号/反斜杠/空白原样保留。 */
        if (!strncmp(in + i, "audio_id", 8) &&
            (i == 0 || !isalnum((unsigned char)in[i - 1]))) {
            memcpy(out + j, in + i, 8);
            i += 8; j += 8;
            int escaped_key = 0; /* data 字符串里的 \"audio_id\"：新加的引号也要转义 */
            while (in[i] && (in[i] == '\\' || in[i] == '"' || in[i] == ' ' ||
                             in[i] == '\t' || in[i] == ':' || in[i] == '\n')) {
                if (j + 1 >= n) break;
                if (in[i] == '\\') escaped_key = 1;
                out[j++] = in[i++];
            }
            if (j + 4 >= n) break;
            if (in[i] == '-' || isdigit((unsigned char)in[i])) {
                if (escaped_key) out[j++] = '\\';
                out[j++] = '"';
                while (in[i] && (isdigit((unsigned char)in[i]) || in[i] == '-')) {
                    if (j + 2 >= n) break;
                    out[j++] = in[i++];
                }
                if (escaped_key) out[j++] = '\\';
                out[j++] = '"';
            } else {
                out[j++] = in[i++];
            }
        } else {
            out[j++] = in[i++];
        }
    }
    out[j] = 0;
    return out;
}

static int fill_track(struct qtrack *t, const cJSON *item, int server) {
    if (!cJSON_IsObject(item)) return 0;
    memset(t, 0, sizeof(*t));
    if (server) {
        const cJSON *aid = cJSON_GetObjectItemCaseSensitive(item, "audio_id");
        if (cJSON_IsString(aid) && aid->valuestring)
            snprintf(t->audio_id, sizeof(t->audio_id), "%s", aid->valuestring);
        else if (cJSON_IsNumber(aid))
            snprintf(t->audio_id, sizeof(t->audio_id), "%lld", (long long)aid->valuedouble);
        t->duration_ms = (int)jlong(item, "duration_ms");
    } else {
        const cJSON *item_id = cJSON_GetObjectItemCaseSensitive(item, "item_id");
        if (item_id) {
            const cJSON *aid = cJSON_GetObjectItemCaseSensitive(item_id, "audio_id");
            if (cJSON_IsString(aid) && aid->valuestring)
                snprintf(t->audio_id, sizeof(t->audio_id), "%s", aid->valuestring);
            else if (cJSON_IsNumber(aid))
                snprintf(t->audio_id, sizeof(t->audio_id), "%lld", (long long)aid->valuedouble);
            const cJSON *cp = cJSON_GetObjectItemCaseSensitive(item_id, "cp");
            if (cp) {
                const char *album = jstr(cp, "album_id");
                if (album) snprintf(t->album_id, sizeof(t->album_id), "%s", album);
            }
        }
    }
    const cJSON *stream = cJSON_GetObjectItemCaseSensitive(item, "stream");
    if (server) {
        /* 服务端 /api/device/window 的 items 是扁平形状：url/duration_ms 在顶层。 */
        const char *url = jstr(item, "url");
        if (url) snprintf(t->url, sizeof(t->url), "%s", url);
        t->duration_ms = (int)jlong(item, "duration_ms");
        t->auth = 0; /* 自建 /s/<id> 不需要设备 MIoT auth */
    } else if (stream) {
        const char *url = jstr(stream, "url");
        if (url) snprintf(t->url, sizeof(t->url), "%s", url);
        t->duration_ms = (int)jlong(stream, "duration_in_ms");
        t->auth = jbool(stream, "authentication");
    }
    const char *name = jstr(item, "name");
    if (name) {
        const char *artist = server ? jstr(item, "artist") : NULL;
        if (artist && *artist)
            snprintf(t->name, sizeof(t->name), "%s - %s", artist, name);
        else
            snprintf(t->name, sizeof(t->name), "%s", name);
    }
    t->media_type = 3; /* MUSIC */
    return t->url[0] && t->audio_id[0];
}

int loadmore_parse_cloud(const char *json, struct qtrack *out, int max, long *next_offset) {
    if (!json || !out || max <= 0) return -1;
    char quoted[32768];
    loadmore_quote_numeric_ids(json, quoted, sizeof(quoted));
    cJSON *root = cJSON_Parse(quoted);
    if (!root) return -1;
    long code = jlong(root, "code");
    const char *data = jstr(root, "data");
    if (code != 0 || !data) { cJSON_Delete(root); return -1; }
    cJSON *inner = cJSON_Parse(data);
    cJSON_Delete(root);
    if (!inner) return -1;
    if (next_offset) *next_offset = jlong(inner, "nextStartOffset");
    cJSON *items = cJSON_GetObjectItemCaseSensitive(inner, "items");
    int n = 0;
    if (cJSON_IsArray(items)) {
        const cJSON *it = NULL;
        cJSON_ArrayForEach(it, items) {
            if (n >= max) break;
            if (fill_track(&out[n], it, 0)) n++;
        }
    }
    cJSON_Delete(inner);
    return n;
}

int loadmore_parse_server(const char *json, struct qtrack *out, int max,
                          int *has_more, char *reason, size_t reason_n) {
    if (!json || !out || max <= 0) return -1;
    if (reason && reason_n) reason[0] = 0;
    if (has_more) *has_more = 0;
    cJSON *root = cJSON_Parse(json);
    if (!root) return -1;
    if (!jbool(root, "ok")) { cJSON_Delete(root); return -1; }
    const char *r = jstr(root, "reason");
    if (reason && reason_n && r) snprintf(reason, reason_n, "%s", r);
    if (has_more) *has_more = jbool(root, "has_more");
    cJSON *items = cJSON_GetObjectItemCaseSensitive(root, "items");
    int n = 0;
    if (cJSON_IsArray(items)) {
        const cJSON *it = NULL;
        cJSON_ArrayForEach(it, items) {
            if (n >= max) break;
            if (fill_track(&out[n], it, 1)) n++;
        }
    }
    cJSON_Delete(root);
    return n;
}

#ifndef LOADMORE_PURE

static char *trim(char *s) {
    while (*s == ' ' || *s == '\t') s++;
    size_t n = strlen(s);
    while (n && (s[n - 1] == '\n' || s[n - 1] == '\r' || s[n - 1] == ' ' || s[n - 1] == '\t'))
        s[--n] = 0;
    return s;
}

void loadmore_init(struct loadmore *lm, struct queue *q, const char *conf_path) {
    memset(lm, 0, sizeof(*lm));
    lm->src = LM_NONE;
    lm->count = 20;
    lm->q = q;
    lm->gen = 1;

    char report_url[256] = "";
    char window_url[256] = "";
    if (conf_path) {
        FILE *f = fopen(conf_path, "r");
        if (f) {
            char line[320];
            while (fgets(line, sizeof(line), f)) {
                char *eq = strchr(line, '=');
                if (!eq) continue;
                *eq = 0;
                char *k = trim(line);
                char *v = trim(eq + 1);
                if (!strcmp(k, "report_url")) snprintf(report_url, sizeof(report_url), "%s", v);
                else if (!strcmp(k, "window_url")) snprintf(window_url, sizeof(window_url), "%s", v);
                else if (!strcmp(k, "report_token")) snprintf(g_token, sizeof(g_token), "%s", v);
            }
            fclose(f);
        }
    }
    if (!loadmore_derive_window_url(report_url, window_url, g_window_url, sizeof(g_window_url))) {
        fprintf(stderr, "loadmore: no window_url (server transport disabled)\n");
        return;
    }
    if (http_client_init(&LMHTTP, g_window_url, g_token, GET_TIMEOUT_MS) != 0) {
        fprintf(stderr, "loadmore: window_url invalid (server transport disabled)\n");
        g_window_url[0] = 0;
        return;
    }
    /* 记录 URL 的 path+query 作为 GET 的基底，请求时再拼 &after=&n=。 */
    const char *u = g_window_url + 7;
    const char *slash = strchr(u, '/');
    snprintf(g_base_path, sizeof(g_base_path), "%s", slash ? slash : "/");
    lm->http = &LMHTTP;
    lm->http_ok = 1;
    fprintf(stderr, "loadmore: server transport -> %s\n", g_window_url);
}

void loadmore_bump_gen(struct loadmore *lm) {
    lm->gen++;
    if (!lm->inflight) return;
    lm->inflight = 0;
    if (lm->http && http_busy(&LMHTTP)) http_cancel(&LMHTTP);
    if (LMPROC.pid > 0) {
        kill(LMPROC.pid, SIGKILL);
        uloop_process_delete(&LMPROC);
        LMPROC.pid = 0;
    }
    uloop_timeout_cancel(&LMTIMER);
}

void loadmore_set_source(struct loadmore *lm, enum lm_source src) {
    if (lm->src == src) return;
    loadmore_bump_gen(lm);
    lm->src = src;
    lm->no_more = 0;
    lm->next_try_ms = 0;
    lm->fails = 0;
}

void loadmore_from_payload(struct loadmore *lm, const char *music, int replace) {
    if (replace) loadmore_bump_gen(lm);
    if (!music) return;
    cJSON *root = cJSON_Parse(music);
    if (!root) return;
    cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
    if (!payload) payload = root;
    lm->needs_loadmore = jbool(payload, "needs_loadmore");
    cJSON *lp = cJSON_GetObjectItemCaseSensitive(payload, "list_params");
    enum lm_source src = LM_SERVER;
    if (cJSON_IsObject(lp)) {
        const char *type = jstr(lp, "type");
        const char *id = jstr(lp, "listId");
        const char *origin = jstr(lp, "origin");
        long offset = jlong(lp, "loadmore_offset");
        if (type && id && *type && *id) {
            snprintf(lm->list_type, sizeof(lm->list_type), "%s", type);
            snprintf(lm->list_id, sizeof(lm->list_id), "%s", id);
            snprintf(lm->origin, sizeof(lm->origin), "%s", origin ? origin : "");
            lm->offset = offset;
            src = LM_CLOUD;
        }
    }
    cJSON_Delete(root);
    if (src == LM_SERVER && !lm->http_ok) src = LM_NONE;
    loadmore_set_source(lm, src);
    lm->no_more = 0;
    lm->next_try_ms = 0;
    lm->fails = 0;
}

void loadmore_reset(struct loadmore *lm) {
    loadmore_bump_gen(lm);
    lm->no_more = 0;
    lm->next_try_ms = 0;
    lm->fails = 0;
    lm->offset = 0;
    lm->list_id[0] = 0;
}

static void fetch_failed(struct loadmore *lm) {
    lm->inflight = 0;
    lm->fails++;
    lm->next_try_ms = mono_ms() + loadmore_backoff_ms(lm->fails);
    fprintf(stderr, "loadmore: fetch failed (%d), retry in %ldms\n",
            lm->fails, loadmore_backoff_ms(lm->fails));
}

static void fetch_ok(struct loadmore *lm) {
    lm->inflight = 0;
    lm->fails = 0;
    lm->next_try_ms = 0;
}

/* ---------------- LM_SERVER ---------------- */
static void on_server(struct http_txn *t, int ok, const char *body, size_t len, void *arg) {
    (void)t; (void)len;
    struct loadmore *lm = arg;
    unsigned gen = lm->req_gen;
    if (loadmore_drop_stale(lm, gen)) return;
    if (!ok) { fetch_failed(lm); return; }

    struct qtrack tmp[QT_MAX];
    int has_more = 0;
    char reason[32] = "";
    int n = loadmore_parse_server(body, tmp, QT_MAX, &has_more, reason, sizeof(reason));
    if (n < 0) { fetch_failed(lm); return; }
    if (!strcmp(reason, "unknown_after")) {
        /* 服务端已经重建队列：丢弃本轮，让主程序用当前曲重新整窗。 */
        lm->inflight = 0;
        lm->fails = 0;
        loadmore_reset(lm);
        if (lm->reset_window) lm->reset_window();
        return;
    }
    if (!strcmp(reason, "busy")) {
        /* 心动暂时给不出：不是到尾，下次换歌再拉。 */
        lm->inflight = 0;
        lm->fails = 0;
        lm->no_more = 0;
        lm->next_try_ms = 0;
        return;
    }
    if (!strcmp(reason, "queue_end") || !strcmp(reason, "empty") || n == 0) {
        lm->inflight = 0;
        lm->no_more = 1;
        lm->fails = 0;
        return;
    }
    int added = queue_append_tracks(lm->q, tmp, n, 0);
    fetch_ok(lm);
    lm->no_more = !has_more;
    fprintf(stderr, "loadmore: server +%d tracks (queue=%d)\n", added, lm->q->count);
}

static int start_server(struct loadmore *lm) {
    if (!lm->http_ok || !lm->q || lm->q->count <= 0) return -1;
    const char *after = lm->q->items[lm->q->count - 1].audio_id;
    char path[384];
    snprintf(path, sizeof(path), "%s%cafter=%s&n=%d", g_base_path,
             strchr(g_base_path, '?') ? '&' : '?', after, lm->count);
    lm->inflight = 1;
    lm->req_gen = lm->gen;
    if (http_get(&LMHTTP, path, on_server, lm) != 0) {
        lm->inflight = 0;
        return -1;
    }
    return 0;
}

/* ---------------- LM_CLOUD ---------------- */
/* uloop_process/uloop_timeout 都没有 priv 字段；本工程只有一个云端取批实例。 */
static struct loadmore *g_cloud_lm;

static void cloud_timeout(struct uloop_timeout *timo) {
    (void)timo;
    if (LMPROC.pid <= 0) return;
    kill(LMPROC.pid, SIGKILL);
    uloop_process_delete(&LMPROC);
    LMPROC.pid = 0;
    /* SIGCHLD 回调随后仍可能跑一次；先清 inflight，让它直接忽略。 */
    if (g_cloud_lm && g_cloud_lm->inflight)
        fetch_failed(g_cloud_lm);
    fprintf(stderr, "loadmore: matool timeout\n");
}

static void cloud_done(struct uloop_process *p, int ret) {
    (void)p;
    LMPROC.pid = 0;
    uloop_timeout_cancel(&LMTIMER);
    struct loadmore *lm = g_cloud_lm;
    if (!lm || loadmore_drop_stale(lm, lm->req_gen)) return;
    if (ret != 0) { fetch_failed(lm); return; }

    FILE *f = fopen(CLOUD_OUT, "r");
    if (!f) { fetch_failed(lm); return; }
    static char raw[32768];
    size_t n = fread(raw, 1, sizeof(raw) - 1, f);
    fclose(f);
    raw[n] = 0;
    struct qtrack tmp[QT_MAX];
    long next = 0;
    int got = loadmore_parse_cloud(raw, tmp, QT_MAX, &next);
    if (got < 0) { fetch_failed(lm); return; }
    if (got == 0) {
        lm->inflight = 0;
        lm->no_more = 1;
        lm->fails = 0;
        return;
    }
    int added = queue_append_tracks(lm->q, tmp, got, 0);
    fetch_ok(lm);
    lm->offset = next > 0 ? next : lm->offset + added;
    fprintf(stderr, "loadmore: cloud +%d tracks (offset=%ld, queue=%d)\n",
            added, lm->offset, lm->q->count);
}

static int start_cloud(struct loadmore *lm) {
    if (!lm->q || !lm->list_id[0] || !lm->list_type[0]) return -1;
    char off[32], cnt[16];
    snprintf(off, sizeof(off), "%ld", lm->offset);
    snprintf(cnt, sizeof(cnt), "%d", lm->count);

    unlink(CLOUD_OUT); /* 先删，避免读到上一轮残留 */
    pid_t pid = fork();
    if (pid < 0) return -1;
    if (pid == 0) {
        int fd = open(CLOUD_OUT, O_WRONLY | O_CREAT | O_TRUNC, 0600);
        if (fd >= 0) {
            dup2(fd, STDOUT_FILENO);
            close(fd);
        }
        execl(CLOUD_BIN, CLOUD_BIN, lm->list_type, lm->list_id,
              off, cnt, lm->origin, (char *)NULL);
        _exit(127);
    }
    g_cloud_lm = lm;
    LMPROC.pid = pid;
    LMPROC.cb = cloud_done;
    if (uloop_process_add(&LMPROC) != 0) {
        kill(pid, SIGKILL);
        LMPROC.pid = 0;
        return -1;
    }
    LMTIMER.cb = cloud_timeout;
    uloop_timeout_set(&LMTIMER, CLOUD_TIMEOUT_MS);
    lm->inflight = 1;
    lm->req_gen = lm->gen;
    return 0;
}

void loadmore_maybe(struct loadmore *lm) {
    if (!lm || lm->src == LM_NONE || lm->no_more || lm->inflight || !lm->q) return;
    if (lm->q->loop_type == 0) return; /* SINGLE 不续页 */
    if (lm->next_try_ms > mono_ms()) return;
    /* 当前曲之后还剩 >2 首就不急；到 2 首时提前取，避免末曲尾部空档。 */
    if (lm->q->count - lm->q->index - 1 > 2) return;
    if (lm->src == LM_SERVER ? start_server(lm) != 0 : start_cloud(lm) != 0)
        fetch_failed(lm);
}

#endif /* !LOADMORE_PURE */
