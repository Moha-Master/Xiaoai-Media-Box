/* 兼容 shim：设备是 musl 1.1.16（32 位 time_t），交叉工具链是 musl 1.2（time64）。
 *
 * 新 musl 编译出来的代码会把 clock_gettime 改写成 __clock_gettime64，
 * 而旧 musl 没有这个符号，运行时报 "symbol not found"。
 *
 * 这里用旧 musl 的 32 位 clock_gettime 实现一个 __clock_gettime64。
 * 设备上 clock_gettime 的 ABI 是：
 *     int clock_gettime(clockid_t, struct { int32_t tv_sec; int32_t tv_nsec; } *)
 * 新代码期望的 timespec 是 int64_t 两个字段，这里做一次转换。
 */
#include <stdint.h>

typedef int clockid_t;
extern int clock_gettime(clockid_t clk, void *ts32);

struct ts64 {
    int64_t tv_sec;
    int64_t tv_nsec;
};

struct ts32 {
    int32_t tv_sec;
    int32_t tv_nsec;
};

int __clock_gettime64(clockid_t clk, struct ts64 *ts) {
    struct ts32 t;
    int r = clock_gettime(clk, &t);
    if (r == 0) {
        ts->tv_sec = t.tv_sec;
        ts->tv_nsec = t.tv_nsec;
    }
    return r;
}
