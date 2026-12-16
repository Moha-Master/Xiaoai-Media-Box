#ifndef MP_REPORT_H
#define MP_REPORT_H

/* 内置状态上报：替代 scripts/state_reporter.sh。
 *
 * 触发逻辑与脚本一致（三种，任一成立才发一个包）：
 *   1. 事件：status / volume / audio_id 与上次成功上报不同；
 *   2. 位置异常：播放中增量应 ≈ 经过时间，暂停/停止应为 0；
 *      偏差超 seek_tol 或倒退 → 发；
 *   3. 心跳：播放 hb_play 秒 / 其他 hb_idle 秒。
 *
 * POST 体 = player_get_play_status 的原始 ubus 回复（{"code":0,"info":"..."}），
 * 服务端 player.ParseStatus 直接吃。
 *
 * HTTP 走 fork 子进程（阻塞 DNS/网络不影响 uloop 主循环，频率低）；
 * 失败退避 10s，且不推进基线（事件不会漏，只是晚发）。
 */

/* 读 /data/etc/mediaplayer_shell.conf；没有 url 返回 -1（上报关闭）。 */
int report_init(const char *conf_path);
int report_active(void);

/* 每拍调用；内部判断触发（事件/位置异常/心跳，aux_key 变化也算事件），
 * 命中才通过 body_fn 构造 POST 体并发送。aux_key 可为空串。 */
void report_check(int status, int volume, const char *audio_id,
                  int position_ms, const char *aux_key,
                  const char *(*body_fn)(void));

#endif
