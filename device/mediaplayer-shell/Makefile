# mediaplayer-shell 片 1 构建
#
# 依赖设备固件里的动态库（2016 版 OpenWrt ubus 栈），头文件在 third_party/。
TC      ?= /webservices/xiaoai-lx05/firmware/arm-linux-musleabihf-cross/bin/arm-linux-musleabihf-gcc
ROOTFS  ?= /webservices/xiaoai-lx05/rootfs_patched

CFLAGS  ?= -Os -Wall -Wextra
INC      = -Ithird_party -Ithird_party/libubox -Ithird_party/ubus -Ithird_party/cjson
LDFLAGS  = 
LDLIBS   = third_party/prebuilt/libubus.a third_party/prebuilt/libubox.a -ldl

BIN      = mediaplayer-shell

all: $(BIN)

SRCS = src/shell.c src/engine.c src/queue.c src/volume.c src/report.c third_party/cjson/cJSON.c src/compat_time64.c

$(BIN): $(SRCS)
	$(TC) $(CFLAGS) $(INC) -o $@ $(SRCS) $(LDFLAGS) $(LDLIBS)

# 片 7：镜像里替换 /usr/bin/mediaplayer。对象名必须与原厂一致（mediaplayer），
# App / 云端 / HA 的 ubus 调用才无感。产物默认也命名为 mediaplayer。
release: mediaplayer

mediaplayer: $(SRCS)
	$(TC) $(CFLAGS) $(INC) -DMP_OBJECT_NAME='"mediaplayer"' -o $@ $(SRCS) $(LDFLAGS) $(LDLIBS)

clean:
	rm -f mediaplayer-shell mediaplayer

.PHONY: all clean
