#!/bin/bash
# release_deltas.sh 为当前发行版本生成各目标的高压缩 .zst 整包、最近 5 个正式版的跨版本差分补丁与 update-manifest.json
# 用法：bash build/delta/release_deltas.sh <RELEASE_TAG> <DIST_DIR>
set -euo pipefail

tag="$1"
dist="$2"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

manifest="$dist/update-manifest.json"
delta_bin="$work/delta"
CGO_ENABLED=0 go build -o "$delta_bin" ./build/delta

# 解出当前发行包中各平台可执行文件，生成 .zst 高压缩整包并写入清单
extract_from_archive() {
  local archive="$1" binary="$2" out="$3"
  local tmp="$work/ext-$(basename "$archive")"
  mkdir -p "$tmp"
  case "$archive" in
    *.zip)
      unzip -q -j "$archive" "*/$binary" -d "$tmp" 2>/dev/null || unzip -q -j "$archive" "$binary" -d "$tmp"
      mv "$tmp/$binary" "$out"
      ;;
    *.tar.gz)
      tar -xzf "$archive" -C "$tmp"
      local found
      found=$(find "$tmp" -type f -name "$binary" | head -n 1)
      [ -n "$found" ] && mv "$found" "$out"
      ;;
    *.AppImage)
      cp "$archive" "$out"
      ;;
  esac
  rm -rf "$tmp"
}

targets=(
  "windows-amd64|zip|aistudio2api.exe|exe.zst"
  "linux-amd64|tar.gz|aistudio2api|bin.zst"
  "linux-arm64|tar.gz|aistudio2api|bin.zst"
  "darwin-amd64|tar.gz|aistudio2api|bin.zst"
  "darwin-arm64|tar.gz|aistudio2api|bin.zst"
  "linux-amd64-appimage|AppImage|AppImage|AppImage.zst"
)

mkdir -p "$work/new" "$work/old"
for spec in "${targets[@]}"; do
  IFS='|' read -r key ext binary zst_ext <<< "$spec"
  base_key="${key%-appimage}"
  archive="$dist/aistudio2api-${tag}-${base_key}.${ext}"
  [ -f "$archive" ] || continue
  new_bin="$work/new/${key}"
  extract_from_archive "$archive" "$binary" "$new_bin" || continue
  "$delta_bin" -mode zst -tag "$tag" -target "$key" -new "$new_bin" \
    -out "$dist/aistudio2api-${tag}-${base_key}.${zst_ext}" -manifest "$manifest"
done

# 拉取最近 5 个正式版（不含预发布与草稿），为可用目标生成跨版本差分补丁；单个旧版失败不阻塞发布
prev_tags=$(gh release list --limit 8 --exclude-drafts --exclude-pre-releases --json tagName -q '.[].tagName' | grep -vxF "$tag" | head -n 5 || true)
for prev in $prev_tags; do
  for spec in "${targets[@]}"; do
    IFS='|' read -r key ext binary _ <<< "$spec"
    new_bin="$work/new/${key}"
    [ -f "$new_bin" ] || continue
    base_key="${key%-appimage}"
    old_archive="$work/old/aistudio2api-${prev}-${base_key}.${ext}"
    if ! gh release download "$prev" --pattern "aistudio2api-${prev}-${base_key}.${ext}" -D "$work/old" --clobber >/dev/null; then
      echo "下载旧包失败：${prev} ${key}" >&2
      continue
    fi
    [ -f "$old_archive" ] || continue
    old_bin="$work/old/${prev}-${key}"
    if extract_from_archive "$old_archive" "$binary" "$old_bin" && [ -f "$old_bin" ]; then
      patch_out="$dist/aistudio2api-${prev}-to-${tag}-${key}.bsz"
      "$delta_bin" -mode diff -tag "$tag" -from "$prev" -target "$key" \
        -old "$old_bin" -new "$new_bin" -out "$patch_out" -manifest "$manifest" || rm -f "$patch_out"
    fi
    rm -f "$old_archive" "$old_bin"
  done
done
