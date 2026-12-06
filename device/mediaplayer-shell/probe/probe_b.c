/* probe_b: 验证两个 libVLC 播放器能否同时输出到 ALSA。
 *
 * 两种模式：
 *   默认      单 instance + 2 个 media_player
 *   -2        2 个独立 instance + 各 1 个 player
 *
 * 判别标准：两路 get_time 都前进、is_playing 都=1、进程不崩。
 * 不常驻、不改系统，跑几秒就退。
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
    int two_inst = 0;
    const char *m1 = "/usr/share/common_sound/bootup.opus";
    const char *m2 = "/usr/share/common_sound/brainTurnUpVol.opus";
    int secs = 4;

    for (int i = 1; i < argc; i++) {
        if (!strcmp(argv[i], "-2")) two_inst = 1;
        else if (!strcmp(argv[i], "-1")) m1 = argv[++i];
        else if (!strcmp(argv[i], "-2f")) m2 = argv[++i];
        else if (!strcmp(argv[i], "-t")) secs = atoi(argv[++i]);
    }

    signal(SIGALRM, on_alarm);
    alarm(secs + 10);

    void *h = dlopen("/usr/lib/libxiaomimediaplayerlite.so", RTLD_NOW | RTLD_GLOBAL);
    if (!h) { fprintf(stderr, "dlopen FAILED: %s\n", dlerror()); return 1; }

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
    void (*f_mp_stop)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_stop");
    int (*f_mp_get_time)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_get_time");
    int (*f_mp_is_playing)(libvlc_media_player_t *) = SYM(h, "libvlc_media_player_is_playing");

    if (!f_new || !f_mp_new || !f_media_new_path || !f_mp_set_media || !f_mp_play) {
        fprintf(stderr, "dlsym missing\n");
        return 1;
    }

    const char *vlcargs[] = {"--aout=alsa", "--no-video", "--no-xlib"};

    libvlc_instance_t *inst1 = f_new(3, vlcargs);
    libvlc_instance_t *inst2 = two_inst ? f_new(3, vlcargs) : inst1;
    if (!inst1 || !inst2) {
        fprintf(stderr, "libvlc_new FAILED (two_inst=%d)\n", two_inst);
        return 1;
    }
    printf("instances OK (two_inst=%d)\n", two_inst);

    libvlc_media_t *ma = f_media_new_path(inst1, m1);
    libvlc_media_t *mb = f_media_new_path(inst2, m2);
    if (!ma || !mb) { fprintf(stderr, "media new FAILED\n"); return 1; }

    libvlc_media_player_t *pa = f_mp_new(inst1);
    libvlc_media_player_t *pb = f_mp_new(inst2);
    if (!pa || !pb) { fprintf(stderr, "player new FAILED\n"); return 1; }

    f_mp_set_media(pa, ma);
    f_mp_set_media(pb, mb);

    printf("play A rc=%d\n", f_mp_play(pa));
    usleep(300 * 1000);
    printf("play B rc=%d\n", f_mp_play(pb));

    int ok_a = 0, ok_b = 0;
    for (int i = 0; i < secs * 4; i++) {
        usleep(250 * 1000);
        int ta = f_mp_get_time(pa), tb = f_mp_get_time(pb);
        int ba = f_mp_is_playing(pa), bb = f_mp_is_playing(pb);
        printf("A t=%d playing=%d | B t=%d playing=%d\n", ta, ba, tb, bb);
        if (ta > 500) ok_a = 1;
        if (tb > 500) ok_b = 1;
    }

    printf("RESULT a_advanced=%d b_advanced=%d\n", ok_a, ok_b);

    f_mp_stop(pa);
    f_mp_stop(pb);
    f_mp_release(pa);
    f_mp_release(pb);
    f_media_release(ma);
    f_media_release(mb);
    if (two_inst) f_release(inst2);
    f_release(inst1);
    printf("PROBE_B_DONE\n");
    return 0;
}
