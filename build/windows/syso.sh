#!/usr/bin/env bash
# syso 以 llvm-mingw 自带的 windres 生成 Windows 桌面版 COFF 资源文件，替代安装编译 wails3 CLI
# 用法：build/windows/syso.sh <版本号(如 0.3.18 或 0.0.0)> <输出 .syso 路径>
set -euo pipefail
ver=$1
output=$2
core="${ver%%-*}"
IFS='.' read -r v1 v2 v3 v4 _ <<< "${core}.0.0.0"
v1=${v1:-0}; v2=${v2:-0}; v3=${v3:-0}; v4=${v4:-0}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat > "$work/aistudio2api.rc" <<EOF
#include <winver.h>
LANGUAGE 0, 0
3 ICON "build/windows/icon.ico"
1 24 "build/windows/wails.exe.manifest"
1 VERSIONINFO
FILEVERSION ${v1},${v2},${v3},${v4}
PRODUCTVERSION ${v1},${v2},${v3},${v4}
FILEFLAGSMASK 0x3fL
FILEFLAGS 0x0L
FILEOS VOS_NT_WINDOWS32
FILETYPE VFT_APP
FILESUBTYPE 0x0L
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "000004b0"
    BEGIN
      VALUE "CompanyName", "Mag1cFall\0"
      VALUE "FileDescription", "AIStudio2API\0"
      VALUE "FileVersion", "${ver}\0"
      VALUE "LegalCopyright", "Mag1cFall\0"
      VALUE "OriginalFilename", "aistudio2api.exe\0"
      VALUE "ProductName", "AIStudio2API\0"
      VALUE "ProductVersion", "${ver}\0"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x0000, 1200
  END
END
EOF

x86_64-w64-mingw32-windres -O coff -F pe-x86-64 "$work/aistudio2api.rc" -o "$output"
