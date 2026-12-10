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
TEST_BIN = tests/run_tests
HOST_CC  ?= gcc

all: $(BIN)

# 主机侧纯逻辑单测：不依赖 ubus/libubox（loadmore.c 用 LOADMORE_PURE 去掉运行时）。
TEST_SRCS = tests/test_main.c tests/test_queue.c tests/test_loadmore.c \
            src/queue.c src/loadmore.c third_party/cjson/cJSON.c src/compat_time64.c

test: $(TEST_BIN)
	./$(TEST_BIN)

$(TEST_BIN): $(TEST_SRCS) src/queue.h src/loadmore.h
	$(HOST_CC) -std=c11 -Wall -Wextra -DLOADMORE_PURE -Ithird_party/cjson -Isrc \
		-o $@ $(TEST_SRCS)

SRCS = src/shell.c src/engine.c src/queue.c src/volume.c src/report.c src/http.c src/loadmore.c third_party/cjson/cJSON.c src/compat_time64.c

$(BIN): $(SRCS)
	$(TC) $(CFLAGS) $(INC) -o $@ $(SRCS) $(LDFLAGS) $(LDLIBS)

# 片 7：镜像里替换 /usr/bin/mediaplayer。对象名必须与原厂一致（mediaplayer），
# App / 云端 / HA 的 ubus 调用才无感。产物默认也命名为 mediaplayer。
release: mediaplayer

mediaplayer: $(SRCS)
	$(TC) $(CFLAGS) $(INC) -DMP_OBJECT_NAME='"mediaplayer"' -o $@ $(SRCS) $(LDFLAGS) $(LDLIBS)

clean:
	rm -f mediaplayer-shell mediaplayer $(TEST_BIN)

.PHONY: all clean test
