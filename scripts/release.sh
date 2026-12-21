#!/usr/bin/env bash
# 发布一条龙：改 HA manifest 版本 → commit → 打 tag。
# push 由用户手动执行（本地 git 走代理配置，且推送前想再确认一次）。
#
# 用法：scripts/release.sh 0.1.0
# 推送 tag 后 .github/workflows/release.yml 自动构建二进制 + wheel 并发布。
set -euo pipefail
cd "$(dirname "$0")/.."

ver="${1:-}"
if ! [[ "$ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "用法: $0 X.Y.Z（例如 0.1.0，不带 v 前缀）" >&2
    exit 1
fi
tag="v$ver"

if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
    echo "❌ tag $tag 已存在；版本号必须递增（且 HACS 的更新判定依赖它）" >&2
    exit 1
fi
if ! git diff --quiet || ! git diff --cached --quiet; then
    echo "❌ 工作区不干净：发布提交应当只包含 manifest 的版本改动，先提交或 stash 其余内容" >&2
    exit 1
fi
if ! git rev-parse -q --verify HEAD >/dev/null; then
    echo "❌ 仓库还没有提交" >&2
    exit 1
fi

manifest="custom_components/xiaoai_mb/manifest.json"
python3 - "$manifest" "$ver" <<'EOF'
import json
import sys

path, ver = sys.argv[1], sys.argv[2]
with open(path, encoding="utf-8") as f:
    data = json.load(f)
old = data.get("version")
data["version"] = ver
with open(path, "w", encoding="utf-8") as f:
    json.dump(data, f, indent=2, ensure_ascii=False)
    f.write("\n")
print(f"manifest 版本：{old} → {ver}")
EOF

git add "$manifest"
git commit -m "chore(release): $tag"
git tag -a "$tag" -m "$tag"

echo
echo "✅ 本地发布准备完成：$tag"
echo "   确认后推送（tag 触发 release workflow）："
echo "     git push && git push origin $tag"