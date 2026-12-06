/* vidoff_probe: prepare 后禁用视频轨，验证内存与播放是否正常。
 * 用法：vidoff_probe <url> [seconds] [disable:0|1]
 * 说明：libvlc_video_set_track 由 libxiaomimediaplayerlite.so 动态导出
 *       （.dynsym 可见，st_value 0x4e368），可直接 dlsym。
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

typedef int *(*create_fn)(void);
typedef void (*destroy_fn)(int *);
typedef int (*set_src_fn)(int *, const char *, void *, int);
typedef int (*simple_fn)(int *);
typedef int (*get_int_fn)(int *, int *);
typedef int (*track_count_fn)(int *);
typedef int (*get_track_fn)(int *);
typedef int (*set_track_fn)(int *, int);

static long rss_kb(void) {
    FILE *f = fopen("/proc/self/status", "r");
    char line[256]; long kb = -1;
    if (!f) return -1;
    while (fgets(line, sizeof line, f))
        if (!strncmp(line, "VmRSS:", 6)) { sscanf(line + 6, "%ld", &kb); break; }
    fclose(f);
    return kb;
}
static long now_ms(void) { struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec*1000L+t.tv_nsec/1000000L; }
static int core(int *h) { return h[0xfc/4]; }
static int wait_core(int *h, int want, int ms) {
    long t0 = now_ms();
    while (now_ms() - t0 < ms) { if (core(h) == want) return (int)(now_ms()-t0); usleep(100000); }
    return -1;
}

int main(int argc, char **argv) {
    if (argc < 2) { fprintf(stderr, "usage: %s <url> [sec] [disable]\n", argv[0]); return 2; }
    const char *url = argv[1];
    int secs = argc > 2 ? atoi(argv[2]) : 20;
    int disable = argc > 3 ? atoi(argv[3]) : 1;

    void *lib = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    create_fn create = (create_fn)dlsym(lib, "miplayer_create");
    destroy_fn destroy = (destroy_fn)dlsym(lib, "miplayer_destroy");
    track_count_fn tcount = (track_count_fn)dlsym(lib, "libvlc_video_get_track_count");
    get_track_fn tget = (get_track_fn)dlsym(lib, "libvlc_video_get_track");
    set_track_fn tset = (set_track_fn)dlsym(lib, "libvlc_video_set_track");
    printf("syms: tcount=%p tget=%p tset=%p\n", (void*)tcount, (void*)tget, (void*)tset);
    if (!create || !tcount || !tget || !tset) { fprintf(stderr, "missing syms\n"); return 1; }

    int *h = create();
    if (!h) return 1;
    set_src_fn set_src = (set_src_fn)(long)h[0x04/4];
    simple_fn prepare = (simple_fn)(long)h[0x08/4];
    simple_fn start = (simple_fn)(long)h[0x10/4];
    simple_fn stop = (simple_fn)(long)h[0x14/4];
    simple_fn reset = (simple_fn)(long)h[0x0c/4];
    get_int_fn get_pos = (get_int_fn)(long)h[0x28/4];
    get_int_fn get_dur = (get_int_fn)(long)h[0x2c/4];

    printf("set_src rc=%d\n", set_src(h, url, NULL, 0));
    printf("prepare rc=%d\n", prepare(h));
    printf("prepared in %dms core=%d rss=%ldKB\n", wait_core(h, 8, 15000), core(h), rss_kb());

    int *mp = (int *)(long)h[0x18c/4];
    printf("mp=%p tracks=%d cur=%d\n", (void*)mp, tcount(mp), tget(mp));
    if (disable) {
        int r = tset(mp, -1);
        printf("set_track(-1) rc=%d now cur=%d\n", r, tget(mp));
    }

    start(h);
    printf("started core=%d\n", core(h));
    for (int t = 0; t < secs; t++) {
        int pos = -1, dur = -1;
        get_pos(h, &pos); get_dur(h, &dur);
        printf("[%2ds] core=%d pos=%d dur=%d cur=%d rss=%ldKB\n", t, core(h), pos, dur, tget(mp), rss_kb());
        fflush(stdout);
        sleep(1);
    }
    stop(h); reset(h); destroy(h);
    printf("done\n");
    return 0;
}
