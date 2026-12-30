#!/bin/sh
# Docker 默认安装入口：镜像内 /app/plugins 为 builder 按最终 Linux 字节签名的只读载荷。
# 命名卷或绑定挂载可能遮蔽镜像的 /root/.goalos；每次启动精确对账插件树，再交给同一启动健康闸。
# 只重建 plugins：config/logs/events 及 Goals 等持久状态绝不在安装阶段删除。
set -eu
rm -rf /root/.goalos/plugins
mkdir -p /root/.goalos/plugins
cp -a /app/plugins/. /root/.goalos/plugins/
exec goalos-daemon "$@"
