/* probe_a: 用厂商 libxiaomimediaplayerlite.so 初始化 libVLC 并播一个短音频。
 *
 * 一次性验证程序，跑几秒就退：
 *   1. 能否 dlopen 引擎库；
 *   2. libvlc_new 能否在外部进程初始化；
 *   3. 能否加载 opus 文件并真的出声（通过 get_time 前进判断）。
 *
 * 不常驻、不改系统、不写配置。放 /tmp 跑。
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef struct libvlc_instance_t libvlc_instance_t;
typedef struct libvlc_media_t libvlc_media_t;
typedef struct libvlc_media_player_t libvlc_media_player_t;

static void on_alarm(int sig) {
    (void)sig;
    fprintf(stderr, "PROBE_TIMEOUT\n");
    _exit(9);
}

#define SYM(h, name) dlsym(h, name)

int main(int argc, char **argv) {
    const char *libpath = "/usr/lib/libxiaomimediaplayerlite.so";
    const char *media = argc > 1 ? argv[1] : "/usr/share/common_sound/bootup.opus";
    int secs = argc > 2 ? atoi(argv[2]) : 3;

    signal(SIGALRM, on_alarm);
    alarm(secs + 8);

    void *h = dlopen(libpath, RTLD_NOW | RTLD_GLOBAL);
    if (!h) {
        fprintf(stderr, "dlopen FAILED: %s\n", dlerror());
        return 1;
    }
    printf("dlopen OK\n");

    libvlc_instance_t *(*f_new)(int, const char *const *) = SYM(h, "libvlc_new");
    void (*f_release)(libvlc_instance_t *) = SYM(h, "libvlc_release");
    libvlc_media_t *(*f_media_new_path)(libvlc_instance_t *, const char *) =
        SYM(h, "libvlc_media_new_path");
    void (*f_media_release)(libvlc_media_t *) = SYM(h, "libvlc_media_release");
    libvlc_media_player_t *(*f_mp_new)(libvlc_instance_t *) = SYM(h, "libvlc_media_player_new");
    void (*f_mp_release)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_release");
    int (*f_mp_set_media)(libvlc_media_player_t *, libvlc_media_t *) =
        SYM(h, "libvlc_media_player_set_media");
    int (*f_mp_play)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_play");
    void (*f_mp_pause)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_pause");
    void (*f_mp_stop)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_stop");
    int (*f_mp_get_time)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_get_time");
    int (*f_mp_get_length)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_get_length");
    int (*f_mp_is_playing)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_is_playing");

    if (!f_new || !f_mp_new || !f_mp_play || !f_media_new_path ||
        !f_mp_set_media || !f_mp_get_time) {
        fprintf(stderr, "dlsym missing essential symbols\n");
        return 1;
    }

    const char *vlcargs[] = {"--aout=alsa", "--no-video", "--no-xlib"};
    libvlc_instance_t *inst = f_new(3, vlcargs);
    if (!inst) {
        fprintf(stderr, "libvlc_new FAILED (args)\n");
        inst = f_new(0, NULL);
        if (!inst) {
            fprintf(stderr, "libvlc_new FAILED (empty)\n");
            return 1;
        }
        printf("libvlc_new OK (empty args)\n");
    } else {
        printf("libvlc_new OK (aout=alsa,no-video)\n");
    }

    libvlc_media_t *m = f_media_new_path(inst, media);
    if (!m) {
        fprintf(stderr, "media_new_path FAILED: %s\n", media);
        return 1;
    }
    printf("media OK: %s\n", media);

    libvlc_media_player_t *mp = f_mp_new(inst);
    if (!mp) {
        fprintf(stderr, "media_player_new FAILED\n");
        return 1;
    }
    f_mp_set_media(mp, m);

    int rc = f_mp_play(mp);
    printf("play rc=%d\n", rc);

    for (int i = 0; i < secs * 4; i++) {
        usleep(250 * 1000);
        int t = f_mp_get_time(mp);
        int len = f_mp_get_length(mp);
        int playing = f_mp_is_playing(mp);
        printf("t=%dms len=%dms playing=%d\n", t, len, playing);
        if (t > 0 && t >= len - 100 && len > 0) break;
    }

    f_mp_stop(mp);
    f_mp_release(mp);
    f_media_release(m);
    f_release(inst);
    printf("PROBE_A_DONE\n");
    return 0;
}
