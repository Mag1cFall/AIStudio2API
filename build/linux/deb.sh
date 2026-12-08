#!/usr/bin/env bash
# deb 以 dpkg-deb 打包 Linux 桌面版 .deb，不依赖 wails3/nfpm
# 用法：build/linux/deb.sh <桌面版可执行文件> <版本号(不含 v)> <架构> <输出 .deb>
set -euo pipefail
binary=$(realpath "$1")
raw_ver=$2
arch=$3
output=$(realpath -m "$4")

# Debian 版本号约定：预发布后缀 - 改为 ~ 以便正式版排序高于预发布版
deb_ver="${raw_ver/-/\~}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

root="$work/pkg"
install -Dm755 "$binary" "$root/usr/bin/aistudio2api"
install -Dm644 build/appicon.png "$root/usr/share/icons/hicolor/1024x1024/apps/aistudio2api.png"
install -Dm644 build/linux/aistudio2api.desktop "$root/usr/share/applications/aistudio2api.desktop"

installed_size=$(du -sk "$root/usr" | awk '{print $1}')
mkdir -p "$root/DEBIAN"
cat > "$root/DEBIAN/control" <<EOF
Package: aistudio2api
Version: ${deb_ver}
Architecture: ${arch}
Section: net
Priority: optional
Maintainer: Mag1cFall <noreply@github.com>
Homepage: https://github.com/Mag1cFall/AIStudio2API
Installed-Size: ${installed_size}
Depends: libgtk-3-0, libwebkit2gtk-4.1-0, libasound2t64 | libasound2, libnss3, libdbus-glib-1-2, libxtst6, libxrandr2, libgbm1, libxkbcommon0, libpango-1.0-0, libcairo2, libxcomposite1, libxdamage1, libxfixes3, xvfb, pkexec | policykit-1
Description: Google AI Studio to OpenAI, Anthropic and Gemini compatible API
EOF

mkdir -p "$(dirname "$output")"
dpkg-deb -Zgzip --build --root-owner-group "$root" "$output" >/dev/null
