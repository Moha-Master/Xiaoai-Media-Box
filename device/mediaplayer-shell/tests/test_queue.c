/* queue.c 纯逻辑单测：APPEND 溢出淘汰、index 平移、当前曲不被淘汰、audio_id 数字。 */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "queue.h"

#define CHECK(cond, msg) do { if (!(cond)) { \
    fprintf(stderr, "FAIL %s:%d %s\n", __FILE__, __LINE__, (msg)); exit(1); } } while (0)

static void fill(struct queue *q, int n) {
    queue_init(q);
    q->items[0].audio_id[0] = 0;
    for (int i = 0; i < n; i++) {
        snprintf(q->items[i].audio_id, sizeof(q->items[i].audio_id), "%d", i + 1);
        snprintf(q->items[i].url, sizeof(q->items[i].url), "http://t/%d", i + 1);
        q->items[i].duration_ms = 200000;
    }
    q->count = n;
}

static struct qtrack mk(int id) {
    struct qtrack t;
    memset(&t, 0, sizeof(t));
    snprintf(t.audio_id, sizeof(t.audio_id), "%d", id);
    snprintf(t.url, sizeof(t.url), "http://x/%d", id);
    t.duration_ms = 35000;
    t.auth = 1;
    return t;
}

void test_queue_evict_head(void) {
    struct queue q;
    fill(&q, QT_MAX);
    q.index = 150; /* 当前曲 id=151 */
    struct qtrack add[20];
    for (int i = 0; i < 20; i++) add[i] = mk(1000 + i);

    int n = queue_append_tracks(&q, add, 20, 0);
    CHECK(n == 20, "应完整追加 20 首");
    CHECK(q.count == QT_MAX, "淘汰后仍应装满 QT_MAX");
    CHECK(q.index == 130, "index 应随头部淘汰左移 20");
    CHECK(!strcmp(q.items[q.index].audio_id, "151"), "当前曲不能被淘汰");
    CHECK(!strcmp(q.items[0].audio_id, "21"), "应从头部淘汰已播的 1..20");
    CHECK(!strcmp(q.items[QT_MAX - 1].audio_id, "1019"), "新曲目应追加到队尾");
    printf("ok  queue_evict_head (index 150->130, current kept)\n");
}

void test_queue_evict_never_drops_current(void) {
    struct queue q;
    fill(&q, QT_MAX);
    q.index = 0; /* 当前曲就在队首，不能淘汰 */
    struct qtrack add[20];
    for (int i = 0; i < 20; i++) add[i] = mk(2000 + i);

    int n = queue_append_tracks(&q, add, 20, 0);
    CHECK(n == 0, "队首即当前曲时不能淘汰，应少加或不加");
    CHECK(q.count == QT_MAX && q.index == 0, "队列/index 不应变化");
    CHECK(!strcmp(q.items[0].audio_id, "1"), "队首当前曲必须保留");
    printf("ok  queue_evict_keeps_current_at_head\n");
}

void test_queue_insert_front_after_evict(void) {
    struct queue q;
    fill(&q, QT_MAX);
    q.index = 50;
    struct qtrack one = mk(9999);
    CHECK(queue_append_tracks(&q, &one, 1, 1) == 1, "INSERT_FRONT 应成功");
    CHECK(!strcmp(q.items[q.index + 1].audio_id, "9999"), "应插到当前曲之后");
    CHECK(q.count == QT_MAX, "不应超 QT_MAX");
    printf("ok  queue_insert_front_after_evict\n");
}

void test_queue_numeric_audio_id_and_auth(void) {
    struct queue q;
    queue_init(&q);
    const char *music =
        "{\"payload\":{\"play_behavior\":\"REPLACE_ALL\",\"audio_type\":\"MUSIC\","
        "\"audio_items\":[{\"item_id\":{\"audio_id\":2867930909261168879},"
        "\"stream\":{\"url\":\"http://cp/locator\",\"authentication\":true,"
        "\"duration_in_ms\":20035}}]}}";
    int n = queue_apply_payload(&q, music, NULL);
    CHECK(n == 1, "应解析一首");
    /* cJSON 只有 double：这里只验证数字 id 不会变成空串；精确的大 id 由
     * loadmore_quote_numeric_ids 在解析前改写成字符串保证。 */
    CHECK(q.items[0].audio_id[0] != '\0', "数字 audio_id 不应变成空串");
    CHECK(q.items[0].auth == 1, "authentication 必须落进 qtrack.auth");
    CHECK(q.items[0].duration_ms == 20035, "时长应来自 stream.duration_in_ms");
    printf("ok  queue_numeric_audio_id_and_auth\n");
}

void test_queue_payload_has_list_params(void) {
    CHECK(queue_payload_has_list_params("{\"payload\":{\"list_params\":{},\"audio_items\":[]}}") == 1,
          "有 list_params 应判为 App 内容");
    CHECK(queue_payload_has_list_params("{\"payload\":{\"audio_items\":[]}}") == 0,
          "无 list_params 应判为服务端内容");
    printf("ok  queue_payload_has_list_params\n");
}
