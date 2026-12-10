#!/bin/sh
# state_reporter.sh — 小爱音箱设备侧状态主动上报守护脚本
#
# 干什么：在音箱本地每 `interval` 秒读一次 mediaplayer 状态，只在「有意义」时
# 把 ubus 的原始回复 POST 给 xiaoai-mb，让服务端免掉 SSH/云端轮询也能秒级知道
# 播放态、切歌、音量和外部 seek。
#
# 适用设备（2026-12-08 起）：**原厂壳（runtime=stock）的唯一推送通道**。
# 自研增强壳自带内置上报（`device/mediaplayer-shell/src/report.c`，200ms 直接读自家
# 引擎，比本脚本 5s 一轮 `ubus -t` 更快也更省），配置在 `/data/etc/mediaplayer_shell.conf`；
# 固件侧 `etc/init.d/state_reporter` 见那份 conf 存在就不启动本脚本，避免双推。
# 因此：增强壳设备不需要装本脚本；同一台设备上两者并存只会让服务端每 5s 收到两份 POST。
#
# 上报时机（三条，任一成立才发一个包）：
#   1. 事件：status / volume / audio_id 任一与上次成功上报时不同 → 立即发；
#   2. 位置异常：position 相对上次上报的增量与「应该怎样」不符 ——
#      播放中应 ≈ 真实经过时间，暂停/停止时应为 0；偏差超过 seek_tol 或倒退
#      （拖回 / 循环绕回 / 外部 seek）→ 立即发。暂停态也要判，否则暂停中拖
#      进度条要等 30 秒心跳才看得见，服务端的 seek 复核也就拿不到确认帧。
#   3. 心跳：都没变时，播放中每 hb_play 秒、暂停/空闲每 hb_idle 秒发一次，
#      用来纠服务端本地插值的漂移，也是服务端的存活依据（>60s 静默判离线）。
#
# 设计约束（改动前请读，都是实测踩出来的）：
#   · 零写盘：不产生任何日志文件；错误只走 logger（本固件 syslog 在 tmpfs）。
#   · 不用 eval：awk 输出先做字符白名单净化，再整体赋给**一个**变量，最后用
#     ${var%%|*} 逐个取值。audio_id 会被 DLNA 投屏 metadata、米家下发的 payload
#     等内容写入，`eval $(...)` 等于把云端字符串送进 root shell（已实机验证可执行）。
#   · awk 里**不要**在规则块中初始化变量：ubus 的回复是多行的，逐行重置会把
#     已经提取到的值清空（实测得到空结果）。只在 match 成功时赋值即可。
#   · ubus 必须带 -t：mediaplayer 卡死时不带超时的 `ubus call` 会永久挂起
#     （实测 SIGSTOP mediaplayer 后，无 -t 6 秒仍未返回，-t 3 则 3 秒自己退出）。
#   · 时钟用 /proc/uptime：单调、免 fork、不受 RTC 回跳影响（设备开机早期会从
#     2023-12-01 跳到真实时间，用 date +%s 算 elapsed 会变负，心跳就再也不发了）。
#     注意要用默认 IFS 的 `read -r up _`，写成 `IFS= read` 会把整行塞进第一个变量。
#   · curl 失败不更新基线：否则这次变化被当成「已上报」，要等一个心跳才补。
#     基线不推进时 elapsed 会自然变大，expected 跟着变大，不会误判成 leap。
#
# 认证（2026-11 起服务端默认要求）：
#   · 本脚本用 `auth_token` 发 `Authorization: Bearer <密码>`，不把密码放进 URL；
#   · 旧镜像（本脚本刷入之前）只能改 conf 的 url，服务端为兼容保留
#     `/api/device/state?token=<密码>`，刷入本脚本后应把 url 里的 `&token=` 删掉，
#     服务端随后可以移除这条兼容路径。
#
# 配置：/data/etc/state_reporter.conf（本固件既有约定，被 `.` 直接 source）
#   url=http://192.168.1.10:8088/api/device/state?speaker=living
#   auth_token=       # xiaoai-mb 的访问密码（Authorization: Bearer），未启用密码时留空
#   interval=5        # 本地采样间隔（秒）
#   ubus_timeout=5    # ubus call 超时（秒）
#   hb_play=15        # 播放中心跳（秒）
#   hb_idle=30        # 暂停/空闲心跳（秒）
#   seek_tol=8000     # 位置异常容差（毫秒）
# 第一个命令行参数覆盖 url（方便手工试跑）。

CONF=/data/etc/state_reporter.conf

url=""
auth_token=""
interval=5
ubus_timeout=5
hb_play=15
hb_idle=30
seek_tol=8000

[ -f "$CONF" ] && . "$CONF"
[ -n "$1" ] && url="$1"

if [ -z "$url" ]; then
    logger -t state_reporter -p 3 "缺少 url（\$CONF 或第一个参数），退出"
    exit 1
fi

# 已经用 Bearer 了就别再把密码留在 URL 里（老镜像的临时兼容参数）
case "$url" in
    *[?\&]token=*)
        if [ -n "$auth_token" ]; then
            logger -t state_reporter -p 4 "url 里仍有 token=：建议删掉，认证已走 auth_token（Bearer）"
        fi
        ;;
esac

last_key=""
last_pos=""
last_sent=0
first=1
# 上报失败的诊断：只在状态变化或每 10 次时打一条，避免配错后刷爆 syslog
fail_count=0
last_fail=""

