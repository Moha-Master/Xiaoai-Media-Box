#ifndef MP_HTTP_H
#define MP_HTTP_H

/* 非阻塞 HTTP 小客户端：一个实例一个事务，父进程内跑（不 fork）。
 * report.c（POST 状态）与 loadmore.c（GET 窗口）各持一个实例，互不抢占。
 * HTTP/1.0 + Connection: close；响应体最多 HTTP_RESP_MAX 字节。
 * token 只放进请求头，任何日志都不打 Authorization。 */
#include <stddef.h>
#include <sys/socket.h>

#include <libubox/uloop.h>

#define HTTP_RESP_MAX 16384
#define HTTP_SEND_MAX 8192

struct http_txn;
typedef void (*http_cb)(struct http_txn *t, int ok,
                        const char *body, size_t body_len, void *arg);

struct http_txn {
    char host[128];
    char port[8];
    char path[256];
    char token[96];
    struct sockaddr_storage ss;
    socklen_t sslen;

    int fd;
    int state; /* 0 idle / 1 connecting / 2 sending / 3 reading */
    int timeout_ms;
    char method[8];
    char sendbuf[HTTP_SEND_MAX];
    size_t send_len;
    size_t sent;
    char resp[HTTP_RESP_MAX];
    size_t resp_len;
    http_cb cb;
    void *arg;

    struct uloop_fd ufd;
    struct uloop_timeout deadline;
};

/* url 形如 http://host[:port]/path（可带 query）。解析失败返回 -1，实例保持 idle。 */
int http_client_init(struct http_txn *t, const char *url, const char *token, int timeout_ms);
int http_ready(const struct http_txn *t);
int http_busy(const struct http_txn *t);

/* path_and_query 非 NULL 时覆盖 init 里 URL 的 path（GET 要用派生出来的
 * /api/device/window?...，而不是 report_url 的 /api/device/state?...）。 */
int http_get(struct http_txn *t, const char *path_and_query, http_cb cb, void *arg);
int http_post(struct http_txn *t, const char *body, http_cb cb, void *arg);

/* 取消在途事务：不回调（调用方正在重置状态）。 */
void http_cancel(struct http_txn *t);

#endif
