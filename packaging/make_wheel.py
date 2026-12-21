#!/usr/bin/env python3
"""手工拼装含 Go 二进制的平台 wheel（纯标准库，无构建依赖）。

wheel 本质是 zip，结构：

    xiaoai_media_box-<ver>.dist-info/{METADATA,WHEEL,RECORD}
    xiaoai_media_box-<ver>.data/scripts/<entry>[.exe]

二进制放进 `.data/scripts/`，pip/pipx 安装时把它放进 PATH——uv/ruff 用
PyPI 分发二进制就是这套结构。

版本号不在 packaging/pyproject.toml 里：git tag 是唯一事实源，
发布时 CI 用 --version 注入（docs/RELEASE.md）。

用法：

    python3 packaging/make_wheel.py \
        --binary /tmp/xmb-linux-amd64 \
        --version 0.1.0 \
        --plat manylinux_2_17_x86_64.manylinux2014_x86_64 \
        --outdir dist
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import os
import tomllib
import zipfile

DIST = "xiaoai-media-box"  # PyPI 分发名（与 packaging/pyproject.toml 一致）
IMPORT = "xiaoai_media_box"  # dist-info / data 目录前缀（PEP 427 规范化名）
ENTRY = "xiaoai-mb"  # 入口 / 二进制名（Windows 自动加 .exe）


def record_hash(data: bytes) -> str:
    """RECORD 里的哈希：sha256= + urlsafe base64（去填充）。"""
    return "sha256=" + base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--binary", required=True, help="已编译好的二进制路径")
    ap.add_argument("--version", required=True, help="版本号（来自 git tag，去掉 v 前缀）")
    ap.add_argument(
        "--plat",
        required=True,
        help="wheel 平台 tag 的平台部分，如 manylinux_2_17_x86_64.manylinux2014_x86_64"
        " / macosx_11_0_arm64 / win_amd64",
    )
    ap.add_argument("--outdir", default="dist")
    args = ap.parse_args()

    here = os.path.dirname(os.path.abspath(__file__))
    with open(os.path.join(here, "pyproject.toml"), "rb") as f:
        proj = tomllib.load(f)["project"]
    if proj["name"] != DIST:
        raise SystemExit(f"pyproject.toml name={proj['name']!r} 与脚本 DIST={DIST!r} 不一致")

    is_win = args.plat.startswith("win")
    entry = ENTRY + (".exe" if is_win else "")
    tag = f"py3-none-{args.plat}"
    ver = args.version
    dist_info = f"{IMPORT}-{ver}.dist-info"
    data_dir = f"{IMPORT}-{ver}.data"

    with open(args.binary, "rb") as f:
        bin_bytes = f.read()
    with open(os.path.join(here, "..", "README.md"), "rb") as f:
        description = f.read().decode("utf-8")

    # ---- METADATA（长描述 = 仓库 README，PyPI 页面渲染 markdown） ----
    meta = [
        "Metadata-Version: 2.1",
        f"Name: {DIST}",
        f"Version: {ver}",
        f"Summary: {proj['description']}",
        # 必须声明：缺省时 twine/PyPI 按 text/x-rst 校验长描述，
        # README 里的反引号会被当成 RST 内联字面量直接报错（2026-12-21 实跑踩中）。
        "Description-Content-Type: text/markdown",
    ]
    authors = ", ".join(a["name"] for a in proj.get("authors", []))
    emails = ", ".join(a.get("email", "") for a in proj.get("authors", []))
    if authors:
        meta.append(f"Author: {authors}")
    if emails:
        meta.append(f"Author-email: {emails}")
    for label, url in proj.get("urls", {}).items():
        meta.append(f"Project-URL: {label}, {url}")
    if proj.get("requires-python"):
        meta.append(f"Requires-Python: {proj['requires-python']}")
    for c in proj.get("classifiers", []):
        meta.append(f"Classifier: {c}")
    meta.append("")
    metadata = ("\n".join(meta) + "\n" + description).encode("utf-8")

    # ---- WHEEL ----
    # Root-Is-Purelib: false —— 平台专属 wheel（内含原生二进制）。
    wheel = (
        "Wheel-Version: 1.0\n"
        "Generator: xiaoai-mb packaging\n"
        "Root-Is-Purelib: false\n"
        f"Tag: {tag}\n"
    ).encode("utf-8")

    # ---- 文件集合与 RECORD ----
    script_path = f"{data_dir}/scripts/{entry}"
    files = {
        f"{dist_info}/METADATA": metadata,
        f"{dist_info}/WHEEL": wheel,
        script_path: bin_bytes,
    }
    records = [f"{p},{record_hash(b)},{len(b)}" for p, b in files.items()]
    records.append(f"{dist_info}/RECORD,,")  # RECORD 自身不记哈希
    files[f"{dist_info}/RECORD"] = ("\n".join(records) + "\n").encode("utf-8")

    os.makedirs(args.outdir, exist_ok=True)
    out = os.path.join(args.outdir, f"{IMPORT}-{ver}-{tag}.whl")
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
        for p, b in files.items():
            info = zipfile.ZipInfo(p)
            info.compress_type = zipfile.ZIP_DEFLATED
            # unix 侧入口要可执行位（zip external_attr 高 16 位是 mode）
            mode = 0o100755 if p == script_path and not is_win else 0o100644
            info.external_attr = mode << 16
            z.writestr(info, b)
    print(out)


if __name__ == "__main__":
    main()