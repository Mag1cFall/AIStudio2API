//go:build windows

package camoufoxnative

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	coinitApartmentThreaded = 0x2
	rpcEChangedMode         = 0x80010106
	clsctxInprocServer      = 0x1
	stgmRead                = 0x0
	slgpRawPath             = 0x4
	maxJumpListScanBytes    = 4 << 20
)

var (
	modOle32             = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance = modOle32.NewProc("CoCreateInstance")

	// CLSID_ShellLink {00021401-0000-0000-C000-000000000046}
	clsidShellLink = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	// IID_IShellLinkW {000214F9-0000-0000-C000-000000000046}
	iidIShellLinkW = windows.GUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	// IID_IPersistFile {0000010B-0000-0000-C000-000000000046}
	iidIPersistFile = windows.GUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

type comObject struct {
	vtbl *[32]uintptr
}

// RemoveStaleHostArtifacts 清理 Windows 宿主机上精确指向本产品 Camoufox 文件的遗留开始菜单快捷方式、跳转列表与通知中心注册项
func RemoveStaleHostArtifacts() (HostCleanupResult, error) {
	return removeStaleHostArtifactsAt(
		startMenuProgramsDirs(),
		customDestinationsDir(),
		registry.CURRENT_USER,
		`Software\Classes`,
	)
}

// removeStaleHostArtifactsAt 按给定目录与注册表根清理精确命中本产品 Camoufox 目标集合的宿主机遗留产物，解析不到任何产品 Camoufox 时直接返回，供生产启动与离线测试共用
func removeStaleHostArtifactsAt(
	shortcutDirs []string,
	jumpListDir string,
	regRoot registry.Key,
	classesSubkey string,
) (HostCleanupResult, error) {
	targets := productCamoufoxTargets()
	if targets.empty() {
		return HostCleanupResult{}, nil
	}

	var result HostCleanupResult
	var errs []error

	shortcuts, err := removeStartMenuShortcuts(shortcutDirs, targets)
	result.Shortcuts = shortcuts
	if err != nil {
		errs = append(errs, err)
	}

	jumpLists, err := removeJumpLists(jumpListDir, targets)
	result.JumpLists = jumpLists
	if err != nil {
		errs = append(errs, err)
	}

	if classesSubkey != "" {
		toastAppIDs, err := removeToastRegistrations(regRoot, classesSubkey, targets)
		result.ToastAppIDs = toastAppIDs
		if err != nil {
			errs = append(errs, err)
		}
	}

	return result, errors.Join(errs...)
}

// productCamoufoxTargets 收录当前通过 validateCamoufoxExecutable 的 CAMOUFOX_PATH 与产品下载目录（runtime\camoufox）中已安装的各版本 Camoufox
func productCamoufoxTargets() hostCleanupTargets {
	targets := newHostCleanupTargets()
	if configured := strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")); configured != "" {
		if path, err := validateCamoufoxExecutable(configured); err == nil {
			targets.addCamoufoxDir(filepath.Dir(path))
		}
	}
	var downloadDirs []string
	if abs, err := filepath.Abs(filepath.Join("runtime", "camoufox")); err == nil {
		downloadDirs = append(downloadDirs, abs)
	}
	if executable, err := os.Executable(); err == nil {
		if abs, absErr := filepath.Abs(filepath.Join(filepath.Dir(executable), "runtime", "camoufox")); absErr == nil {
			downloadDirs = append(downloadDirs, abs)
		}
	}
	for _, dir := range downloadDirs {
		collectProductDownloadTargets(&targets, dir)
	}
	return targets
}

