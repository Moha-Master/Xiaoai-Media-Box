#ifndef MP_LOADMORE_H
#define MP_LOADMORE_H

/* 窗口续页统一状态机：底层两个 transport（服务端 HTTP / 小米云 matool）。
 * 纯解析与退避函数可在宿主 gcc 下单测；运行时部分在 LOADMORE_PURE 下不编译。 */
#include <stddef.h>
#include <sys/types.h>

#include "queue.h"

enum lm_source { LM_NONE = 0, LM_SERVER, LM_CLOUD };

struct loadmore {
    enum lm_source src;
    char list_type[16];
    char list_id[32];
    char origin[32];
    long offset;             /* 云端 list 内偏移；服务端不用 */
    int count;               /* 每批首数，默认 20 */
    int needs_loadmore;      /* payload 顶层 needs_loadmore */
    int no_more;
    int inflight;
    long next_try_ms;        /* CLOCK_MONOTONIC 毫秒 */
    int fails;
    unsigned gen;            /* REPLACE_ALL 时 +1，在途结果靠它作废 */

    int http_ok;             /* window_url 可用（LM_SERVER 可下发） */
    unsigned req_gen;        /* 发起时登记的 gen */
    struct queue *q;
    void *http;              /* struct http_txn *：纯单测不解释 */
    void (*reset_window)(void); /* unknown_after 时回主程序重新整窗 */
};

void loadmore_init(struct loadmore *lm, struct queue *q, const char *conf_path);
/* payload 顶层有 list_params → LM_CLOUD；否则 LM_SERVER。
 * replace=1 表示这包是 REPLACE_ALL，必须作废在途结果。 */
void loadmore_from_payload(struct loadmore *lm, const char *music, int replace);
void loadmore_bump_gen(struct loadmore *lm);
void loadmore_set_source(struct loadmore *lm, enum lm_source src);
/* 在 queue_next 成功推进后调用；所有触发条件都在这里判。 */
void loadmore_maybe(struct loadmore *lm);
void loadmore_reset(struct loadmore *lm);

const char *loadmore_source_name(const struct loadmore *lm);
int loadmore_drop_stale(const struct loadmore *lm, unsigned gen);
long loadmore_backoff_ms(int fails);

/* 纯函数（主机单测可直连） */
const char *loadmore_derive_window_url(const char *report_url, const char *window_url,
                                       char *out, size_t n);
/* matool 的 audio_id 是 19 位数字；cJSON 的 double 会丢精度，
 * 必须在 cJSON_Parse 之前把数字字面量整体改成字符串。返回 out。 */
char *loadmore_quote_numeric_ids(const char *in, char *out, size_t n);
/* 云端双层 JSON：code → data(字符串) → items / nextStartOffset。
 * 返回曲目数，<0 失败；*next_offset 为 0 时调用方按实际条数推进。 */
int loadmore_parse_cloud(const char *json, struct qtrack *out, int max, long *next_offset);
/* 服务端响应：ok / items / has_more / reason。返回曲目数，<0 失败。 */
int loadmore_parse_server(const char *json, struct qtrack *out, int max,
                          int *has_more, char *reason, size_t reason_n);

#endif
