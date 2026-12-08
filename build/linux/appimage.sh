#!/usr/bin/env bash
# appimage 单遍部署 Linux 桌面版 AppImage：以 linuxdeploy --deploy-deps-only 一次部署主程序、
# 实际链接的 WebKit 辅助进程与 GTK3/GDK-Pixbuf/GIO 模块（排除 CUPS/TIFF/libgiolibproxy），
# 原地重定位 WebKit 辅助进程路径、按 DT_NEEDED 可达性裁剪共享库并单遍复制随包库 copyright，
# 最后以 zstd-19 1M 块压包并拼接官方 type2-runtime。
# 用法：build/linux/appimage.sh <桌面版可执行文件> <输出 AppImage>
# 可选环境变量：APPIMAGE_TOOLS_DIR 缓存 linuxdeploy 与 type2-runtime，避免重复下载
set -euo pipefail
binary=$(realpath "$1")
output=$(realpath -m "$2")
arch=$(uname -m)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

tools=${APPIMAGE_TOOLS_DIR:-$work/tools}
mkdir -p "$tools"
linuxdeploy="$tools/linuxdeploy-${arch}.AppImage"
runtime="$tools/runtime-${arch}"

dl_pids=()
if [[ ! -x "$linuxdeploy" ]]; then
  (curl -fsSL -o "${linuxdeploy}.tmp.$$" "https://github.com/linuxdeploy/linuxdeploy/releases/download/continuous/linuxdeploy-${arch}.AppImage" \
    && chmod +x "${linuxdeploy}.tmp.$$" && mv "${linuxdeploy}.tmp.$$" "$linuxdeploy") &
  dl_pids+=($!)
fi
if [[ ! -s "$runtime" ]]; then
  (curl -fsSL -o "${runtime}.tmp.$$" "https://github.com/AppImage/type2-runtime/releases/download/continuous/runtime-${arch}" \
    && mv "${runtime}.tmp.$$" "$runtime") &
  dl_pids+=($!)
fi
for p in "${dl_pids[@]}"; do wait "$p"; done

# 仅解压一次 linuxdeploy，同时取出 linuxdeploy 主程序与自带 zstd 的静态 mksquashfs
mkdir -p "$work/ld"
(cd "$work/ld" && "$linuxdeploy" --appimage-extract >/dev/null)
ld_bin="$work/ld/squashfs-root/usr/bin/linuxdeploy"
mksq="$work/ld/squashfs-root/plugins/linuxdeploy-plugin-appimage/appimagetool-prefix/usr/bin/mksquashfs"

appdir="$work/aistudio2api-${arch}.AppDir"
bin_name=$(basename "$binary")
mkdir -p "$appdir/usr/bin" "$appdir/usr/lib" "$appdir/usr/share/glib-2.0/schemas"
cp "$binary" "$appdir/usr/bin/$bin_name"
chmod 0755 "$appdir/usr/bin/$bin_name"
cp build/appicon.png "$appdir/.DirIcon"
ln -sf .DirIcon "$appdir/aistudio2api.png"
cp build/linux/aistudio2api.desktop "$appdir/aistudio2api.desktop"

# AppRun 与 wails3 launcher 对齐：从 $APPDIR/usr/lib 启动以兼容 WebKit bubblewrap 沙箱，并锁定随包模块缓存
cat > "$appdir/AppRun" <<EOF
#!/bin/sh
set -e

