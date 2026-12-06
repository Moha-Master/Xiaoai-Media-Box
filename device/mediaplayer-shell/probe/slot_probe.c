/* slot_probe: 无数据源状态下逐个调 miplayer 句柄槽函数，靠 wrapper 自身的
 * fprintf 日志确认每个槽的函数名/语义。空句柄下这些都是安全早退路径。 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>

int main(void) {
    void *h = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!h) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    int *(*create)(void) = dlsym(h, "miplayer_create");
    void (*destroy)(int *) = dlsym(h, "miplayer_destroy");
    if (!create || !destroy) return 1;

    int *hnd = create();
    if (!hnd) return 1;
    printf("handle=%p\n", (void *)hnd);
    fflush(stdout);

    typedef int (*fn1)(int *);
    typedef int (*fn2)(int *, int);
    static const int slots[] = {0x00, 0x04, 0x08, 0x0c, 0x10, 0x14, 0x18, 0x1c,
                                0x20, 0x24, 0x28, 0x2c, 0x30, 0x34, 0x38, 0x3c, 0x40, 0x44, 0x48};
    int tag = 1;
    for (unsigned i = 0; i < sizeof(slots) / sizeof(slots[0]); i++) {
        int off = slots[i];
        void *fp = (void *)(long)hnd[off / 4];
        printf("\n===== slot +0x%02x fn=%p =====\n", off, fp);
        fflush(stdout);
        fflush(stderr);
        if (off == 0x00) {
            ((int (*)(int *, const char *))fp)(hnd, "probe");
        } else if (off == 0x44) {
            ((int (*)(float, int *, int))fp)(1.0f, hnd, 50000);
        } else if (off == 0x48 || off == 0x40) {
            ((int (*)(float, int *))fp)(0.5f, hnd);
        } else if (off == 0x20 || off == 0x34 || off == 0x38 || off == 0x3c) {
            ((fn2)fp)(hnd, 1);
        } else if (off == 0x28 || off == 0x2c) {
            int out = -7;
            ((fn2)fp)(hnd, (int)&out);
            printf("--> out=%d\n", out);
        } else {
            ((fn1)fp)(hnd);
        }
        fflush(stdout);
    }
    printf("\n== destroy ==\n");
    destroy(hnd);
    return 0;
}
