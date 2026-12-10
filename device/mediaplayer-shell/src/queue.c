/* 设备端队列：与 NAS 窗口下发配合，负责「怎么执行」，权威仍在 NAS。
 *
 * 片 3+4 重点：
 *   - 解析 player_play_music 的 audio_items；
 *   - REPLACE_ALL / APPEND / INSERT_FRONT 三种更新方式；
 *   - APPEND / INSERT_FRONT 不打断当前播放（原厂会跳）。
 */
#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

#include "cJSON.h"
#include "queue.h"

void queue_init(struct queue *q) {
    memset(q, 0, sizeof(*q));
    q->loop_type = 2; /* 默认 2 = SEQUENCE（播完即停） */
}

static void copy_str(char *dst, size_t n, const char *src) {
    if (!src) src = "";
    snprintf(dst, n, "%s", src);
}

static const char *jstr(const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    return cJSON_IsString(it) ? it->valuestring : NULL;
}

static int audio_type_from_str(const char *s) {
    if (!s) return 0;
    if (!strcmp(s, "TTS")) return 0;
    if (!strcmp(s, "MUSIC")) return 3;
    if (!strcmp(s, "VOICE")) return 4;
    if (!strcmp(s, "BOOKS")) return 5;
    if (!strcmp(s, "RADIO_STATION")) return 6;
    if (!strcmp(s, "NEWS")) return 8;
    if (!strcmp(s, "ANCIENT_POEM")) return 9;
    if (!strcmp(s, "WHITE_NOISE")) return 14;
    if (!strcmp(s, "JOKE")) return 15;
    if (!strcmp(s, "TRANSLATION")) return 16;
    return 0;
}

static int jint(const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    if (!it) return 0;
    if (cJSON_IsNumber(it)) return (int)(it->valuedouble > 0 ? it->valuedouble : 0);
    return 0;
}

static int jbool(const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    return cJSON_IsTrue(it) ? 1 : 0;
}

/* audio_id 有时是数字（matool 的 items）。cJSON 只存 double，19 位 id 会丢精度，
 * 所以真正的大数字在 loadmore 的解析前会先被改写成字符串；这里只兜小数字。 */
static void copy_audio_id(char *dst, size_t n, const cJSON *obj, const char *key) {
    const cJSON *it = cJSON_GetObjectItemCaseSensitive(obj, key);
    if (cJSON_IsString(it)) {
        copy_str(dst, n, it->valuestring);
    } else if (cJSON_IsNumber(it)) {
        snprintf(dst, n, "%lld", (long long)it->valuedouble);
    } else {
        dst[0] = 0;
    }
}

/* 解析一段 music JSON，追加到临时数组，返回数量。 */
static int parse_items(const char *music, struct qtrack *out, int max) {
    cJSON *root = cJSON_Parse(music);
    if (!root) return -1;

    cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
    if (!payload) payload = root; /* 容忍直接给 payload 内容 */

    cJSON *items = cJSON_GetObjectItemCaseSensitive(payload, "audio_items");
    if (!cJSON_IsArray(items)) {
        cJSON_Delete(root);
        return -1;
    }

    const char *audiotype = jstr(payload, "audio_type");
    int media_type = audio_type_from_str(audiotype);

    int n = 0;
    cJSON *it = NULL;
    cJSON_ArrayForEach(it, items) {
        if (n >= max) break;
        struct qtrack *t = &out[n];
        memset(t, 0, sizeof(*t));

        const cJSON *item_id = cJSON_GetObjectItemCaseSensitive(it, "item_id");
        if (item_id) {
            copy_audio_id(t->audio_id, sizeof(t->audio_id), item_id, "audio_id");
            const cJSON *cp = cJSON_GetObjectItemCaseSensitive(item_id, "cp");
            if (cp) copy_str(t->album_id, sizeof(t->album_id), jstr(cp, "album_id"));
        }
        copy_str(t->name, sizeof(t->name), jstr(it, "name"));

        const cJSON *stream = cJSON_GetObjectItemCaseSensitive(it, "stream");
        if (stream) {
            copy_str(t->url, sizeof(t->url), jstr(stream, "url"));
            t->duration_ms = jint(stream, "duration_in_ms");
            /* 米家 App / AIVS 的 locator 必带 authentication:true；
             * 起播时再拼 auth（token 60s 缓存，避免陈旧）。 */
            t->auth = jbool(stream, "authentication");
        }
        t->media_type = media_type;
        if (!t->url[0]) continue; /* 没 URL 的项丢弃 */
        n++;
    }

    cJSON_Delete(root);
    return n;
}

int queue_find_audio_id(struct queue *q, const char *audio_id) {
    if (!audio_id || !*audio_id) return -1;
    for (int i = 0; i < q->count; i++)
        if (!strcmp(q->items[i].audio_id, audio_id)) return i;
    return -1;
}

int queue_evict_head_for_space(struct queue *q, int need) {
    if (!q || need <= 0) return 0;
    int room = QT_MAX - q->count;
    if (room < 0) room = 0;
    if (need <= room) return 0;
    int drop = need - room;
    /* 只淘汰当前曲**之前**的已播条目；index 同步左移，绝不淘汰当前曲。
     * 当前曲已经在队首时 drop=0，宁可少加几首也不动它。 */
    if (q->index < 0) q->index = 0;
    if (drop > q->index) drop = q->index;
    if (drop <= 0) return 0;
    memmove(q->items, q->items + drop,
            (size_t)(q->count - drop) * sizeof(q->items[0]));
    q->count -= drop;
    q->index -= drop;
    return drop;
}

