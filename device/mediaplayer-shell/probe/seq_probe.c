/* seq_probe: 厂商 wrapper 引擎语义全测——暂停/恢复/seek/播完/反复切曲泄漏。
 * 用法：seq_probe
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

typedef struct {
    int *h;
    int (*set_src)(int *, const char *, void *, int);
    int (*prepare)(int *);
    int (*reset)(int *);
    int (*start)(int *);
    int (*stop)(int *);
    int (*pause)(int *);
    int (*seek)(int *, int);
    int (*get_pos)(int *, int *);
    int (*get_dur)(int *, int *);
} P;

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
static int core(P *p) { return p->h[0xfc / 4]; }
static int pos(P *p) { int v = -1; p->get_pos(p->h, &v); return v; }
static int dur(P *p) { int v = -1; p->get_dur(p->h, &v); return v; }

static long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}
/* 等待 core 变成 want，返回耗时 ms；超时 -1 */
static int wait_core(P *p, int want, int ms) {
    long t0 = now_ms();
    while (now_ms() - t0 < ms) {
        if (core(p) == want) return (int)(now_ms() - t0);
        usleep(100000);
    }
    return -1;
}
static void play(P *p, const char *url) {
    p->set_src(p->h, url, NULL, 0);
    p->prepare(p->h);
}

int main(void) {
    void *lib = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    int *(*create)(void) = dlsym(lib, "miplayer_create");
    void (*destroy)(int *) = dlsym(lib, "miplayer_destroy");

    P p = {0};
    p.h = create();
    if (!p.h) return 1;
    p.set_src = (void *)(long)p.h[0x04 / 4];
    p.prepare = (void *)(long)p.h[0x08 / 4];
    p.reset = (void *)(long)p.h[0x0c / 4];
    p.start = (void *)(long)p.h[0x10 / 4];
    p.stop = (void *)(long)p.h[0x14 / 4];
    p.pause = (void *)(long)p.h[0x18 / 4];
    p.seek = (void *)(long)p.h[0x20 / 4];
    p.get_pos = (void *)(long)p.h[0x28 / 4];
    p.get_dur = (void *)(long)p.h[0x2c / 4];

    const char *VOD = "http://192.168.1.122:18100/test.m3u8";
    const char *OPUS = "/usr/share/common_sound/key_prev_next.opus";

    printf("A create: core=%d pos=%d dur=%d\n", core(&p), pos(&p), dur(&p));

    printf("B play vod\n");
    play(&p, VOD);
    printf("B prepared after %dms core=%d dur=%d\n", wait_core(&p, 4, 8000), core(&p), dur(&p));
    p.start(p.h);
    printf("B playing after %dms core=%d\n", wait_core(&p, 3, 4000), core(&p));

    sleep(2);
    printf("C pos=%d\n", pos(&p));
    p.pause(p.h);
    usleep(600000);
    printf("C pause core=%d pos=%d\n", core(&p), pos(&p));
    sleep(1);
    printf("C pause+1s core=%d pos=%d (应冻结)\n", core(&p), pos(&p));
    p.start(p.h);
    usleep(1200000);
    printf("C resume core=%d pos=%d (应继续)\n", core(&p), pos(&p));

    p.seek(p.h, 5000);
    sleep(1);
    printf("D seek5000 core=%d pos=%d\n", core(&p), pos(&p));

    printf("E wait end: rc=%d core=%d pos=%d dur=%d\n", wait_core(&p, 6, 12000), core(&p), pos(&p), dur(&p));

    printf("F switch to opus\n");
    play(&p, OPUS);
    printf("F prepared after %dms core=%d dur=%d\n", wait_core(&p, 4, 4000), core(&p), dur(&p));
    p.start(p.h);
    printf("F play after %dms core=%d pos=%d\n", wait_core(&p, 3, 3000), core(&p), pos(&p));
    sleep(1);
    printf("F pos=%d rss=%ldKB\n", pos(&p), rss_kb());
    p.stop(p.h);
    usleep(300000);
    printf("F stopped core=%d\n", core(&p));

    printf("G 15x switch leak test\n");
    for (int i = 0; i < 15; i++) {
        const char *u = (i % 2) ? OPUS : VOD;
        play(&p, u);
        int r = wait_core(&p, 4, 3000);
        p.start(p.h);
        usleep(700000);
        printf("G%02d %s prep=%d core=%d pos=%d rss=%ldKB\n", i,
               (i % 2) ? "opus" : "vod ", r, core(&p), pos(&p), rss_kb());
    }

    printf("H final stop/reset/destroy\n");
    p.stop(p.h);
    p.reset(p.h);
    destroy(p.h);
    printf("done rss=%ldKB\n", rss_kb());
    return 0;
}