APPDIR="\$(CDPATH= cd -- "\$(dirname -- "\$0")" && pwd)"
OWD="\${OWD:-\$PWD}"
export OWD
usr="\$APPDIR/usr"
export PATH="\$usr/bin:\$PATH"
export LD_LIBRARY_PATH="\$usr/lib:\$usr/lib/gtk-3.0/3.0.0/immodules:\$usr/lib/gdk-pixbuf-2.0/2.10.0/loaders:\$usr/lib/x86_64-linux-gnu:\$usr/lib/aarch64-linux-gnu:\$usr/lib64\${LD_LIBRARY_PATH:+:\$LD_LIBRARY_PATH}"
export XDG_DATA_DIRS="\$usr/share:\${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"
export GSETTINGS_SCHEMA_DIR="\$usr/share/glib-2.0/schemas"
for bundle in "\$usr"/lib*/webkit*gtk-*/injected-bundle/*.so "\$usr"/lib*/*/webkit*gtk-*/injected-bundle/*.so; do
	if [ -e "\$bundle" ]; then
		export WEBKIT_INJECTED_BUNDLE_PATH="\${bundle%/*}/"
		break
	fi
done
export GIO_MODULE_DIR="\$usr/lib/gio/modules" GTK_IM_MODULE_FILE="\$usr/lib/gtk-3.0/3.0.0/immodules.cache" GDK_PIXBUF_MODULE_FILE="\$usr/lib/gdk-pixbuf-2.0/2.10.0/loaders.cache"
cd "\$usr/lib"
exec "\$usr/bin/${bin_name}" "\$@"
EOF
chmod 0755 "$appdir/AppRun"

# 直接编译 GSettings schemas 到目标目录，不拷贝未编译 XML
schemas_src=$(pkg-config --variable=schemasdir gio-2.0 2>/dev/null || echo /usr/share/glib-2.0/schemas)
glib-compile-schemas --targetdir="$appdir/usr/share/glib-2.0/schemas" "$schemas_src"

# 只拷贝主程序实际链接的 WebKit 辅助进程与 injected-bundle
needed_webkit=$(readelf -d "$binary" | sed -nE 's/.*\[lib(webkit[^.]*gtk-[0-9]+\.[0-9]+)\.so.*/\1/p' | head -1)
[[ -n "$needed_webkit" ]] || { echo "无法从 $binary 识别链接的 WebKitGTK 版本" >&2; exit 1; }
webkit_host_dir=""
for root in /usr/lib /usr/lib64 /usr/libexec; do
  [[ -d "$root" ]] || continue
  hit=$(find "$root" -maxdepth 4 -type f -path "*/${needed_webkit}/WebKitWebProcess" 2>/dev/null | head -1 || true)
  if [[ -n "$hit" ]]; then
    webkit_host_dir=$(dirname "$hit")
    break
  fi
done
[[ -n "$webkit_host_dir" ]] || { echo "找不到 ${needed_webkit} 的 WebKitWebProcess" >&2; exit 1; }
mkdir -p "$appdir/usr/lib/$needed_webkit/injected-bundle"
for helper in WebKitWebProcess WebKitNetworkProcess WebKitGPUProcess; do
  [[ -f "$webkit_host_dir/$helper" ]] && cp -a "$webkit_host_dir/$helper" "$appdir/usr/lib/$needed_webkit/"
done
bundle_so=$(find "$webkit_host_dir" -maxdepth 2 -name 'libwebkit*injectedbundle.so' | head -1 || true)
[[ -n "$bundle_so" ]] || { echo "找不到 $webkit_host_dir 下的 WebKit injected bundle" >&2; exit 1; }
cp -a "$bundle_so" "$appdir/usr/lib/$needed_webkit/injected-bundle/"

# GTK3 模块（immodules 与 printbackends，排除 CUPS）
gtk_libdir=$(pkg-config --variable=libdir gtk+-3.0)
gtk_binver=$(pkg-config --variable=gtk_binary_version gtk+-3.0)
gtk_src="$gtk_libdir/gtk-3.0/$gtk_binver"
gtk_dst="$appdir/usr/lib/gtk-3.0/$gtk_binver"
mkdir -p "$gtk_dst"
cp -a "$gtk_src"/. "$gtk_dst/"
rm -f "$gtk_dst/printbackends/libprintbackend-cups.so"
gtk_im_query=$(command -v gtk-query-immodules-3.0 || find /usr/lib /usr/lib64 -maxdepth 3 -name gtk-query-immodules-3.0 -type f -executable 2>/dev/null | head -1 || true)
if [[ -x "$gtk_im_query" ]]; then
  "$gtk_im_query" | sed "s|$gtk_src/immodules/||g" > "$gtk_dst/immodules.cache"
fi

