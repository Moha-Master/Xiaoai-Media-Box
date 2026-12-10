/* loadmore.c 纯逻辑单测：双层 JSON / 数字 id 精确保留 / reason 分流 / 退避 / gen。 */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "loadmore.h"

#define CHECK(cond, msg) do { if (!(cond)) { \
    fprintf(stderr, "FAIL %s:%d %s\n", __FILE__, __LINE__, (msg)); exit(1); } } while (0)

void test_quote_numeric_ids(void) {
    const char *in = "{\"items\":[{\"item_id\":{\"audio_id\":2867930909261168879,"
                     "\"cp\":{\"name\":\"wangyiyun\"}}}]}";
    char out[512];
    loadmore_quote_numeric_ids(in, out, sizeof(out));
    CHECK(strstr(out, "\"audio_id\":\"2867930909261168879\"") != NULL,
          "19 位数字 audio_id 必须原样变字符串，不能走 double");
    printf("ok  quote_numeric_ids (19 digits exact)\n");
}

void test_parse_cloud(void) {
    const char *inner = "{\"items\":[{\"item_id\":{\"audio_id\":2867930909261168879,"
        "\"cp\":{\"name\":\"wangyiyun\",\"album_id\":\"B7550F86\"}},"
        "\"stream\":{\"url\":\"http://cp/locator\",\"authentication\":true,"
        "\"duration_in_ms\":20035},\"name\":\"晴天\"}],\"nextStartOffset\":20}";
    char outer[2048];
    /* data 是字符串套 JSON，需要转义内部引号 */
    char escaped[1024];
    size_t j = 0;
    for (const char *p = inner; *p && j + 2 < sizeof(escaped); p++) {
        if (*p == '"') escaped[j++] = '\\';
        escaped[j++] = *p;
    }
    escaped[j] = 0;
    snprintf(outer, sizeof(outer),
             "{\"code\":0,\"message\":\"Success\",\"data\":\"%s\"}", escaped);

    struct qtrack out[4];
    long next = 0;
    int n = loadmore_parse_cloud(outer, out, 4, &next);
    CHECK(n == 1, "双层 JSON 应解析出 1 首");
    CHECK(!strcmp(out[0].audio_id, "2867930909261168879"), "audio_id 必须精确保留");
    CHECK(!strcmp(out[0].url, "http://cp/locator"), "url 应来自 stream");
    CHECK(out[0].duration_ms == 20035, "duration 应来自 stream");
    CHECK(out[0].auth == 1, "authentication 必须保留");
    CHECK(next == 20, "nextStartOffset 应透出");
    printf("ok  parse_cloud (nested data + exact id)\n");
}

void test_parse_server_reasons(void) {
    struct qtrack out[4];
    int has_more = 0;
    char reason[32] = "";

    const char *ok = "{\"ok\":true,\"speaker\":\"living\",\"has_more\":true,\"reason\":\"\","
        "\"items\":[{\"audio_id\":\"186016\",\"url\":\"http://nas:8907/s/186016\","
        "\"duration_ms\":35030,\"offset_ms\":0,\"cp_id\":\"\",\"name\":\"晴天\",\"artist\":\"周杰伦\"}]}";
    int n = loadmore_parse_server(ok, out, 4, &has_more, reason, sizeof(reason));
    CHECK(n == 1 && has_more && reason[0] == 0, "成功响应应给 1 首且 has_more=true");
    CHECK(!strcmp(out[0].audio_id, "186016"), "audio_id 来自 item");
    CHECK(out[0].duration_ms == 35030, "duration_ms 必须是 ClipMs 口径");
    CHECK(out[0].auth == 0, "自建 /s/ locator 不需要 auth");

    const char *busy = "{\"ok\":true,\"has_more\":true,\"reason\":\"busy\",\"items\":[]}";
    n = loadmore_parse_server(busy, out, 4, &has_more, reason, sizeof(reason));
    CHECK(n == 0 && has_more && !strcmp(reason, "busy"), "busy 必须 has_more=true 且 items 空");

    const char *end = "{\"ok\":true,\"has_more\":false,\"reason\":\"queue_end\",\"items\":[]}";
    n = loadmore_parse_server(end, out, 4, &has_more, reason, sizeof(reason));
    CHECK(n == 0 && !has_more && !strcmp(reason, "queue_end"), "queue_end 应 has_more=false");
    printf("ok  parse_server (ok/busy/queue_end)\n");
}

void test_backoff_and_gen(void) {
    CHECK(loadmore_backoff_ms(1) == 5000, "首败 5s");
    CHECK(loadmore_backoff_ms(2) == 15000, "二败 15s");
    CHECK(loadmore_backoff_ms(9) == 60000, "后续封顶 60s");

    struct loadmore lm;
    memset(&lm, 0, sizeof(lm));
    lm.gen = 7;
    lm.inflight = 1;
    CHECK(loadmore_drop_stale(&lm, 7) == 0, "同 gen 不该作废");
    lm.gen++;
    CHECK(loadmore_drop_stale(&lm, 7) == 1, "REPLACE_ALL 后旧结果必须作废");
    printf("ok  backoff_and_gen\n");
}

void test_derive_window_url(void) {
    char out[256];
    loadmore_derive_window_url(
        "http://192.168.1.122:8907/api/device/state?speaker=living", "", out, sizeof(out));
    CHECK(!strcmp(out, "http://192.168.1.122:8907/api/device/window?speaker=living"),
          "应从 report_url 派生 window_url 并保留 query");
    loadmore_derive_window_url("http://a/b", "http://other/w?x=1", out, sizeof(out));
    CHECK(!strcmp(out, "http://other/w?x=1"), "显式 window_url 优先");
    printf("ok  derive_window_url\n");
}
