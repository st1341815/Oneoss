#!/usr/bin/env bash
# 把 oneoss 发布到 GitHub：创建仓库（可选）→ 推送 → 建 Release → 传附件。
#
# 用法：
#   GH_TOKEN=ghp_xxx ./scripts/publish.sh        # 全自动（需要 repo 权限）
#   ./scripts/publish.sh                          # 只推送，Release 手动建
#
# 没有 token 时，请先在 GitHub 网页创建空仓库（不要初始化 README），
# 再执行本脚本的推送部分。

set -euo pipefail

cd "$(dirname "$0")/.."

OWNER="${OWNER:-st1341815}"
REPO="${REPO:-oneoss}"
VERSION="${VERSION:-$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' internal/version/version.go | head -1)}"
TAG="v${VERSION}"
DIST="dist"

# 这台机器的 ssh 读不到 $HOME/.ssh/config，必须显式指定
export GIT_SSH_COMMAND="ssh -F ${HOME}/.ssh/config"

log() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31m错误:\033[0m %s\n' "$*" >&2; exit 1; }

[ -n "$VERSION" ] || die "无法读取版本号"
[ -f CHANGELOG.md ] || die "缺少 CHANGELOG.md"

# ---------------------------------------------------------------- 1. 仓库
if [ -n "${GH_TOKEN:-}" ]; then
	log "检查仓库 ${OWNER}/${REPO}"
	code=$(curl -s -o /dev/null -w '%{http_code}' \
		-H "Authorization: Bearer ${GH_TOKEN}" \
		"https://api.github.com/repos/${OWNER}/${REPO}")

	if [ "$code" = "404" ]; then
		log "仓库不存在，创建中"
		resp=$(curl -s -X POST \
			-H "Authorization: Bearer ${GH_TOKEN}" \
			-H "Accept: application/vnd.github+json" \
			"https://api.github.com/user/repos" \
			-d "{\"name\":\"${REPO}\",\"description\":\"单人自用的轻量 S3 兼容对象存储，对象即真实文件\",\"private\":false,\"has_issues\":true,\"has_wiki\":false}")
		echo "$resp" | grep -q '"full_name"' || die "创建仓库失败: $resp"
		log "仓库已创建"
	elif [ "$code" != "200" ]; then
		die "查询仓库失败（HTTP ${code}）"
	fi
else
	log "未提供 GH_TOKEN，跳过仓库创建检查"
fi

# ---------------------------------------------------------------- 2. 推送
log "推送 main 与 ${TAG}"
git push -u "git@github.com:${OWNER}/${REPO}.git" main
git push "git@github.com:${OWNER}/${REPO}.git" "$TAG"

# ---------------------------------------------------------------- 3. Release
if [ -z "${GH_TOKEN:-}" ]; then
	cat <<EOF

$(log "推送完成。剩下两步需要在 GitHub 网页操作：")

  1. 创建 Release: https://github.com/${OWNER}/${REPO}/releases/new?tag=${TAG}
     标题填 ${TAG}，正文粘贴 ${DIST}/RELEASE_NOTES.md
  2. 上传附件：${DIST}/*.tar.gz 与 ${DIST}/SHA256SUMS

EOF
	exit 0
fi

log "创建 Release ${TAG}"
# 从 CHANGELOG 里截取当前版本段落作为 Release 正文
notes=$(VERSION="$VERSION" python3 - <<'PYEOF'
import os, re
ver = os.environ["VERSION"]
text = open("CHANGELOG.md", encoding="utf-8").read()
m = re.search(r"^## v" + re.escape(ver) + r".*?(?=^## v|\Z)", text, re.S | re.M)
print(m.group(0).strip() if m else f"oneoss v{ver}")
PYEOF
)
body=$(NOTES="$notes" python3 -c 'import json,os,sys; print(json.dumps({"tag_name":sys.argv[1],"name":sys.argv[1],"body":os.environ["NOTES"],"draft":False,"prerelease":False}))' "$TAG")

release=$(curl -s -X POST \
	-H "Authorization: Bearer ${GH_TOKEN}" \
	-H "Accept: application/vnd.github+json" \
	"https://api.github.com/repos/${OWNER}/${REPO}/releases" \
	-d "$body")

upload_url=$(echo "$release" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("upload_url",""))')
[ -n "$upload_url" ] || die "创建 Release 失败: $release"

# upload_url 形如 https://uploads.github.com/repos/o/r/releases/1/assets{?name,label}
upload_base="${upload_url%%\{*}"

for f in "$DIST"/*.tar.gz "$DIST"/SHA256SUMS; do
	[ -f "$f" ] || continue
	name=$(basename "$f")
	log "上传 ${name}"
	curl -s -X POST \
		-H "Authorization: Bearer ${GH_TOKEN}" \
		-H "Content-Type: application/octet-stream" \
		--data-binary "@${f}" \
		"${upload_base}?name=${name}" >/dev/null
done

log "完成: https://github.com/${OWNER}/${REPO}/releases/tag/${TAG}"
