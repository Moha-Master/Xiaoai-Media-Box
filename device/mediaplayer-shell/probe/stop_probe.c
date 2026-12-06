/* stop_probe: 验证 wrapper 的 stop / reset / pre_pause 对引擎态的影响 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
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
    int (*pre_pause)(int *);
    int (*get_pos)(int *, int *);
} P;

static int core(P *p) { return p->h[0xfc / 4]; }
static int pos(P *p) { int v = -1; p->get_pos(p->h, &v); return v; }
static long now_ms(void) { struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec*1000L+t.tv_nsec/1000000L; }
static void watch(P *p, const char *tag, int ms) {
    long t0 = now_ms();
    printf("%s:", tag);
    while (now_ms() - t0 < ms) { printf(" %d", core(p)); fflush(stdout); usleep(200000); }
    printf(" pos=%d\n", pos(p));
}
static void play(P *p, const char *u) {
    p->set_src(p->h, u, NULL, 0); p->prepare(p->h);
    usleep(1200000);
    p->start(p->h); usleep(800000);
}

int main(void) {
    void *lib = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    int *(*create)(void) = dlsym(lib, "miplayer_create");
    void (*destroy)(int *) = dlsym(lib, "miplayer_destroy");
    P p = {0};
    p.h = create();
    p.set_src = (void *)(long)p.h[0x04/4];
    p.prepare = (void *)(long)p.h[0x08/4];
    p.reset = (void *)(long)p.h[0x0c/4];
    p.start = (void *)(long)p.h[0x10/4];
    p.stop = (void *)(long)p.h[0x14/4];
    p.pause = (void *)(long)p.h[0x18/4];
    p.pre_pause = (void *)(long)p.h[0x1c/4];
    p.get_pos = (void *)(long)p.h[0x28/4];
    const char *VOD = "http://192.168.1.122:18100/test.m3u8";

    play(&p, VOD);
    printf("after play core=%d pos=%d\n", core(&p), pos(&p));

    printf("== stop() ==\n");
    p.stop(p.h);
    watch(&p, "stop   ", 3000);

    play(&p, VOD);
    printf("== stop()+reset() ==\n");
    p.stop(p.h);
    p.reset(p.h);
    watch(&p, "stop+rs", 3000);

    play(&p, VOD);
    printf("== pre_pause() ==\n");
    p.pre_pause(p.h);
    watch(&p, "prepaus", 2000);

    play(&p, VOD);
    printf("== pause() ==\n");
    p.pause(p.h);
    watch(&p, "pause  ", 2000);

    play(&p, VOD);
    printf("== stop() x2 + reset() ==\n");
    p.stop(p.h); usleep(300000); p.stop(p.h); p.reset(p.h);
    watch(&p, "st2+rs ", 3000);

    printf("== destroy while playing ==\n");
    play(&p, VOD);
    destroy(p.h);
    printf("destroyed ok\n");
    return 0;
}
