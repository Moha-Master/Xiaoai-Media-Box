/* slot_probe2: fork 隔离逐槽调用，靠 wrapper 日志钉死每个槽语义。 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/wait.h>
#include <unistd.h>

static int (*create_done)(void);

int main(void) {
    void *h = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!h) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    int *(*create)(void) = dlsym(h, "miplayer_create");
    void (*destroy)(int *) = dlsym(h, "miplayer_destroy");
    Dl_info si;
    dladdr(create, &si);
    unsigned long base = (unsigned long)si.dli_fbase;

    int *hnd = create();
    if (!hnd) return 1;
    printf("handle=%p base=%p\n", (void *)hnd, (void *)base);
    fflush(stdout);

    static const int slots[] = {0x04, 0x08, 0x0c, 0x10, 0x14, 0x18, 0x1c,
                                0x20, 0x24, 0x28, 0x2c, 0x30, 0x34, 0x38,
                                0x3c, 0x40, 0x44, 0x48};
    const char *URL = "http://127.0.0.1:1/x";
    for (unsigned i = 0; i < sizeof(slots) / sizeof(slots[0]); i++) {
        int off = slots[i];
        void *fp = (void *)(long)hnd[off / 4];
        printf("\n===== slot +0x%02x off=0x%lx =====\n", off,
               (unsigned long)fp - base);
        fflush(stdout);
        fflush(stderr);
        pid_t p = fork();
        if (p == 0) {
            /* 子进程试调用；崩溃只死自己 */
            switch (off) {
            case 0x04: ((int (*)(int *, const char *))fp)(hnd, URL); break;
            case 0x08: ((int (*)(int *))fp)(hnd); break;
            case 0x0c: ((int (*)(int *))fp)(hnd); break;
            case 0x10: ((int (*)(int *))fp)(hnd); break;
            case 0x14: ((int (*)(int *))fp)(hnd); break;
            case 0x18: ((int (*)(int *))fp)(hnd); break;
            case 0x1c: ((int (*)(int *))fp)(hnd); break;
            case 0x20: ((int (*)(int *, int))fp)(hnd, 5000); break;
            case 0x24: ((int (*)(int *))fp)(hnd); break;
            case 0x28: { int o = -7; ((int (*)(int *, int *))fp)(hnd, &o); printf("--> out=%d\n", o); } break;
            case 0x2c: { int o = -7; ((int (*)(int *, int *))fp)(hnd, &o); printf("--> out=%d\n", o); } break;
            case 0x30: ((int (*)(int *))fp)(hnd); break;
            case 0x34: ((int (*)(int *, int))fp)(hnd, 1); break;
            case 0x38: ((int (*)(int *, int))fp)(hnd, 1); break;
            case 0x3c: ((int (*)(int *, int))fp)(hnd, 1); break;
            case 0x40: ((int (*)(float, int *))fp)(0.5f, hnd); break;
            case 0x44: ((int (*)(float, int *, int))fp)(1.0f, hnd, 50000); break;
            case 0x48: ((int (*)(float, int *))fp)(0.5f, hnd); break;
            }
            fflush(stdout);
            fflush(stderr);
            _exit(0);
        }
        int ws;
        waitpid(p, &ws, 0);
        if (!WIFEXITED(ws) || WEXITSTATUS(ws) != 0)
            printf("--> child died sig=%d\n", WIFSIGNALED(ws) ? WTERMSIG(ws) : -1);
        /* 若 set_data_source 成功了，后面的槽就带上了真实管线 */
    }
    printf("\n== destroy ==\n");
    fflush(stdout);
    int *h2 = create();          /* 新句柄，避开半初始化状态 */
    if (h2) destroy(h2);
    return 0;
}
