#!/usr/bin/env bash
# 清理 oneoss 的历史镜像与悬空层，只保留当前版本。
#
# 用法：
#   ./scripts/prune-images.sh            # 执行清理
#   ./scripts/prune-images.sh --dry-run  # 只打印计划，不动手
#
# 安全性：
#   - 保留 internal/version/version.go 里的当前版本
#   - 跳过任何被容器（含已停止）引用的镜像
#   - 悬空层只删 history 里含 oneoss 痕迹的，不碰其他项目

set -euo pipefail

cd "$(dirname "$0")/.."

VERSION=$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go | head -1)
[ -n "$VERSION" ] || { echo "错误: 无法读取版本号" >&2; exit 1; }
KEEP="oneoss:${VERSION}"

DRY=0
[ "${1:-}" = "--dry-run" ] && DRY=1

run() {
	if [ "$DRY" = "1" ]; then
		printf '  \033[33m[dry-run]\033[0m %s\n' "$*"
	else
		"$@"
	fi
}

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }

# ---------------------------------------------------------------- 前置检查
docker image inspect "$KEEP" >/dev/null 2>&1 || {
	echo "错误: 找不到 ${KEEP}，先构建或拉取再清理" >&2
	exit 1
}

# 被任何容器（含已停止）按名字引用的镜像，一律不动。
#
# 不能用 --filter ancestor=<tag>：它按镜像 ID 匹配，多个 tag 指向同一
# 镜像时会误判成"在用"。这里精确比对容器创建时记录的镜像名。
in_use() {
	local ref="$1"
	docker ps -a --format '{{.Image}}' 2>/dev/null | grep -qx "$ref"
}

# ---------------------------------------------------------------- 1. 旧 tag
log "保留 ${KEEP}，清理其余 oneoss 标签"

removed_tags=0
kept_in_use=0
for tag in $(docker images oneoss --format '{{.Tag}}' | sort -u); do
	[ "$tag" = "$VERSION" ] && continue
	ref="oneoss:${tag}"
	if in_use "$ref"; then
		printf '  \033[33m跳过\033[0m %s（有容器在用）\n' "$ref"
		kept_in_use=$((kept_in_use + 1))
		continue
	fi
	if [ "$DRY" = "1" ]; then
		printf '  \033[33m[dry-run]\033[0m 删除 %s\n' "$ref"
		removed_tags=$((removed_tags + 1))
	elif docker rmi "$ref" >/dev/null 2>&1; then
		printf '  \033[32m✓\033[0m %s\n' "$ref"
		removed_tags=$((removed_tags + 1))
	else
		printf '  \033[31m✗\033[0m %s 删除失败\n' "$ref"
	fi
done

# ---------------------------------------------------------------- 2. 悬空层
log "清理 oneoss 悬空层"

removed_layers=0
for id in $(docker images -f dangling=true -q 2>/dev/null | sort -u); do
	# 只认 history 里出现过 oneoss 的层，避免误删其他项目的构建残留
	if ! docker history --no-trunc "$id" 2>/dev/null | grep -qi "oneoss"; then
		continue
	fi
	if [ "$DRY" = "1" ]; then
		printf '  \033[33m[dry-run]\033[0m 删除悬空层 %s\n' "$(echo "$id" | cut -c1-12)"
		removed_layers=$((removed_layers + 1))
	elif docker rmi "$id" >/dev/null 2>&1; then
		printf '  \033[32m✓\033[0m 悬空层 %s\n' "$(echo "$id" | cut -c1-12)"
		removed_layers=$((removed_layers + 1))
	fi
done

# ---------------------------------------------------------------- 汇总
echo
log "完成：删除 ${removed_tags} 个旧标签、${removed_layers} 个悬空层"
[ "$kept_in_use" -gt 0 ] && log "有 ${kept_in_use} 个镜像因被容器引用而跳过"

if [ "$DRY" = "0" ]; then
	echo
	docker images oneoss --format '  剩余: {{.Repository}}:{{.Tag}}  {{.Size}}'
fi
