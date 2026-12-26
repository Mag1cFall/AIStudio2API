#!/usr/bin/env bash
# target 为一个平台目标生成来自最近 3 个正式版的在线更新差分并上传到该版本的 Release，更新清单片段写到 update-<平台目标>.json
# 用法：build/delta/target.sh <版本标签> <平台目标> <可执行文件> <输出目录>
set -euo pipefail
tag=$1
target=$2
binary=$3
dist=$4
# min_from 是带差分更新器的最早版本
min_from=v0.4.0
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# extract 从标准输入的发行包中取出可执行文件
case "$target" in
  windows-*) package="$target.zip"; extract() { cat > "$1.zip"; unzip -p "$1.zip" '*/aistudio2api.exe'; } ;;
  *-appimage) package="${target%-appimage}.AppImage"; extract() { cat; } ;;
  *) package="$target.tar.gz"; extract() { tar -xzO --wildcards '*/aistudio2api'; } ;;
esac

CGO_ENABLED=0 GOOS='' GOARCH='' go build -mod=readonly -o "$work/delta" ./build/delta

prevs=$(gh release list --limit 8 --exclude-drafts --exclude-pre-releases --json tagName -q '.[].tagName' | grep -vxF "$tag" |
  while read -r prev; do printf '%s\n%s\n' "$min_from" "$prev" | sort -V -C && echo "$prev"; done | head -n 3 || true)
froms=()
for prev in $prevs; do
  # 该版本还没有这个平台目标
  [[ $(gh release view "$prev" --json assets -q "any(.assets[]; .name == \"aistudio2api-$prev-$package\")") == true ]] || continue
  froms+=("$prev")
  (gh release download "$prev" --pattern "aistudio2api-$prev-$package" -O - | extract "$work/$prev" > "$work/$prev") || rm -f "$work/$prev" &
done
wait
olds=()
for prev in ${froms[@]+"${froms[@]}"}; do
  if [[ -f "$work/$prev" ]]; then
    olds+=("$prev=$work/$prev")
  else
    echo "::warning::下载 $prev 的 $package 失败，本次没有来自该版本的差分补丁"
  fi
done

"$work/delta" -tag "$tag" -target "$target" -new "$binary" -dist "$dist" ${olds[@]+"${olds[@]}"}

shopt -s nullglob
patches=("$dist"/*-to-"$tag-$target".bsz)
[[ ${#patches[@]} -eq 0 ]] || gh release upload "$tag" --clobber "${patches[@]}"