// collectProductDownloadTargets 检查产品下载目录及其一级子目录中已安装的各版本 Camoufox 并加入精确目标集合
func collectProductDownloadTargets(targets *hostCleanupTargets, dir string) {
	if hasCamoufoxInstallation(dir) {
		targets.addCamoufoxDir(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		sub := filepath.Join(dir, entry.Name())
		if hasCamoufoxInstallation(sub) {
			targets.addCamoufoxDir(sub)
		}
	}
}

// hasCamoufoxInstallation 判断 dir 是否包含实际已安装的 Camoufox（存在 camoufox.exe 文件且 application.ini 声明版本）
func hasCamoufoxInstallation(dir string) bool {
	exe := filepath.Join(dir, "camoufox.exe")
	info, err := os.Stat(exe)
	if err != nil || info.IsDir() {
		return false
	}
	version, err := camoufoxVersion(exe)
	return err == nil && version != ""
}

func startMenuProgramsDirs() []string {
	var dirs []string
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		dirs = append(dirs, filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs"))
	}
	if programData := strings.TrimSpace(os.Getenv("ProgramData")); programData != "" {
		dirs = append(dirs, filepath.Join(programData, "Microsoft", "Windows", "Start Menu", "Programs"))
	}
	return dirs
}

func customDestinationsDir() string {
	appData := strings.TrimSpace(os.Getenv("APPDATA"))
	if appData == "" {
		return ""
	}
	return filepath.Join(appData, "Microsoft", "Windows", "Recent", "CustomDestinations")
}

// removeStartMenuShortcuts 通过 IShellLinkW 解析开始菜单快捷方式目标路径，仅删除目标为 targets.executables 中 private_browsing.exe 的 .lnk 文件
// 约束：浏览器自动创建的开始菜单快捷方式只指向 private_browsing.exe，指向 camoufox.exe 的是用户自建，保留
func removeStartMenuShortcuts(dirs []string, targets hostCleanupTargets) (int, error) {
	if len(dirs) == 0 || targets.empty() {
		return 0, nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	switch uint32(hr) {
	case 0, 1: // S_OK, S_FALSE
		defer procCoUninitialize.Call()
	case rpcEChangedMode:
		// 线程已在其他并发模型下初始化 COM，可继续调用但不得配对反初始化
	default:
		return 0, syscall.Errno(hr)
	}

	removed := 0
	var errs []error
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".lnk") {
				return nil
			}
			target, resolveErr := readShortcutTargetCOM(path)
			if resolveErr != nil || target == "" {
				return nil
			}
			if !strings.EqualFold(filepath.Base(target), "private_browsing.exe") || !targets.hasExecutable(target) {
				return nil
			}
			if rmErr := os.Remove(path); rmErr != nil {
				if !errors.Is(rmErr, fs.ErrNotExist) && !errors.Is(rmErr, fs.ErrPermission) {
					errs = append(errs, rmErr)
				}
				return nil
			}
			removed++
			return nil
		})
		if walkErr != nil {
			errs = append(errs, walkErr)
		}
	}
	return removed, errors.Join(errs...)
}

// readShortcutTargetCOM 在当前 COM 线程上调用 IShellLinkW::GetPath(SLGP_RAWPATH) 解析 .lnk 的目标路径
func readShortcutTargetCOM(lnkPath string) (string, error) {
	pathPtr, err := windows.UTF16PtrFromString(lnkPath)
	if err != nil {
		return "", err
	}
	var shellLink *comObject
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidShellLink)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIShellLinkW)),
		uintptr(unsafe.Pointer(&shellLink)),
	)
	if int32(hr) < 0 || shellLink == nil {
		return "", syscall.Errno(hr)
	}
	defer syscall.SyscallN(shellLink.vtbl[2], uintptr(unsafe.Pointer(shellLink)))

	var persistFile *comObject
	hr, _, _ = syscall.SyscallN(
		shellLink.vtbl[0], // QueryInterface
		uintptr(unsafe.Pointer(shellLink)),
		uintptr(unsafe.Pointer(&iidIPersistFile)),
		uintptr(unsafe.Pointer(&persistFile)),
	)
	if int32(hr) < 0 || persistFile == nil {
		return "", syscall.Errno(hr)
	}
	defer syscall.SyscallN(persistFile.vtbl[2], uintptr(unsafe.Pointer(persistFile)))

	hr, _, _ = syscall.SyscallN(
		persistFile.vtbl[5], // IPersistFile::Load
		uintptr(unsafe.Pointer(persistFile)),
		uintptr(unsafe.Pointer(pathPtr)),
		stgmRead,
	)
	if int32(hr) < 0 {
		return "", syscall.Errno(hr)
	}

	buf := make([]uint16, 4096)
	hr, _, _ = syscall.SyscallN(
		shellLink.vtbl[3], // IShellLinkW::GetPath
		uintptr(unsafe.Pointer(shellLink)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
		slgpRawPath,
	)
	if int32(hr) < 0 {
		return "", syscall.Errno(hr)
	}
	return windows.UTF16ToString(buf), nil
}

