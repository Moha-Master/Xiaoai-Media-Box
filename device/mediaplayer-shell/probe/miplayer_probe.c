/* miprobe: 运行时解析 miplayer_create 句柄的函数表（槽位→文件偏移） */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>

int main(void) {
    void *h = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!h) { fprintf(stderr, "dlopen: %s\n", dlerror()); return 1; }
    Dl_info self;
    if (!dladdr((void *)&main, &self)) { fprintf(stderr, "dladdr self fail\n"); return 1; }
    /* 库基址：用已知导出反推 */
    void *sym = dlsym(h, "miplayer_create");
    if (!sym) { fprintf(stderr, "no miplayer_create\n"); return 1; }
    Dl_info si;
    dladdr(sym, &si);
    unsigned long base = (unsigned long)si.dli_fbase;
    printf("lib base=%p miplayer_create=%p (off=0x%lx)\n",
           (void *)base, sym, (unsigned long)sym - base);

    int *(*create)(void) = (int *(*)(void))sym;
    int *hnd = create();
    printf("handle=%p\n", (void *)hnd);
    if (!hnd) return 1;
    for (int i = 0; i < 19; i++) {
        unsigned long f = (unsigned long)hnd[i];
        Dl_info fi;
        const char *nm = "";
        if (f && dladdr((void *)f, &fi) && fi.dli_sname) nm = fi.dli_sname;
        printf("slot +0x%02x: off=0x%lx  %s\n", i * 4, f ? f - base : 0, nm);
    }
    /* 内部字段快照（word 索引 = 偏移/4） */
    printf("w0x10=%d w0x11=%d w0x13=%d w0x16=%d w0x40=0x%x w0x4d=%d w0x4e=0x%x w0x5e=0x%x w0x5f=%d w0x61=0x%x\n",
           hnd[0x10], hnd[0x11], hnd[0x13], hnd[0x16], hnd[0x40], hnd[0x4d],
           hnd[0x4e], hnd[0x5e], hnd[0x5f], hnd[0x61]);
    return 0;
}
