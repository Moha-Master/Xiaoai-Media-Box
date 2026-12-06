/* live_probe: 用厂商 wrapper (miplayer_create) 播 HLS，观察：
 *  1) wrapper 自己给 media 加了哪些 option（日志 avio options / ffmpeg options）
 *  2) 位置是否推进（slot +0x28）
 *  3) 进程 RSS 与存活时间（对照裸 libVLC 的 SIGKILL）
 * 用法：live_probe <url> [seconds]
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef int *(*create_fn)(void);
typedef void (*destroy_fn)(int *);
typedef int (*set_src_fn)(int *, const char *, void *, int);
typedef int (*simple_fn)(int *);
typedef int (*get_int_fn)(int *, int *);
typedef int (*seek_fn)(int *, int);

static long rss_kb(void) {
    FILE *f = fopen("/proc/self/status", "r");
    char line[256];
    long kb = -1;
    if (!f) return -1;
    while (fgets(line, sizeof line, f))
        if (!strncmp(line, "VmRSS:", 6)) { sscanf(line + 6, "%ld", &kb); break; }
    fclose(f);
    return kb;
}

int main(int argc, char **argv) {
    if (argc < 2) { fprintf(stderr, "usage: %s <url> [sec]\n", argv[0]); return 2; }
    const char *url = argv[1];
    int secs = argc > 2 ? atoi(argv[2]) : 12;

    void *lib = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    create_fn create = (create_fn)dlsym(lib, "miplayer_create");
    destroy_fn destroy = (destroy_fn)dlsym(lib, "miplayer_destroy");
    if (!create || !destroy) { fprintf(stderr, "no wrapper syms\n"); return 1; }

    int *h = create();
    if (!h) { fprintf(stderr, "create failed\n"); return 1; }
    printf("handle=%p\n", (void *)h);
    fflush(stdout);

    set_src_fn set_src = (set_src_fn)(long)h[0x04 / 4];
    simple_fn prepare = (simple_fn)(long)h[0x08 / 4];
    simple_fn reset = (simple_fn)(long)h[0x0c / 4];
    simple_fn stop = (simple_fn)(long)h[0x14 / 4];
    get_int_fn get_pos = (get_int_fn)(long)h[0x28 / 4];
    get_int_fn get_dur = (get_int_fn)(long)h[0x2c / 4];

    printf("[1] set_data_source(%s)\n", url);
    fflush(stdout);
    int r = set_src(h, url, NULL, 0);
    printf("[1] rc=%d\n", r);
    fflush(stdout);

    printf("[2] prepare_async\n");
    fflush(stdout);
    r = prepare(h);
    printf("[2] rc=%d\n", r);
    fflush(stdout);

    simple_fn start = (simple_fn)(long)h[0x10 / 4];
    printf("[3] player_start\n");
    fflush(stdout);
    r = start(h);
    printf("[3] rc=%d\n", r);
    fflush(stdout);

    for (int t = 0; t < secs; t++) {
        int pos = -1, dur = -1;
        get_pos(h, &pos);
        get_dur(h, &dur);
        /* +0x134 = wrapper 业务态, +0xfc = VLC 引擎态 */
        printf("[%2ds] pos=%d dur=%d state=%d core=%d rss=%ldKB\n", t, pos, dur,
               h[0x134 / 4], h[0xfc / 4], rss_kb());
        fflush(stdout);
        if (t == 2) {
            printf("[*] re-start (state=%d core=%d)\n", h[0x134 / 4], h[0xfc / 4]);
            fflush(stdout);
            start(h);
        }
        sleep(1);
    }

    printf("[*] stop + reset + destroy\n");
    fflush(stdout);
    stop(h);
    reset(h);
    destroy(h);
    printf("done\n");
    return 0;
}
