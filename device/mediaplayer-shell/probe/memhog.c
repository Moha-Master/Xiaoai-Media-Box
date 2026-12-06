/* memhog: 分配并触碰 N MB 常驻内存，观察是否被系统杀。
 * 用法：memhog <MB> <seconds>
 */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

int main(int argc, char **argv) {
    int mb = argc > 1 ? atoi(argv[1]) : 8;
    int secs = argc > 2 ? atoi(argv[2]) : 15;
    size_t n = (size_t)mb * 1024 * 1024;
    char *p = malloc(n);
    if (!p) { fprintf(stderr, "malloc failed\n"); return 1; }
    memset(p, 0x5a, n);
    for (int i = 0; i < secs; i++) {
        /* 周期性再触碰，防止被回收判断 */
        for (size_t j = 0; j < n; j += 4096) p[j]++;
        printf("t=%ds alive mb=%d\n", i, mb);
        fflush(stdout);
        sleep(1);
    }
    free(p);
    printf("done\n");
    return 0;
}