// removeJumpLists 删除 CustomDestinations 中内嵌路径精确等于 targets.executables 中任一项的跳转列表文件
func removeJumpLists(dir string, targets hostCleanupTargets) (int, error) {
	if dir == "" || targets.empty() {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".customdestinations-ms") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.Size() <= 0 || info.Size() > maxJumpListScanBytes {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		data, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			continue
		}
		if !jumpListMatchesTargets(data, targets) {
			continue
		}
		if rmErr := os.Remove(fullPath); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			errs = append(errs, rmErr)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// jumpListMatchesTargets 检查 .customDestinations-ms 二进制内嵌入的 UTF-16LE 路径是否精确等于 targets.executables 中的某一项
func jumpListMatchesTargets(data []byte, targets hostCleanupTargets) bool {
	suffixes := [][]uint16{
		utf16.Encode([]rune(`\camoufox.exe`)),
		utf16.Encode([]rune(`\private_browsing.exe`)),
	}
	for align := 0; align <= 1; align++ {
		if len(data)-align < 32 {
			continue
		}
		count := (len(data) - align) / 2
		units := make([]uint16, count)
		for i := range count {
			offset := align + i*2
			units[i] = uint16(data[offset]) | uint16(data[offset+1])<<8
		}
		for i := 0; i < len(units); i++ {
			for _, suffix := range suffixes {
				if i+len(suffix) > len(units) || !equalFoldUTF16(units[i:i+len(suffix)], suffix) {
					continue
				}
				// 向前扫描最近的 Windows 盘符起点（如 D:\...），跳过 MS-SHLLINK 长度前缀
				start := -1
				for j := i; j >= 2 && i-j < 512; j-- {
					if units[j] == '\\' && units[j-1] == ':' && isASCIILetter(units[j-2]) {
						start = j - 2
						break
					}
					if units[j] < 0x20 {
						break
					}
				}
				if start >= 0 {
					candidate := string(utf16.Decode(units[start : i+len(suffix)]))
					if targets.hasExecutable(candidate) {
						return true
					}
				}
			}
		}
	}
	return false
}

func equalFoldUTF16(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isASCIILetter(c uint16) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// removeToastRegistrations 清理注册表 AppUserModelId 下 IconUri 精确等于 targets.toastIcons 中任一项的 Camoufox Toast 标识，及其 InprocServer32 精确等于 targets.toastDLLs 的配对 COM CLSID
func removeToastRegistrations(regRoot registry.Key, classesSubkey string, targets hostCleanupTargets) (int, error) {
	if targets.empty() {
		return 0, nil
	}
	aumidPath := classesSubkey + `\AppUserModelId`
	aumidKey, err := registry.OpenKey(regRoot, aumidPath, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	names, err := aumidKey.ReadSubKeyNames(-1)
	_ = aumidKey.Close()
	if err != nil {
		return 0, err
	}

	removed := 0
	var errs []error
	for _, name := range names {
		if !strings.HasPrefix(strings.ToLower(name), "camoufox") {
			continue
		}
		entryPath := aumidPath + `\` + name
		entryKey, openErr := registry.OpenKey(regRoot, entryPath, registry.QUERY_VALUE)
		if openErr != nil {
			continue
		}
		iconURI, _, _ := entryKey.GetStringValue("IconUri")
		activator, _, _ := entryKey.GetStringValue("CustomActivator")
		_ = entryKey.Close()

		if !targets.hasToastIcon(iconURI) {
			continue
		}
		if isGUIDLiteral(activator) {
			inprocPath := classesSubkey + `\CLSID\` + activator + `\InprocServer32`
			if inprocKey, err := registry.OpenKey(regRoot, inprocPath, registry.QUERY_VALUE); err == nil {
				dllPath, _, _ := inprocKey.GetStringValue("")
				_ = inprocKey.Close()
				if !targets.hasToastDLL(dllPath) {
					continue
				}
				_ = registry.DeleteKey(regRoot, inprocPath)
				_ = registry.DeleteKey(regRoot, classesSubkey+`\CLSID\`+activator)
			}
		}
		if delErr := registry.DeleteKey(regRoot, entryPath); delErr != nil && !errors.Is(delErr, registry.ErrNotExist) {
			errs = append(errs, delErr)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

func isGUIDLiteral(value string) bool {
	if len(value) != 38 || value[0] != '{' || value[37] != '}' {
		return false
	}
	for i := 1; i < 37; i++ {
		ch := value[i]
		if i == 9 || i == 14 || i == 19 || i == 24 {
			if ch != '-' {
				return false
			}
			continue
		}
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}
