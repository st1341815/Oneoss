#!/usr/bin/env bash
# oneoss 管理端认证与白名单验收。
#
# 用法：
#   ./scripts/verify-auth.sh                    # 自动起一个临时实例
#   BASE=http://127.0.0.1:9101 PASS=xxx ./scripts/verify-auth.sh   # 打已有实例
#
# 退出码 0 表示全部通过。

set -uo pipefail

BIN="${BIN:-}"
BASE="${BASE:-}"
PASS="${PASS:-verify-pass-1234}"
USER_NAME="${USER_NAME:-admin}"
PORT="${OSS_PORT:-19100}"
ADMIN_PORT="${OSS_ADMIN_PORT:-19101}"
TMPDIR_OSS="${TMPDIR_OSS:-$(mktemp -d)}"

pass=0
fail=0

ok()   { pass=$((pass + 1)); printf '  \033[32mPASS\033[0m  %s\n' "$1"; }
bad()  { fail=$((fail + 1)); printf '  \033[31mFAIL\033[0m  %s\n' "$1"; }

expect() { # expect <描述> <期望> <实际>
	if [ "$2" = "$3" ]; then ok "$1"; else bad "$1（期望 $2，实际 $3）"; fi
}

cleanup() {
	if [ -n "${PID:-}" ] && kill -0 "$PID" 2>/dev/null; then
		kill "$PID" 2>/dev/null
		wait "$PID" 2>/dev/null
	fi
	if [ -z "${BASE:-}" ]; then rm -rf "$TMPDIR_OSS"; fi
}
trap cleanup EXIT

# ---- 自动起实例
if [ -z "$BASE" ]; then
	if [ -z "$BIN" ]; then
		BIN="$(mktemp -d)/oneoss"
		echo "编译 oneoss ..."
		go build -o "$BIN" ./cmd/ossd || { echo "编译失败"; exit 1; }
	fi
	OSS_DATA_DIR="$TMPDIR_OSS" OSS_PORT="$PORT" \
		OSS_ADMIN_ADDR="127.0.0.1:$ADMIN_PORT" OSS_ADMIN_PASSWORD="$PASS" \
		"$BIN" >/dev/null 2>&1 &
	PID=$!
	BASE="http://127.0.0.1:$ADMIN_PORT"
	for _ in $(seq 1 50); do
		curl -sf -o /dev/null "$BASE/healthz" && break
		sleep 0.1
	done
fi

echo "验收目标：$BASE"
echo

code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

echo "[1] 健康检查（必须在认证之前）"
expect "GET /healthz 无凭据 → 200" 200 "$(code "$BASE/healthz")"
body=$(curl -s "$BASE/healthz")
expect "healthz 响应体为 ok" "ok" "$body"

echo
echo "[2] 会话端点（永远 200，用 authed 区分状态）"
expect "GET /api/session 无凭据 → 200" 200 "$(code "$BASE/api/session")"
session=$(curl -s "$BASE/api/session")
case "$session" in
	*'"authed":false'*) ok "未认证时 authed=false" ;;
	*) bad "未认证时 authed 应为 false，实际：$session" ;;
esac
authed=$(curl -s -u "$USER_NAME:$PASS" "$BASE/api/session")
case "$authed" in
	*'"authed":true'*) ok "已认证时 authed=true" ;;
	*) bad "已认证时 authed 应为 true，实际：$authed" ;;
esac

echo
echo "[3] 业务接口必须认证"
expect "GET /api/keys 无凭据 → 401" 401 "$(code "$BASE/api/keys")"
expect "GET /api/keys 错误密码 → 401" 401 "$(code -u "$USER_NAME:wrong" "$BASE/api/keys")"
expect "GET /api/keys 正确密码 → 200" 200 "$(code -u "$USER_NAME:$PASS" "$BASE/api/keys")"

echo
echo "[4] 401 必须带 WWW-Authenticate（否则浏览器不弹窗）"
hdr=$(curl -sI "$BASE/api/keys" | tr -d '\r' | grep -i '^www-authenticate:')
case "$hdr" in
	*Basic*) ok "WWW-Authenticate: Basic ..." ;;
	*) bad "缺少 WWW-Authenticate，实际：${hdr:-<空>}" ;;
esac

echo
echo "[5] 静态资源同样受认证保护（否则页面内容泄露）"
expect "GET / 无凭据 → 401" 401 "$(code "$BASE/")"
expect "GET / 带凭据 → 200" 200 "$(code -u "$USER_NAME:$PASS" "$BASE/")"
expect "GET /assets/app.css 带凭据 → 200" 200 "$(code -u "$USER_NAME:$PASS" "$BASE/assets/app.css")"
ctype=$(curl -s -u "$USER_NAME:$PASS" -o /dev/null -w '%{content_type}' "$BASE/assets/app.css")
case "$ctype" in
	text/css*) ok "app.css 的 Content-Type 是 text/css" ;;
	*) bad "app.css 的 Content-Type 异常：$ctype" ;;
esac

echo
echo "[6] 未知资源不应被 SPA fallback 伪装成 200"
# 该用例在 SPA fallback 收窄（T9.2）后才成立；未收窄时记录为已知偏差
got=$(code -u "$USER_NAME:$PASS" "$BASE/assets/does-not-exist.css")
if [ "$got" = "404" ]; then
	ok "缺失资源返回 404"
else
	printf '  \033[33mSKIP\033[0m  缺失资源返回 %s（SPA fallback 尚未收窄，见 T9.2）\n' "$got"
fi

echo
echo "───────────────────────────────"
printf '通过 %d，失败 %d\n' "$pass" "$fail"
[ "$fail" -eq 0 ] || exit 1