# GDK-Pixbuf loaders（排除 TIFF）
gdk_bindir=$(pkg-config --variable=gdk_pixbuf_binarydir gdk-pixbuf-2.0)
gdk_moddir=$(pkg-config --variable=gdk_pixbuf_moduledir gdk-pixbuf-2.0)
gdk_dst="$appdir/usr/lib/gdk-pixbuf-2.0/2.10.0"
mkdir -p "$gdk_dst"
cp -a "$gdk_bindir"/. "$gdk_dst/"
rm -f "$gdk_dst/loaders/libpixbufloader-tiff.so"
gdk_query=$(command -v gdk-pixbuf-query-loaders || find /usr/lib /usr/lib64 -maxdepth 3 -name gdk-pixbuf-query-loaders -type f -executable 2>/dev/null | head -1 || true)
if [[ -x "$gdk_query" ]]; then
  "$gdk_query" | sed "s|$gdk_moddir/||g" > "$gdk_dst/loaders.cache"
fi

# GIO modules（保留 TLS/dconf/GNOME 代理，排除拉入 OpenSSL/cURL 的 libgiolibproxy）
mkdir -p "$appdir/usr/lib/gio/modules"
cp -a "$(pkg-config --variable=giomoduledir gio-2.0)"/. "$appdir/usr/lib/gio/modules/"
rm -f "$appdir/usr/lib/gio/modules/libgiolibproxy.so"
gio_query=$(command -v gio-querymodules || echo "$(pkg-config --variable=libdir gio-2.0)/glib-2.0/gio-querymodules")
if [[ -x "$gio_query" ]]; then
  "$gio_query" "$appdir/usr/lib/gio/modules"
elif [[ -f "$appdir/usr/lib/gio/modules/giomodule.cache" ]]; then
  sed -i '/^libgiolibproxy\.so:/d' "$appdir/usr/lib/gio/modules/giomodule.cache"
fi

# 单遍 linuxdeploy：关闭逐库串行 dpkg -S（下文 Python 一次扫 dpkg 索引复制 copyright）与旧 strip
DISABLE_COPYRIGHT_FILES_DEPLOYMENT=1 NO_STRIP=1 "$ld_bin" --appdir "$appdir" \
  -e "$appdir/usr/bin/$bin_name" \
  --deploy-deps-only "$appdir/usr/lib/gio/modules" \
  --deploy-deps-only "$appdir/usr/lib/gtk-3.0" \
  --deploy-deps-only "$appdir/usr/lib/gdk-pixbuf-2.0" \
  --deploy-deps-only "$appdir/usr/lib/$needed_webkit"

# 原地重定位 WebKit 辅助进程路径、同步 loaders.cache、按 DT_NEEDED 可达性裁剪共享库并单遍复制随包库 copyright
python3 - "$appdir" "$webkit_host_dir" "$needed_webkit" <<'PY'
import glob
import os
import shutil
import subprocess
import sys
from collections import deque

appdir = os.path.realpath(sys.argv[1])
webkit_host_dir = sys.argv[2]
needed_webkit = sys.argv[3]
usr_lib = os.path.join(appdir, "usr", "lib")

# 1. 原地重定位随包 WebKit 库中的辅助进程路径（与 wails3 RelocateWebKitHelpers 相同）
abs_bytes = (webkit_host_dir + "\x00").encode("utf-8")
rel_bytes = f"././{needed_webkit}/".encode("utf-8")
if len(rel_bytes) >= len(abs_bytes):
    raise SystemExit(f"WebKit helper directory {webkit_host_dir!r} is too short to relocate in place")
rel_padded = rel_bytes + b"\x00" * (len(abs_bytes) - len(rel_bytes))
relocated = False
for lib in sorted(glob.glob(os.path.join(usr_lib, "libwebkit*gtk-*.so*"))):
    if os.path.islink(lib) or not os.path.isfile(lib):
        continue
    data = open(lib, "rb").read()
    if abs_bytes in data:
        patched = data.replace(abs_bytes, rel_padded)
        mode = os.stat(lib).st_mode & 0o777
        with open(lib, "wb") as f:
            f.write(patched)
        os.chmod(lib, mode)
        relocated = True
if not relocated:
    raise SystemExit(f"no WebKit library in {usr_lib} references {webkit_host_dir!r}")

