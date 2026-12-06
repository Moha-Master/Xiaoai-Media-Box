# third_party：与设备固件匹配的 ubus 头文件

设备（LX05，1.82.10）上的库版本来自 OpenWrt opkg：

```
libubox      2016-02-26-5326ce1046425154ab715387949728cfb09f4083
libubus      2016-01-26-619f3a160de4f417226b69039538882787b3811c
libblobmsg-json 2016-02-26-5326ce1046425154ab715387949728cfb09f4083
```

这里的头文件从以下仓库对应 commit 提取：

- https://github.com/openwrt/libubox @ `5326ce1046425154ab715387949728cfb09f4083`
- https://github.com/openwrt/ubus   @ `619f3a160de4f417226b69039538882787b3811c`

只用于编译，不带实现。运行时链接设备 `/lib` 里的 `.so`。