while true; do
    raw=$(ubus -t "$ubus_timeout" call mediaplayer player_get_play_status 2>/dev/null)

    # 单调时钟（整数秒），免 fork
    read -r up _ < /proc/uptime
    now=${up%%.*}

    # 一次 awk 取四个字段并做白名单净化（详见文件头的设计约束）
    sig=$(printf '%s' "$raw" | awk '
    {
        if (match($0, /\\"status\\"[[:space:]]*:[[:space:]]*[0-9]+/)) {
            t = substr($0, RSTART, RLENGTH); sub(/.*:[[:space:]]*/, "", t); s = t
        }
        if (match($0, /\\"volume\\"[[:space:]]*:[[:space:]]*[0-9]+/)) {
            t = substr($0, RSTART, RLENGTH); sub(/.*:[[:space:]]*/, "", t); v = t
        }
        if (match($0, /\\"audio_id\\"[[:space:]]*:[[:space:]]*\\"[^\\"]*\\"/)) {
            t = substr($0, RSTART, RLENGTH)
            sub(/.*:[[:space:]]*\\"/, "", t); sub(/\\".*$/, "", t); a = t
        }
        if (match($0, /\\"position\\"[[:space:]]*:[[:space:]]*[0-9]+/)) {
            t = substr($0, RSTART, RLENGTH); sub(/.*:[[:space:]]*/, "", t); p = t
        }
    }
    END {
        gsub(/[^0-9]/, "", s); gsub(/[^0-9]/, "", v); gsub(/[^0-9]/, "", p)
        gsub(/[^A-Za-z0-9_.:-]/, "", a)
        printf "%s|%s|%s|%s", s, v, a, p
    }')

    # 不用 eval：整串赋值不分词、不二次展开，再按 | 逐个切出来
    st=${sig%%|*}
    r1=${sig#*|}
    vol=${r1%%|*}
    r2=${r1#*|}
    aid=${r2%%|*}
    pos=${r2#*|}

    # 解析不出 status 就别 POST（ubus 报错时 stdout 通常是空的，这里是第二层防护）
    if [ -z "$st" ]; then
        sleep "$interval"
        continue
    fi

    key="$st|$vol|$aid"
    send=""

    if [ "$first" = 1 ] || [ "$key" != "$last_key" ]; then
        send="event"
    else
        elapsed=$(( now - last_sent ))
        # 位置异常检测：播放中 position 应该跟着真实时间走，暂停/停止时应该不动。
        # 两种情况的偏差都只可能是有人在 seek（机身、米家、DLNA，或我们自己的
        # 跳转被设备静默忽略后需要复核），所以暂停态也要判——否则暂停中拖进度条
        # 要等一个 30 秒心跳才看得见。
        if [ -n "$pos" ] && [ -n "$last_pos" ]; then
            if [ "$st" = 1 ]; then
                expected=$(( elapsed * 1000 ))
            else
                expected=0
            fi
            delta=$(( pos - last_pos ))
            if [ "$delta" -lt 0 ]; then
                send="rewind"
            elif [ $(( delta - expected )) -gt "$seek_tol" ]; then
                send="leap"
            fi
        fi
        if [ -z "$send" ]; then
            if [ "$st" = 1 ]; then
                [ "$elapsed" -ge "$hb_play" ] && send="hb"
            else
                [ "$elapsed" -ge "$hb_idle" ] && send="hb"
            fi
        fi
    fi

    # 只有 POST 成功才推进基线；失败下一轮自然重试
    if [ -n "$send" ]; then
        # 服务端启用访问密码后必须带 Bearer（-no-password / 未设置密码时可留空）。
        # 分两条 curl 而不是拼接参数：值里带空格时不会被词分割。
        if [ -n "$auth_token" ]; then
            ok=$(curl -s -m 2 -o /dev/null -w '%{http_code}' -X POST \
                -H 'Content-Type: application/json' \
                -H "Authorization: Bearer $auth_token" \
                -d "$raw" "$url" 2>/dev/null)
        else
            ok=$(curl -s -m 2 -o /dev/null -w '%{http_code}' -X POST \
                -H 'Content-Type: application/json' \
                -d "$raw" "$url" 2>/dev/null)
        fi
        # 只有 2xx 才推进基线；失败下一轮自然重试（不推进基线不会漏事件）
        case "$ok" in
            2*) last_key="$key"
                last_pos="$pos"
                last_sent="$now"
                first=0
                fail_count=0
                last_fail="" ;;
            *)
                fail_count=$((fail_count + 1))
                # 首次失败、错误码变化、或每 10 次才记一条
                if [ "$fail_count" = 1 ] || [ "$ok" != "$last_fail" ] || [ $((fail_count % 10)) = 0 ]; then
                    case "$ok" in
                        401|403) logger -t state_reporter -p 4 "认证失败 HTTP $ok：auth_token 与服务端访问密码不一致（连续第 $fail_count 次）" ;;
                        000)     logger -t state_reporter -p 4 "无法连接服务端（检查 url / 网络，连续第 $fail_count 次）" ;;
                        *)       logger -t state_reporter -p 4 "上报失败 HTTP $ok（检查 url / 服务端日志，连续第 $fail_count 次）" ;;
                    esac
                fi
                last_fail="$ok" ;;
        esac
    fi

    sleep "$interval"
done
