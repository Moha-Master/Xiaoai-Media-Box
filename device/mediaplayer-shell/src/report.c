/* 内置状态上报（详见 report.h）。触发语义对齐 scripts/state_reporter.sh：
 * 事件 / 位置异常 / 心跳；只有 2xx 才推进基线，失败退避 10 秒。
 *
 * HTTP 是父进程内的非阻塞状态机（connect→write→read），不在 VLC
 * 多线程进程里 fork（fork 子进程会卡死在堆锁上，实测 POST 延迟 6s+）。
 * 主机名在 init 时解析一次；配置建议直接用 IP。
 */
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <errno.h>
#include <netdb.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>

#include <libubox/uloop.h>

#include "report.h"

#define BODY_MAX 6144
#define POST_TIMEOUT_MS 8000

static struct {
    char url[256];
    char host[128];
    char port[8];
    char path[192];
    char token[96];
    struct sockaddr_storage ss;
    socklen_t sslen;
    int hb_play;
    int hb_idle;
    int seek_tol;
    /* 基线（成功才推进） */
    char last_key[192];
    int last_pos;
    long last_sent;
    int first;
    /* 在途 POST */
    int fd;
    int state; /* 0 idle / 1 connecting / 2 sending / 3 reading */
    char body[BODY_MAX];
    size_t sent;
    char pending_key[192];
    int pending_pos;
    long pending_start;
    long fail_retry_at;
    struct uloop_fd ufd;
    struct uloop_timeout deadline;
} R = {
    .hb_play = 15,
    .hb_idle = 30,
    .seek_tol = 8000,
    .first = 1,
    .fd = -1,
    .state = 0,
};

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

static int resolve(void) {
    struct addrinfo hints, *res = NULL;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET; /* 局域网 v4 足够，失败再试 ANY */
    hints.ai_socktype = SOCK_STREAM;
    if (getaddrinfo(R.host, R.port, &hints, &res) != 0) {
        hints.ai_family = AF_UNSPEC;
        if (getaddrinfo(R.host, R.port, &hints, &res) != 0) return -1;
    }
    if (!res) return -1;
    memcpy(&R.ss, res->ai_addr, res->ai_addrlen);
    R.sslen = res->ai_addrlen;
    freeaddrinfo(res);
    return 0;
}

static int parse_url(void) {
    /* 只支持 http://host[:port]/path（NAS 在局域网，无需 TLS） */
    const char *u = R.url;
    if (strncmp(u, "http://", 7) != 0) return -1;
    u += 7;
    const char *slash = strchr(u, '/');
    const char *end = slash ? slash : u + strlen(u);
    const char *colon = memchr(u, ':', (size_t)(end - u));
    size_t hlen = (size_t)((colon ? colon : end) - u);
    if (hlen == 0 || hlen >= sizeof(R.host)) return -1;
    memcpy(R.host, u, hlen);
    R.host[hlen] = 0;
    if (colon && colon < end)
        snprintf(R.port, sizeof(R.port), "%.*s", (int)(end - colon - 1), colon + 1);
    else
        snprintf(R.port, sizeof(R.port), "80");
    snprintf(R.path, sizeof(R.path), "%s", slash ? slash : "/");
    return resolve();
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
    if (!R.url[0] || parse_url() != 0) {
        R.url[0] = 0;
        return -1;
    }
    if (R.hb_play <= 0) R.hb_play = 15;
    if (R.hb_idle <= 0) R.hb_idle = 30;
    if (R.seek_tol <= 0) R.seek_tol = 8000;
    R.first = 1;
    R.fd = -1;
    R.ufd.cb = NULL; /* 每次 start 时挂 */
    R.deadline.cb = NULL;
    return 0;
}

int report_active(void) {
    return R.url[0] != 0;
}

/* ---------------- 非阻塞 POST 状态机 ---------------- */

