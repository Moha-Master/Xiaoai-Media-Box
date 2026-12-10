/* 通用非阻塞 HTTP 事务（详见 http.h）。
 * 从 report.c 的 POST 状态机抽出来：原上报的触发/退避/基线语义保持原样，
 * 这里只负责 connect → write → 读完响应 → 解析 2xx 与 body。 */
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

#include "http.h"

static void txn_close(struct http_txn *t, int ok);
static void on_fd(struct uloop_fd *u, unsigned events);

static int resolve(struct http_txn *t) {
    struct addrinfo hints, *res = NULL;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET; /* 局域网 v4 足够，失败再试 ANY */
    hints.ai_socktype = SOCK_STREAM;
    if (getaddrinfo(t->host, t->port, &hints, &res) != 0) {
        hints.ai_family = AF_UNSPEC;
        if (getaddrinfo(t->host, t->port, &hints, &res) != 0) return -1;
    }
    if (!res) return -1;
    memcpy(&t->ss, res->ai_addr, res->ai_addrlen);
    t->sslen = res->ai_addrlen;
    freeaddrinfo(res);
    return 0;
}

int http_client_init(struct http_txn *t, const char *url, const char *token, int timeout_ms) {
    if (!t || !url) return -1;
    memset(t, 0, sizeof(*t));
    t->fd = -1;
    t->timeout_ms = timeout_ms > 0 ? timeout_ms : 8000;
    if (token) snprintf(t->token, sizeof(t->token), "%s", token);

    if (strncmp(url, "http://", 7) != 0) return -1;
    const char *u = url + 7;
    const char *slash = strchr(u, '/');
    const char *end = slash ? slash : u + strlen(u);
    const char *colon = memchr(u, ':', (size_t)(end - u));
    size_t hlen = (size_t)((colon ? colon : end) - u);
    if (hlen == 0 || hlen >= sizeof(t->host)) return -1;
    memcpy(t->host, u, hlen);
    t->host[hlen] = 0;
    if (colon && colon < end)
        snprintf(t->port, sizeof(t->port), "%.*s", (int)(end - colon - 1), colon + 1);
    else
        snprintf(t->port, sizeof(t->port), "80");
    snprintf(t->path, sizeof(t->path), "%s", slash ? slash : "/");
    return resolve(t);
}

int http_ready(const struct http_txn *t) { return t && t->host[0] != 0; }
int http_busy(const struct http_txn *t) { return t && t->state != 0; }

static void txn_close_body(struct http_txn *t, int ok, const char *body, size_t body_len);

static void txn_close(struct http_txn *t, int ok) {
    txn_close_body(t, ok, t->resp, t->resp_len);
}

static void txn_close_body(struct http_txn *t, int ok, const char *body, size_t body_len) {
    int was_busy = t->state != 0;
    if (t->fd >= 0) {
        uloop_fd_delete(&t->ufd);
        close(t->fd);
        t->fd = -1;
    }
    uloop_timeout_cancel(&t->deadline);
    t->state = 0;
    if (!was_busy) return;
    http_cb cb = t->cb;
    void *arg = t->arg;
    t->cb = NULL;
    t->arg = NULL;
    if (cb) cb(t, ok, body, body_len, arg);
}

void http_cancel(struct http_txn *t) {
    if (!t) return;
    /* 与 txn_close 的区别：不触发回调（调用方正在重置自己的状态）。 */
    t->cb = NULL;
    t->arg = NULL;
    txn_close(t, 0);
}

static void on_deadline(struct uloop_timeout *timo) {
    struct http_txn *t = container_of(timo, struct http_txn, deadline);
    txn_close(t, 0);
}

/* 组请求头。body 单独发，避免一次 malloc 大块内存（sendbuf 已在 txn 里）。 */
static void build_request(struct http_txn *t, char *out, size_t n) {
    int off = snprintf(out, n,
                       "%s %s HTTP/1.0\r\n"
                       "Host: %s\r\n"
                       "User-Agent: mediaplayer-shell/1.0\r\n",
                       t->method, t->path, t->host);
    if (off < 0 || (size_t)off >= n) return;
    if (t->send_len > 0)
        off += snprintf(out + off, n - (size_t)off,
                        "Content-Type: application/json\r\nContent-Length: %zu\r\n", t->send_len);
    if (t->token[0])
        off += snprintf(out + off, n - (size_t)off, "Authorization: Bearer %s\r\n", t->token);
    snprintf(out + off, n - (size_t)off, "Connection: close\r\n\r\n");
}