# 2. 从 loaders.cache 移除已删除的加载器条目
loaders_dir = os.path.join(usr_lib, "gdk-pixbuf-2.0", "2.10.0", "loaders")
loaders_cache = os.path.join(usr_lib, "gdk-pixbuf-2.0", "2.10.0", "loaders.cache")
if os.path.isdir(loaders_dir) and os.path.isfile(loaders_cache):
    present = set(os.listdir(loaders_dir))
    blocks = open(loaders_cache, encoding="utf-8").read().split("\n\n")
    kept_blocks = []
    for block in blocks:
        active = [ln for ln in block.splitlines() if ln.strip() and not ln.startswith("#")]
        if not active or active[0].strip().strip('"') in present:
            kept_blocks.append(block)
    with open(loaders_cache, "w", encoding="utf-8", newline="\n") as f:
        f.write("\n\n".join(kept_blocks).rstrip() + "\n")

def is_elf(path):
    try:
        with open(path, "rb") as f:
            return f.read(4) == b"\x7fELF"
    except OSError:
        return False

def get_needed(path):
    try:
        out = subprocess.check_output(["readelf", "-d", path], stderr=subprocess.DEVNULL, text=True)
    except Exception:
        return []
    res = []
    for line in out.splitlines():
        if "(NEEDED)" in line:
            i = line.find("[")
            j = line.find("]")
            if i != -1 and j != -1:
                res.append(line[i + 1 : j])
    return res

# 3. 从 usr/ 下除顶层 usr/lib 外的全部 ELF 做 BFS 可达性裁剪
seeds = []
for dp, _, fns in os.walk(os.path.join(appdir, "usr")):
    if os.path.realpath(dp) == usr_lib:
        continue
    for fn in fns:
        full = os.path.join(dp, fn)
        if not os.path.islink(full) and os.path.isfile(full) and is_elf(full):
            seeds.append(full)

kept_names = set()
visited_real = set()
q = deque()

def enqueue_lib(name):
    cand = os.path.join(usr_lib, name)
    if not (os.path.lexists(cand) and os.path.exists(cand)) or os.path.isdir(cand):
        return
    kept_names.add(name)
    real = os.path.realpath(cand)
    if os.path.dirname(real) == usr_lib:
        kept_names.add(os.path.basename(real))
    if real not in visited_real:
        visited_real.add(real)
        q.append(real)

for seed in seeds:
    for dep in get_needed(seed):
        enqueue_lib(dep)

while q:
    cur = q.popleft()
    for dep in get_needed(cur):
        enqueue_lib(dep)

for fn in sorted(os.listdir(usr_lib)):
    full = os.path.join(usr_lib, fn)
    if os.path.isdir(full) or os.path.islink(full):
        continue
    if fn not in kept_names:
        os.remove(full)

for fn in sorted(os.listdir(usr_lib)):
    full = os.path.join(usr_lib, fn)
    if os.path.islink(full) and not os.path.exists(full):
        os.remove(full)

# 4. 一次扫描 dpkg 包索引，仅复制仍随包共享库的 copyright 文件（替代 linuxdeploy 逐库调用 dpkg -S）
dpkg_lists = glob.glob("/var/lib/dpkg/info/*.list")
if dpkg_lists and kept_names:
    lib_to_pkg = {}
    for lp in dpkg_lists:
        pkg = os.path.basename(lp)[:-5].split(":")[0]
        try:
            with open(lp, "r", errors="ignore") as f:
                for ln in f:
                    if ln.startswith(("/usr/lib/", "/lib/")):
                        name = os.path.basename(ln.rstrip("\n"))
                        if name in kept_names:
                            lib_to_pkg[name] = pkg
        except OSError:
            pass
    doc_dir = os.path.join(appdir, "usr", "share", "doc")
    for pkg in sorted(set(lib_to_pkg.values())):
        src_copy = os.path.join("/usr/share/doc", pkg, "copyright")
        if os.path.isfile(src_copy):
            dst_dir = os.path.join(doc_dir, pkg)
            os.makedirs(dst_dir, exist_ok=True)
            shutil.copy2(src_copy, os.path.join(dst_dir, "copyright"))
PY

"$mksq" "$appdir" "$work/app.sqfs" -root-owned -noappend -no-progress -no-exports -no-xattrs -comp zstd -Xcompression-level 19 -b 1M

mkdir -p "$(dirname "$output")"
cat "$runtime" "$work/app.sqfs" > "$output"
chmod +x "$output"
