#ifndef MP_ENGINE_H
#define MP_ENGINE_H

/* 引擎封装：dlopen 厂商 libxiaomimediaplayerlite.so，暴露最小播放接口。
 *
 * 壳本身是动态链接的 musl 程序，dlopen 已由 probe_a 验证可行。
 * 这里只做「一个主播放器」；overlay（TTS）在片 5 再加。
 */

int engine_init(void);
void engine_shutdown(void);

int engine_play_url(const char *url);
/* 备播不发声：prepare+seek、不 start，对外表现为暂停（见 engine.c armed 注释）。
 * 用于「暂停态的覆盖层恢复」，杜绝 start 后再补 pause 的漏声窗口。 */
int engine_arm(const char *url, int seek_ms);
int engine_pause(void);
int engine_resume(void);
int engine_stop(void);
int engine_seek_ms(int ms);

int engine_get_time_ms(void);
int engine_get_length_ms(void);
int engine_is_playing(void);
/* 返回契约里的状态：0 停止 / 1 播放 / 2 暂停 / 3 过渡 */
int engine_get_status(void);
/* 原始 libvlc_state_t */
int engine_get_raw_state(void);
/* 取走并清零 EndReached 事件标志 */
int engine_take_ended(void);

#endif
