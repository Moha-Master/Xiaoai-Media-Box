#include <stdio.h>

void test_queue_evict_head(void);
void test_queue_evict_never_drops_current(void);
void test_queue_insert_front_after_evict(void);
void test_queue_numeric_audio_id_and_auth(void);
void test_queue_payload_has_list_params(void);
void test_quote_numeric_ids(void);
void test_parse_cloud(void);
void test_parse_server_reasons(void);
void test_backoff_and_gen(void);
void test_derive_window_url(void);

int main(void) {
    test_queue_evict_head();
    test_queue_evict_never_drops_current();
    test_queue_insert_front_after_evict();
    test_queue_numeric_audio_id_and_auth();
    test_queue_payload_has_list_params();
    test_quote_numeric_ids();
    test_parse_cloud();
    test_parse_server_reasons();
    test_backoff_and_gen();
    test_derive_window_url();
    printf("ALL TESTS PASSED\n");
    return 0;
}
