/* prepause_probe: 钉死 wrapper +0x1c pre_pause 的真实语义。
 *
 * 背景：overlay_finish 恢复「暂停态的主曲」时，现行做法是 start 出声后
 * 补 seek+pause，会漏出一瞬音乐（2026-12-19 排查）。厂商槽位表里有
 * pre_pause，若它是「让 start 以暂停态落地」，恢复路径就能完全不出声。
 *
 * 场景：
 *   A 基线        prepare→start            预期 core 3、pos 前进
 *   B pre_pause   prepare→pre_pause→start  看 core 是否 4、pos 是否静止
 *   C B+再start    恢复播放：pos 应开始前进
 *   D B+seek      暂停态 seek→start，看能否从新位置播（恢复点位关键）
 *   E 对照        start 后 pause（现行补做路径的引擎侧表现 + 残余播放量）
 *
 * 独立 miplayer 实例，与生产壳并行；只吃一份句柄内存，跑完即销毁。
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <time.h>
#include <unistd.h>

static struct {
    int *h;
    int (*set_src)(int *, const char *, void *, int);
    int (*prepare)(int *);
    int (*reset)(int *);
    int (*start)(int *);
    int (*stop)(int *);
    int (*pause)(int *);
    int (*pre_pause)(int *);
    int (*seek)(int *, int);
    int (*get_pos)(int *, int *);
    int (*get_dur)(int *, int *);
} P;

static int core(void) { return P.h ? P.h[0xfc / 4] : 0; }
static int pos(void)  { int v = -1; P.get_pos(P.h, &v); return v; }

static long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

/* 每 100ms 采一发 core/pos，连采 ms 毫秒 */
static void watch(const char *tag, long ms) {
    long t0 = now_ms();
    printf("%s:", tag);
    while (now_ms() - t0 < ms) {
        printf(" [%ldms c=%d p=%d]", now_ms() - t0, core(), pos());
        fflush(stdout);
        usleep(100000);
    }
    printf("\n");
    fflush(stdout);
}

/* 换新媒资并等 prepared（core 8）；失败返回 -1 */
static int open_media(const char *url) {
    P.stop(P.h);
    P.reset(P.h);
    usleep(100000);
    if (P.set_src(P.h, url, NULL, 0) != 0) { printf("set_src 失败\n"); return -1; }
    if (P.prepare(P.h) != 0) { printf("prepare 失败\n"); return -1; }
    long t0 = now_ms();
    while (now_ms() - t0 < 10000) {
        int c = core();
        if (c == 8 || c == 4 || c == 3) {
            printf("  prepared: core=%d 用时 %ldms", c, now_ms() - t0);
            int d = -1;
            P.get_dur(P.h, &d);
            printf(" dur=%d\n", d);
            return 0;
        }
        usleep(100000);
    }
    printf("等 prepared 超时 core=%d\n", core());
    return -1;
}

int main(void) {
    const char *URL = "/tmp/test_60s.mp3";
    void *lib = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!lib) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    int *(*create)(void) = dlsym(lib, "miplayer_create");
    void (*destroy)(int *) = dlsym(lib, "miplayer_destroy");
    P.h = create();
    if (!P.h) { fprintf(stderr, "miplayer_create 失败\n"); return 1; }
    P.set_src   = (void *)(long)P.h[0x04 / 4];
    P.prepare   = (void *)(long)P.h[0x08 / 4];
    P.reset     = (void *)(long)P.h[0x0c / 4];
    P.start     = (void *)(long)P.h[0x10 / 4];
    P.stop      = (void *)(long)P.h[0x14 / 4];
    P.pause     = (void *)(long)P.h[0x18 / 4];
    P.pre_pause = (void *)(long)P.h[0x1c / 4];
    P.seek      = (void *)(long)P.h[0x20 / 4];
    P.get_pos   = (void *)(long)P.h[0x28 / 4];
    P.get_dur   = (void *)(long)P.h[0x2c / 4];
    printf("handle=%p pre_pause=%p\n", (void *)P.h, (void *)P.pre_pause);
    fflush(stdout);

    /* A 基线 */
    printf("== A start-from-prepared ==\n");
    if (open_media(URL) == 0) {
        P.start(P.h);
        watch("A", 1200);
    }

    /* B pre_pause → start */
    printf("== B pre_pause before start ==\n");
    if (open_media(URL) == 0) {
        int rc = P.pre_pause(P.h);
        printf("  pre_pause rc=%d core=%d\n", rc, core());
        usleep(300000);
        printf("  +300ms core=%d pos=%d\n", core(), pos());
        P.start(P.h);
        watch("B", 1800);
        /* C 再 start 恢复 */
        printf("== C start again (resume) ==\n");
        P.start(P.h);
        watch("C", 1200);
    }

    /* D pre_pause → seek → start：暂停恢复点位 */
    printf("== D pre_pause + seek before start ==\n");
    if (open_media(URL) == 0) {
        P.pre_pause(P.h);
        usleep(200000);
        int rc = P.seek(P.h, 10000);
        printf("  seek rc=%d core=%d pos=%d\n", rc, core(), pos());
        P.start(P.h);
        watch("D-start", 800);
    }

    /* E 对照：start 后 pause（现行 overlay_finish 补做路径） */
    printf("== E control: pause after start ==\n");
    if (open_media(URL) == 0) {
        P.start(P.h);
        usleep(600000);
        printf("  +600ms core=%d pos=%d → pause()\n", core(), pos());
        P.pause(P.h);
        watch("E", 1200);
    }

    P.stop(P.h);
    P.reset(P.h);
    destroy(P.h);
    printf("done\n");
    return 0;
}