static int start(struct http_txn *t, const char *method, const char *body,
                 http_cb cb, void *arg) {
    if (!http_ready(t) || t->state != 0) return -1;
    t->send_len = 0;
    t->sent = 0;
    t->resp_len = 0;
    t->resp[0] = 0;
    snprintf(t->method, sizeof(t->method), "%s", method);
    if (body) {
        size_t len = strlen(body);
        if (len >= sizeof(t->sendbuf)) return -1;
        memcpy(t->sendbuf, body, len + 1);
        t->send_len = len;
    }
    t->cb = cb;
    t->arg = arg;

    int fd = socket(t->ss.ss_family, SOCK_STREAM | SOCK_NONBLOCK, 0);
    if (fd < 0) { t->cb = NULL; t->arg = NULL; return -1; }
    if (connect(fd, (struct sockaddr *)&t->ss, t->sslen) == 0) {
        t->state = 2; /* 立刻成就直接发 */
    } else if (errno == EINPROGRESS) {
        t->state = 1;
    } else {
        close(fd);
        t->cb = NULL;
        t->arg = NULL;
        return -1;
    }
    t->fd = fd;
    t->ufd.fd = fd;
    t->ufd.cb = on_fd;
    if (uloop_fd_add(&t->ufd, ULOOP_WRITE) != 0) {
        close(fd);
        t->fd = -1;
        t->state = 0;
        t->cb = NULL;
        t->arg = NULL;
        return -1;
    }
    t->deadline.cb = on_deadline;
    uloop_timeout_set(&t->deadline, t->timeout_ms);
    return 0;
}

int http_get(struct http_txn *t, const char *path_and_query, http_cb cb, void *arg) {
    if (path_and_query && *path_and_query)
        snprintf(t->path, sizeof(t->path), "%s", path_and_query);
    return start(t, "GET", NULL, cb, arg);
}

int http_post(struct http_txn *t, const char *body, http_cb cb, void *arg) {
    return start(t, "POST", body ? body : "", cb, arg);
}

static void on_fd(struct uloop_fd *u, unsigned events) {
    (void)events;
    struct http_txn *t = container_of(u, struct http_txn, ufd);

    if (t->state == 1) {
        int err = 0;
        socklen_t elen = sizeof(err);
        if (getsockopt(t->fd, SOL_SOCKET, SO_ERROR, &err, &elen) < 0 || err != 0) {
            txn_close(t, 0);
            return;
        }
        t->state = 2;
        t->sent = 0;
    }
    if (t->state == 2) {
        char head[1024];
        build_request(t, head, sizeof(head));
        size_t hlen = strlen(head);
        size_t flen = hlen + t->send_len;
        char *full = malloc(flen + 1);
        if (!full) { txn_close(t, 0); return; }
        memcpy(full, head, hlen);
        if (t->send_len) memcpy(full + hlen, t->sendbuf, t->send_len);
        full[flen] = 0;
        ssize_t w = write(t->fd, full + t->sent, flen - t->sent);
        free(full);
        if (w < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) return;
            txn_close(t, 0);
            return;
        }
        t->sent += (size_t)w;
        if (t->sent >= flen) {
            t->state = 3;
            uloop_fd_add(&t->ufd, ULOOP_READ); /* 老版 libubox：重复 add 刷新掩码 */
        }
        return;
    }
    if (t->state == 3) {
        size_t room = sizeof(t->resp) - 1 - t->resp_len;
        if (room == 0) { txn_close(t, 0); return; }
        ssize_t got = read(t->fd, t->resp + t->resp_len, room);
        if (got < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) return;
            txn_close(t, 0);
            return;
        }
        if (got == 0) {
            t->resp[t->resp_len] = 0;
            int ok = t->resp_len > 9 && !strncmp(t->resp, "HTTP/1.", 7) && t->resp[9] == '2';
            /* 回调只拿 body（headers 与 body 之间空行之后）。上报只关心 2xx，
             * 拿到空 body 无妨；窗口拉取需要完整 JSON。 */
            const char *body = t->resp;
            size_t body_len = t->resp_len;
            const char *sep = strstr(t->resp, "\r\n\r\n");
            if (sep) {
                body = sep + 4;
                body_len = t->resp_len - (size_t)(body - t->resp);
            } else if ((sep = strstr(t->resp, "\n\n")) != NULL) {
                body = sep + 2;
                body_len = t->resp_len - (size_t)(body - t->resp);
            }
            txn_close_body(t, ok, body, body_len);
            return;
        }
        t->resp_len += (size_t)got;
        t->resp[t->resp_len] = 0;
    }
}
