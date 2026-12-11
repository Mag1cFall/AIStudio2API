#!/bin/bash
# release_deltas.sh 为当前发行版本生成各目标的高压缩 .zst 整包、最近 3 个带差分更新器的正式版的跨版本差分补丁与 update-manifest.json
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

# min_delta_from 是带差分更新器的最早版本，更早的版本不读更新清单
min_delta_from="v0.4.0"
# delta_mem_mib 是单个差分进程的内存预算，单位 MiB
delta_mem_mib=3072

# 拉取最近 3 个带差分更新器的正式版（不含预发布与草稿），为可用目标生成跨版本差分补丁；单个旧版失败不阻塞发布
prev_tags=$(gh release list --limit 8 --exclude-drafts --exclude-pre-releases --json tagName -q '.[].tagName' | grep -vxF "$tag" |
  while read -r prev; do printf '%s\n%s\n' "$min_delta_from" "$prev" | sort -V -C && echo "$prev"; done | head -n 3 || true)
jobs_list=()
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
      jobs_list+=("${prev}|${key}")
    fi
    rm -f "$old_archive"
  done
done

# 差分按核数与内存预算并行生成，各自写独立清单，全部结束后按版本与目标的固定顺序并入总清单
mem_mib=$(awk '/MemTotal/ {print int($2 / 1024)}' /proc/meminfo 2>/dev/null || echo "$delta_mem_mib")
parallel=$(nproc)
[ $((mem_mib / delta_mem_mib)) -lt "$parallel" ] && parallel=$((mem_mib / delta_mem_mib))
[ "$parallel" -ge 1 ] || parallel=1
mkdir -p "$work/manifests"
for job in "${jobs_list[@]}"; do
  IFS='|' read -r prev key <<< "$job"
  while [ "$(jobs -rp | wc -l)" -ge "$parallel" ]; do wait -n || true; done
  (
    patch_out="$dist/aistudio2api-${prev}-to-${tag}-${key}.bsz"
    "$delta_bin" -mode diff -tag "$tag" -from "$prev" -target "$key" -old "$work/old/${prev}-${key}" -new "$work/new/${key}" \
      -out "$patch_out" -manifest "$work/manifests/${prev}-${key}.json" || rm -f "$patch_out" "$work/manifests/${prev}-${key}.json"
    rm -f "$work/old/${prev}-${key}"
  ) &
done
wait
for job in "${jobs_list[@]}"; do
  IFS='|' read -r prev key <<< "$job"
  part="$work/manifests/${prev}-${key}.json"
  [ -f "$part" ] || continue
  jq --indent 2 --arg k "$key" --slurpfile p "$part" '.targets[$k].deltas += $p[0].targets[$k].deltas' "$manifest" > "$manifest.tmp"
  mv "$manifest.tmp" "$manifest"
done