int queue_append_tracks(struct queue *q, const struct qtrack *tracks, int n, int front) {
    if (!q || !tracks || n <= 0) return 0;
    int room = QT_MAX - q->count;
    int add = n < room ? n : room;
    if (add < n) {
        int dropped = queue_evict_head_for_space(q, n - room);
        if (dropped > 0) {
            room = QT_MAX - q->count;
            add = n < room ? n : room;
        }
    }
    if (add <= 0) return 0;
    int at = front ? (q->index + 1) : q->count;
    if (at < 0) at = 0;
    if (at > q->count) at = q->count;
    /* INSERT_FRONT 插到当前曲之后，同样不能超过 QT_MAX。 */
    if (q->count + add > QT_MAX) add = QT_MAX - q->count;
    if (add <= 0) return 0;
    memmove(&q->items[at + add], &q->items[at],
            (size_t)(q->count - at) * sizeof(q->items[0]));
    memcpy(&q->items[at], tracks, (size_t)add * sizeof(q->items[0]));
    q->count += add;
    return add;
}

int queue_payload_has_list_params(const char *music) {
    if (!music) return 0;
    cJSON *root = cJSON_Parse(music);
    if (!root) return 0;
    cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
    if (!payload) payload = root;
    int has = cJSON_GetObjectItemCaseSensitive(payload, "list_params") != NULL;
    cJSON_Delete(root);
    return has;
}

int queue_apply_payload(struct queue *q, const char *music, const char *behavior) {
    if (!music) return -1;

    /* play_behavior 在 payload 里；显式参数优先 */
    char beh[32] = "";
    int loop_mode = 2; /* 默认 2 = SEQUENCE（播完即停） */
    if (!behavior) {
        cJSON *root = cJSON_Parse(music);
        if (root) {
            cJSON *payload = cJSON_GetObjectItemCaseSensitive(root, "payload");
            if (!payload) payload = root;
            const char *b = jstr(payload, "play_behavior");
            if (b) copy_str(beh, sizeof(beh), b);

            /* play_mode：LoopTrack=0(SINGLE), LIST=1, LoopSequence=2, LoopRandom=3 */
            const char *pm = jstr(root, "play_mode");
            if (!pm && payload) pm = jstr(payload, "play_mode");
            if (pm) {
                if (!strcasecmp(pm, "LoopTrack") || !strcasecmp(pm, "SINGLE")) loop_mode = 0;
                else if (!strcasecmp(pm, "LIST")) loop_mode = 1;
                else if (!strcasecmp(pm, "LoopSequence") || !strcasecmp(pm, "SEQUENCE")) loop_mode = 2;
                else if (!strcasecmp(pm, "LoopRandom") || !strcasecmp(pm, "RANDOM")) loop_mode = 3;
            }
            cJSON_Delete(root);
        }
        if (beh[0]) behavior = beh;
    }

    static struct qtrack tmp[QT_MAX];
    int n = parse_items(music, tmp, QT_MAX);
    if (n < 0) return -1;

    int is_append = behavior && !strcasecmp(behavior, "APPEND");
    int is_front = behavior && !strcasecmp(behavior, "INSERT_FRONT");

    if (is_append || is_front)
        return queue_append_tracks(q, tmp, n, is_front);

    /* REPLACE_ALL：默认播完即停，由外部显式 player_set_loop 控制循环 */
    q->loop_type = loop_mode;

    char cur_id[QT_ID_MAX] = "";
    if (q->count > 0 && q->index >= 0 && q->index < q->count)
        copy_str(cur_id, sizeof(cur_id), q->items[q->index].audio_id);

    memcpy(q->items, tmp, (size_t)n * sizeof(tmp[0]));
    q->count = n;

    int keep = queue_find_audio_id(q, cur_id);
    if (keep >= 0) {
        q->index = keep;
    } else {
        q->index = 0;
    }
    return n;
}

const char *queue_current_url(struct queue *q) {
    if (q->count <= 0 || q->index < 0 || q->index >= q->count) return NULL;
    if (!q->items[q->index].url[0]) return NULL;
    return q->items[q->index].url;
}

int queue_set_index(struct queue *q, int idx) {
    if (idx < 0 || idx >= q->count) return -1;
    q->index = idx;
    return 0;
}

static int rand_index(struct queue *q) {
    if (q->count <= 1) return 0;
    int i = q->index;
    for (int tries = 0; tries < 8 && i == q->index; tries++)
        i = rand() % q->count;
    return i;
}

int queue_next(struct queue *q) {
    if (q->count <= 0) return -1;
    switch (q->loop_type) {
    case 0: /* SINGLE */
        return 0;
    case 3: /* RANDOM */
        q->index = rand_index(q);
        return 0;
    case 2: /* SEQUENCE：到末尾停 */
        if (q->index + 1 >= q->count) return -1;
        q->index++;
        return 0;
    default: /* LIST */
        q->index = (q->index + 1) % q->count;
        return 0;
    }
}

int queue_prev(struct queue *q) {
    if (q->count <= 0) return -1;
    switch (q->loop_type) {
    case 0:
        return 0;
    case 3:
        q->index = rand_index(q);
        return 0;
    case 2:
        if (q->index <= 0) return -1;
        q->index--;
        return 0;
    default:
        q->index = (q->index - 1 + q->count) % q->count;
        return 0;
    }
}
