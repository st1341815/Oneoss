#!/bin/sh
# oneoss 容器入口。
#
# 职责只有两件：把数据目录的属主对齐到 PUID/PGID，然后降权 exec。
# 刻意不用 adduser/addgroup：alpine 的 deluser 不删同名组，紧接着
# addgroup 会因"组已存在"非零退出，配合 set -e 会让容器直接起不来。
# su-exec 接受数字 uid:gid，不要求用户在 /etc/passwd 里存在，最省事。

set -eu

log() { echo "[entrypoint] $*" >&2; }

# 让 `docker run oneoss:1.0.0 --version` 这种直觉用法能工作：
# 首参以 - 开头时，补上二进制名再转发。
case "${1:-}" in
	-*) set -- /usr/local/bin/oneoss "$@" ;;
esac

# 用户显式指定了 --user：已经在目标身份下，不再 chown（也没权限）
if [ "$(id -u)" != "0" ]; then
	log "以非 root 启动 (uid=$(id -u) gid=$(id -g))，跳过权限处理"
	exec "$@"
fi

PUID="${PUID:-1000}"
PGID="${PGID:-1000}"
DATA_DIR="${OSS_DATA_DIR:-/data}"
ROOTS_DIR="${OSS_ROOTS:-/buckets}"

# 数据目录必须可写，否则 bbolt 打不开
mkdir -p "$DATA_DIR"
if ! chown -R "${PUID}:${PGID}" "$DATA_DIR" 2>/dev/null; then
	log "警告：无法 chown $DATA_DIR（可能挂在 NFS/SMB 或只读卷上），继续尝试启动"
fi

# 目录桶根只改根与一级子目录，不递归——那里可能是几十万张照片
if [ -d "$ROOTS_DIR" ]; then
	chown "${PUID}:${PGID}" "$ROOTS_DIR" 2>/dev/null || true
	for d in "$ROOTS_DIR"/*/; do
		[ -d "$d" ] && chown "${PUID}:${PGID}" "$d" 2>/dev/null || true
	done
fi

exec su-exec "${PUID}:${PGID}" "$@"
