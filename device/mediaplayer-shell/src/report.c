/* 内置状态上报（详见 report.h）。触发语义对齐 scripts/state_reporter.sh：
 * 事件 / 位置异常 / 心跳；只有 2xx 才推进基线，失败退避 10 秒。
 *
 * HTTP 传输已抽到 http.c（父进程内非阻塞状态机，不 fork）。本文件只保留
 * 上报自己的节奏与基线判定；默认 8 秒超时、10 秒失败退避保持原样。 */
#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "http.h"
#include "report.h"

#define BODY_MAX 6144
#define POST_TIMEOUT_MS 8000

static struct {
    char url[256];
    char token[96];
    int hb_play;
    int hb_idle;
    int seek_tol;
    /* 基线（成功才推进） */
    char last_key[192];
    int last_pos;
    long last_sent;
    int first;
    /* 在途 POST 的待提交快照 */
    char pending_key[192];
    int pending_pos;
    long pending_start;
    long fail_retry_at;
} R = {
    .hb_play = 15,
    .hb_idle = 30,
    .seek_tol = 8000,
    .first = 1,
};

/* 状态上报独占一个 HTTP 事务；loadmore 用另一个实例，互不抢占。 */
static struct http_txn H;

static long mono_now(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long)ts.tv_sec;
}

static char *trim(char *s) {
    while (*s == ' ' || *s == '\t') s++;
    size_t n = strlen(s);
    while (n && (s[n - 1] == '\n' || s[n - 1] == '\r' || s[n - 1] == ' ' || s[n - 1] == '\t'))
        s[--n] = 0;
    return s;
}

int report_init(const char *conf_path) {
    FILE *f = fopen(conf_path, "r");
    if (!f) return -1;
    char line[320];
    while (fgets(line, sizeof(line), f)) {
        char *eq = strchr(line, '=');
        if (!eq) continue;
        *eq = 0;
        char *k = trim(line);
        char *v = trim(eq + 1);
        if (!strcmp(k, "report_url")) snprintf(R.url, sizeof(R.url), "%s", v);
        else if (!strcmp(k, "report_token")) snprintf(R.token, sizeof(R.token), "%s", v);
        else if (!strcmp(k, "hb_play")) R.hb_play = atoi(v);
        else if (!strcmp(k, "hb_idle")) R.hb_idle = atoi(v);
        else if (!strcmp(k, "seek_tol")) R.seek_tol = atoi(v);
    }
    fclose(f);
    if (http_client_init(&H, R.url, R.token, POST_TIMEOUT_MS) != 0) {
        R.url[0] = 0;
        return -1;
    }
    if (R.hb_play <= 0) R.hb_play = 15;
    if (R.hb_idle <= 0) R.hb_idle = 30;
    if (R.seek_tol <= 0) R.seek_tol = 8000;
    R.first = 1;
    R.fail_retry_at = 0;
    return 0;
}

int report_active(void) { return http_ready(&H); }

/* ---------------- POST 完成：成功才推进基线 ---------------- */
static void on_post(struct http_txn *t, int ok, const char *body, size_t len, void *arg) {
    (void)t; (void)body; (void)len; (void)arg;
    if (ok) {
        snprintf(R.last_key, sizeof(R.last_key), "%s", R.pending_key);
        R.last_pos = R.pending_pos;
        R.last_sent = R.pending_start;
        R.first = 0;
        R.fail_retry_at = 0;
    } else {
        R.fail_retry_at = mono_now() + 10;
    }
}

/* ---------------- 触发判断 ---------------- */

void report_check(int status, int volume, const char *audio_id,
                  int position_ms, const char *aux_key,
                  const char *(*body_fn)(void)) {
    if (!http_ready(&H)) return;
    if (http_busy(&H)) return; /* 在途 */
    if (R.fail_retry_at && mono_now() < R.fail_retry_at) return;

    char key[256];
    snprintf(key, sizeof(key), "%d|%d|%s|%s", status, volume,
             audio_id ? audio_id : "", aux_key ? aux_key : "");

    int send = 0;
    if (R.first || strcmp(key, R.last_key) != 0) {
        send = 1; /* 事件 */
    } else {
        long elapsed = mono_now() - R.last_sent;
        int expected = (status == 1) ? (int)(elapsed * 1000) : 0;
        int delta = position_ms - R.last_pos;
        if (delta < 0 || delta - expected > R.seek_tol) {
            send = 1; /* 位置异常 / 外部 seek */
        } else {
            int hb = (status == 1) ? R.hb_play : R.hb_idle;
            if (elapsed >= hb) send = 1; /* 心跳 */
        }
    }
    if (!send) return;
    const char *json_body = body_fn();
    if (!json_body || strlen(json_body) >= BODY_MAX) return;

    snprintf(R.pending_key, sizeof(R.pending_key), "%s", key);
    R.pending_pos = position_ms;
    R.pending_start = mono_now();
    if (http_post(&H, json_body, on_post, NULL) != 0)
        R.fail_retry_at = mono_now() + 10;
}
