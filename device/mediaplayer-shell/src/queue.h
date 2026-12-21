#ifndef MP_QUEUE_H
#define MP_QUEUE_H

#define QT_MAX 200
/* DLNA 控制点下发的直链实测 743 字符（bilibili 带签名参数），
 * 512 会被 copy_str 截成 511 字符 → CDN 回 403、播放起不来
 * （2026-12-21 排查 xiaoai-dlna-render 时实机确认：完整 URL curl 200、
 * 截到 511 字符就是 403，且 403 日志里的 URL 结尾与截断位置逐字吻合）。
 * 2048 留出余量；QT_MAX=200 时队列多占约 300KB，设备可用内存 18MB，可接受。 */
#define QT_URL_MAX 2048
#define QT_ID_MAX 96
#define QT_NAME_MAX 96

struct qtrack {
    char audio_id[QT_ID_MAX];
    char url[QT_URL_MAX];
    char name[QT_NAME_MAX];
    char album_id[64];
    int duration_ms;
    int media_type;
    /* stream.authentication：App/AIVS 下发的 cp_resource_locator 需要
     * 设备本地 MIoT 凭据拼 auth= 才能取流（原厂 get_track_url 行为）。
     * 自建 /s/<id> 与 DLNA 直链为 0。 */
    int auth;
};

struct queue {
    struct qtrack items[QT_MAX];
    int count;
    int index;
    int loop_type; /* 0 SINGLE / 1 LIST / 2 SEQUENCE / 3 RANDOM */
};

void queue_init(struct queue *q);

/* 解析 player_play_music 的 music JSON，按 behavior 更新队列。
 * behavior: REPLACE_ALL / APPEND / INSERT_FRONT（缺省按 REPLACE_ALL）。
 * 返回解析到的曲目数；<0 失败。 */
int queue_apply_payload(struct queue *q, const char *music, const char *behavior);

/* 纯追加（APPEND/续页落地）：超 QT_MAX 时从头部淘汰已播曲目，
 * 当前曲及其后的条目绝不淘汰；返回实际追加数。front=1 时插到当前曲之后。 */
int queue_append_tracks(struct queue *q, const struct qtrack *tracks, int n, int front);

/* 为腾出 need 个位置从头部淘汰；返回淘汰数（index 同步左移）。
 * 纯函数，主机单测直接调。 */
int queue_evict_head_for_space(struct queue *q, int need);

/* payload 顶层是否有 list_params（来源判定：有 → 云端 LM_CLOUD）。 */
int queue_payload_has_list_params(const char *music);

/* 当前曲的 URL；没有返回 NULL。 */
const char *queue_current_url(struct queue *q);

/* 移动索引。返回 0 成功，-1 无下一首（SEQUENCE 到末尾）。 */
int queue_next(struct queue *q);
int queue_prev(struct queue *q);
int queue_set_index(struct queue *q, int idx);

/* REPLACE_ALL 时按 audio_id 找回当前曲的新位置；找不到返回 -1。 */
int queue_find_audio_id(struct queue *q, const char *audio_id);

#endif