static void txn_close(int ok) {
    if (R.fd >= 0) {
        uloop_fd_delete(&R.ufd);
        close(R.fd);
        R.fd = -1;
    }
    uloop_timeout_cancel(&R.deadline);
    R.state = 0;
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

static void build_request(char *out, size_t n, const char *body) {
    snprintf(out, n,
             "POST %s HTTP/1.0\r\n"
             "Host: %s\r\n"
             "User-Agent: mediaplayer-shell/1.0\r\n"
             "Content-Type: application/json\r\n"
             "Content-Length: %zu\r\n"
             "%s%s%s"
             "Connection: close\r\n\r\n",
             R.path, R.host, strlen(body),
             R.token[0] ? "Authorization: Bearer " : "",
             R.token, R.token[0] ? "\r\n" : "");
}

static void on_deadline(struct uloop_timeout *t) {
    (void)t;
    txn_close(0);
}

static void on_fd(struct uloop_fd *u, unsigned events) {
    (void)events;
    if (R.state == 1) {
        /* connect 完成检查 */
        int err = 0;
        socklen_t elen = sizeof(err);
        if (getsockopt(R.fd, SOL_SOCKET, SO_ERROR, &err, &elen) < 0 || err != 0) {
            txn_close(0);
            return;
        }
        R.state = 2;
        R.sent = 0;
    }
    if (R.state == 2) {
        char head[1024];
        build_request(head, sizeof(head), R.body);
        size_t hlen = strlen(head);
        size_t flen = hlen + strlen(R.body);
        char *full = malloc(flen + 1);
        if (!full) { txn_close(0); return; }
        memcpy(full, head, hlen);
        memcpy(full + hlen, R.body, flen - hlen);
        ssize_t w = write(R.fd, full + R.sent, flen - R.sent);
        free(full);
        if (w < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) return;
            txn_close(0);
            return;
        }
        R.sent += (size_t)w;
        if (R.sent >= flen) {
            R.state = 3;
            uloop_fd_add(&R.ufd, ULOOP_READ); /* 老版 libubox：重复 add 刷新掩码 */
        }
        return;
    }
    if (R.state == 3) {
        char rsp[64];
        ssize_t got = read(R.fd, rsp, sizeof(rsp) - 1);
        if (got < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) return;
            txn_close(0);
            return;
        }
        if (got == 0) { txn_close(0); return; } /* 服务端没回 2xx 就关了 */
        rsp[got] = 0;
        txn_close(got > 9 && !strncmp(rsp, "HTTP/1.", 7) && rsp[9] == '2');
    }
}

static int start_post(const char *body, const char *key, int pos) {
    int fd = socket(R.ss.ss_family, SOCK_STREAM | SOCK_NONBLOCK, 0);
    if (fd < 0) return -1;
    if (connect(fd, (struct sockaddr *)&R.ss, R.sslen) == 0) {
        R.state = 2; /* 立刻成就直接发 */
    } else if (errno == EINPROGRESS) {
        R.state = 1;
    } else {
        close(fd);
        return -1;
    }
    R.fd = fd;
    snprintf(R.body, sizeof(R.body), "%s", body);
    snprintf(R.pending_key, sizeof(R.pending_key), "%s", key);
    R.pending_pos = pos;
    R.pending_start = mono_now();

    R.ufd.fd = fd;
    R.ufd.cb = on_fd;
    if (uloop_fd_add(&R.ufd, ULOOP_WRITE) != 0) { /* state 3 时再切 READ */
        close(fd);
        R.fd = -1;
        R.state = 0;
        return -1;
    }
    R.deadline.cb = on_deadline;
    uloop_timeout_set(&R.deadline, POST_TIMEOUT_MS);
    return 0;
}

/* ---------------- 触发判断 ---------------- */

void report_check(int status, int volume, const char *audio_id,
                  int position_ms, const char *(*body_fn)(void)) {
    if (!R.url[0]) return;
    if (R.state != 0) return; /* 在途 */
    if (R.fail_retry_at && mono_now() < R.fail_retry_at) return;

    char key[192];
    snprintf(key, sizeof(key), "%d|%d|%s", status, volume, audio_id ? audio_id : "");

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
    if (!json_body || strlen(json_body) >= sizeof(R.body)) return;

    if (start_post(json_body, key, position_ms) != 0)
        R.fail_retry_at = mono_now() + 10;
}
