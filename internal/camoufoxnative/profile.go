package camoufoxnative

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/procscan"
	"github.com/gofrs/flock"
	_ "github.com/mattn/go-sqlite3"
)

const (
	profileStateDirectoryName = "profile-state"
	containerStateFileName    = "container-state.json"
	// profileStateMaxFileBytes 限制单个站点存储文件的持久化体积，防止缓存型大文件无界增长
	profileStateMaxFileBytes = 16 << 20
)

// profileStateEntries 为跨会话保留的精简 Firefox 状态条目（HSTS/Alt-Svc、站点交互权限与 IndexedDB/localStorage）
// 不含 cookies.sqlite、prefs.js 与浏览历史
var profileStateEntries = []string{
	"SiteSecurityServiceState.bin",
	"SiteSecurityServiceState.txt",
	"AlternateServices.bin",
	"permissions.sqlite",
	"storage.sqlite",
	"storage/ls-archive.sqlite",
	"storage/default",
}

// cleanStaleProfileStaging 恢复中断替换留下的 .old 备份并删除异常退出遗留的临时暂存目录
func cleanStaleProfileStaging(cacheDirectory string) {
	if cacheDirectory == "" {
		return
	}
	for _, base := range []string{profileStateDirectoryName, profileStartupDirectoryName} {
		target := filepath.Join(cacheDirectory, base)
		backup := target + ".old"
		if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
			if _, oldErr := os.Stat(backup); oldErr == nil {
				_ = os.Rename(backup, target)
			}
		}
		_ = os.RemoveAll(target + ".new")
		_ = os.RemoveAll(backup)
	}
}

func restoreAccountProfileState(cacheDirectory, profile string) {
	if cacheDirectory == "" {
		return
	}
	cleanStaleProfileStaging(cacheDirectory)
	source := filepath.Join(cacheDirectory, profileStateDirectoryName)
	_ = copyProfileState(source, profile)
}

// saveAccountProfileState 在浏览器干净退出后，把临时 profile 中的精简站点状态通过备份替换到账户缓存目录，替换失败时保留原有状态
func saveAccountProfileState(profile, cacheDirectory string) {
	if cacheDirectory == "" {
		return
	}
	if _, err := os.Stat(cacheDirectory); err != nil {
		return
	}
	target := filepath.Join(cacheDirectory, profileStateDirectoryName)
	staging := target + ".new"
	backup := target + ".old"
	_ = os.RemoveAll(staging)
	_ = os.RemoveAll(backup)
	if err := copyProfileState(profile, staging); err != nil {
		_ = os.RemoveAll(staging)
		return
	}
	hasBackup := false
	if _, statErr := os.Stat(target); statErr == nil {
		if err := os.Rename(target, backup); err != nil {
			_ = os.RemoveAll(staging)
			return
		}
		hasBackup = true
	}
	if err := os.Rename(staging, target); err != nil {
		_ = os.RemoveAll(staging)
		if hasBackup {
			_ = os.Rename(backup, target)
		}
		return
	}
	if hasBackup {
		_ = os.RemoveAll(backup)
	}
}

func copyProfileState(source, target string) error {
	for _, name := range profileStateEntries {
		root := filepath.Join(source, filepath.FromSlash(name))
		info, err := os.Stat(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if shouldSkipProfileStateFile(name, info.Size()) {
				continue
			}
			if err := copyStartupFile(root, filepath.Join(target, filepath.FromSlash(name))); err != nil {
				return err
			}
			continue
		}
		err = fs.WalkDir(os.DirFS(source), name, func(rel string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == "cache" {
					return fs.SkipDir
				}
				return nil
			}
			entryInfo, infoErr := entry.Info()
			if infoErr != nil {
				return nil
			}
			if shouldSkipProfileStateFile(rel, entryInfo.Size()) {
				return nil
			}
			if err := copyStartupFile(filepath.Join(source, filepath.FromSlash(rel)), filepath.Join(target, filepath.FromSlash(rel))); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func shouldSkipProfileStateFile(rel string, size int64) bool {
	if size > profileStateMaxFileBytes {
		return true
	}
	base := filepath.Base(rel)
	return base == "parent.lock" || base == "lock" || strings.HasSuffix(base, "-wal") || strings.HasSuffix(base, "-shm")
}

// parseOriginDirUserContext 拆解 storage/default 子目录名中的 userContextId
// 返回去掉 userContextId 后的规范目录名与原容器编号
func parseOriginDirUserContext(name string) (string, uint32) {
	base, suffix, hasCaret := strings.Cut(name, "^")
	if !hasCaret {
		return name, 0
	}
	var ucid uint32
	parts := strings.Split(suffix, "&")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if val, ok := strings.CutPrefix(part, "userContextId="); ok {
			if parsed, err := strconv.ParseUint(val, 10, 32); err == nil {
				ucid = uint32(parsed)
			}
			continue
		}
		if part != "" {
			kept = append(kept, part)
		}
	}
	if len(kept) == 0 {
		return base, ucid
	}
	return base + "^" + strings.Join(kept, "&"), ucid
}

// formatOriginDirForUserContext 按 Gecko OriginAttributes::CreateSuffix 顺序为规范目录名附加 userContextId
func formatOriginDirForUserContext(canonical string, ucid uint32) string {
	if ucid == 0 {
		return canonical
	}
	ucPart := fmt.Sprintf("userContextId=%d", ucid)
	base, suffix, hasCaret := strings.Cut(canonical, "^")
	if !hasCaret || suffix == "" {
		return base + "^" + ucPart
	}
	return base + "^" + ucPart + "&" + suffix
}

// originDirToPrincipalOrigin 将 storage/default 子目录名还原为
// Gecko createContentPrincipalFromOrigin 接受的 origin 字符串
func originDirToPrincipalOrigin(dirName string) string {
	base, suffix, hasCaret := strings.Cut(dirName, "^")
	scheme, rest, ok := strings.Cut(base, "+++")
	if !ok || (scheme != "http" && scheme != "https") || rest == "" {
		return ""
	}
	if plus := strings.LastIndexByte(rest, '+'); plus > 0 {
		if _, err := strconv.ParseUint(rest[plus+1:], 10, 32); err == nil {
			rest = rest[:plus] + ":" + rest[plus+1:]
		}
	}
	origin := scheme + "://" + rest
	if hasCaret && suffix != "" {
		origin += "^" + suffix
	}
	return origin
}

// readContainerStateJSON 读取账户缓存目录中跨重启保存的容器权限、HSTS 与 Alt-Svc JSON，不存在时返回 nil
func readContainerStateJSON(cacheDirectory string) []byte {
	if cacheDirectory == "" {
		return nil
	}
	cleanStaleProfileStaging(cacheDirectory)
	data, err := os.ReadFile(filepath.Join(cacheDirectory, profileStateDirectoryName, containerStateFileName))
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

// saveContainerStateJSON 原子写入账户容器的权限、HSTS 与 Alt-Svc 持久化状态 JSON
func saveContainerStateJSON(cacheDirectory string, data []byte) error {
	if cacheDirectory == "" || len(data) == 0 {
		return nil
	}
	dir := filepath.Join(cacheDirectory, profileStateDirectoryName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(dir, containerStateFileName)
	tmp, err := os.CreateTemp(dir, ".container-state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// rewriteOriginSQLite 同步 IndexedDB 与 LocalStorage 数据库 database.origin 字段与目标容器 origin 一致
func rewriteOriginSQLite(path, targetOrigin string) {
	if targetOrigin == "" || !strings.HasSuffix(path, ".sqlite") {
		return
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		slog.Warn("恢复浏览器站点数据失败", "path", path, "error", err)
		return
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE database SET origin = ? WHERE origin != ?", targetOrigin, targetOrigin); err != nil {
		slog.Warn("恢复浏览器站点数据失败", "path", path, "error", err)
		return
	}
	_, _ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
}

// rewriteOriginMetadataV2 保持 .metadata-v2 头部时间戳、persisted 标记与尾部配额字段不变
// 仅将 suffix、group 与 storageOrigin 字段同步为 targetOrigin
func rewriteOriginMetadataV2(path, targetOrigin string) {
	if targetOrigin == "" {
		return
	}
	raw, err := os.ReadFile(path)
	const headerLen = 17
	if err != nil || len(raw) < headerLen+12 {
		return
	}
	readStr := func(pos int) (string, int, bool) {
		if pos+4 > len(raw) {
			return "", pos, false
		}
		n := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n > len(raw) {
			return "", pos, false
		}
		return string(raw[pos : pos+n]), pos + n, true
	}
	_, pos, ok := readStr(headerLen)
	if !ok {
		return
	}
	oldGroup, pos, ok := readStr(pos)
	if !ok {
		return
	}
	_, pos, ok = readStr(pos)
	if !ok || pos+5 > len(raw) || binary.BigEndian.Uint32(raw[pos+1:pos+5]) != 0xabcd1234 {
		return
	}
	newSuffix := ""
	if _, suf, hasCaret := strings.Cut(targetOrigin, "^"); hasCaret && suf != "" {
		newSuffix = "^" + suf
	}
	baseGroup, _, _ := strings.Cut(oldGroup, "^")
	newGroup := baseGroup + newSuffix
	out := make([]byte, 0, headerLen+12+len(newSuffix)+len(newGroup)+len(targetOrigin)+len(raw)-pos)
	out = append(out, raw[:headerLen]...)
	writeStr := func(s string) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		out = append(out, lenBuf[:]...)
		out = append(out, s...)
	}
	writeStr(newSuffix)
	writeStr(newGroup)
	writeStr(targetOrigin)
	out = append(out, raw[pos:]...)
	_ = os.WriteFile(path, out, 0o600)
}

// copyOriginStorageDir 复制单个 origin 存储目录，跳过 cache 子目录与临时锁/WAL 文件
// 复制后保留 .metadata-v2 的 persisted 标记并重写其 origin 与 SQLite database.origin
func copyOriginStorageDir(srcDir, dstDir, targetOrigin string) error {
	return fs.WalkDir(os.DirFS(srcDir), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return os.MkdirAll(dstDir, 0o700)
		}
		if entry.IsDir() {
			if entry.Name() == "cache" {
				return fs.SkipDir
			}
			return os.MkdirAll(filepath.Join(dstDir, filepath.FromSlash(rel)), 0o700)
		}
		info, err := entry.Info()
		if err != nil || shouldSkipProfileStateFile(rel, info.Size()) {
			return nil
		}
		dstPath := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := copyStartupFile(filepath.Join(srcDir, filepath.FromSlash(rel)), dstPath); err != nil {
			return err
		}
		if entry.Name() == ".metadata-v2" {
			rewriteOriginMetadataV2(dstPath, targetOrigin)
		} else {
			rewriteOriginSQLite(dstPath, targetOrigin)
		}
		return nil
	})
}

// restoreContainerStorageDefault 将账户持久化的 storage/default 各 origin 目录按目标 ucid 映射到运行中 profile
func restoreContainerStorageDefault(cacheDirectory, profile string, ucid uint32) error {
	if cacheDirectory == "" || profile == "" {
		return nil
	}
	cleanStaleProfileStaging(cacheDirectory)
	srcRoot := filepath.Join(cacheDirectory, profileStateDirectoryName, "storage", "default")
	entries, err := os.ReadDir(srcRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dstRoot := filepath.Join(profile, "storage", "default")
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		canonical, _ := parseOriginDirUserContext(entry.Name())
		dstName := formatOriginDirForUserContext(canonical, ucid)
		if err := copyOriginStorageDir(filepath.Join(srcRoot, entry.Name()), filepath.Join(dstRoot, dstName), originDirToPrincipalOrigin(dstName)); err != nil {
			return err
		}
	}
	return nil
}

// listContainerStorageOrigins 返回运行中 profile 的 storage/default 下属于 ucid 的全部 origin
// 供 QuotaManager 落盘刷新使用
func listContainerStorageOrigins(profile string, ucid uint32) []string {
	if profile == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(profile, "storage", "default"))
	if err != nil {
		return nil
	}
	var origins []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		_, entryUcid := parseOriginDirUserContext(entry.Name())
		if entryUcid != ucid {
			continue
		}
		if origin := originDirToPrincipalOrigin(entry.Name()); origin != "" {
			origins = append(origins, origin)
		}
	}
	return origins
}

// saveContainerStorageDefault 将运行中 profile 属于 ucid 的 storage/default 子目录
// 去掉 userContextId 后原子回写账户缓存目录
func saveContainerStorageDefault(profile, cacheDirectory string, ucid uint32) error {
	if cacheDirectory == "" || profile == "" {
		return nil
	}
	if _, err := os.Stat(cacheDirectory); err != nil {
		return nil
	}
	srcRoot := filepath.Join(profile, "storage", "default")
	entries, err := os.ReadDir(srcRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var matched []os.DirEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		_, entryUcid := parseOriginDirUserContext(entry.Name())
		if entryUcid == ucid {
			matched = append(matched, entry)
		}
	}
	if len(matched) == 0 {
		return nil
	}
	storageParent := filepath.Join(cacheDirectory, profileStateDirectoryName, "storage")
	if err := os.MkdirAll(storageParent, 0o700); err != nil {
		return err
	}
	target := filepath.Join(storageParent, "default")
	staging := target + ".new"
	backup := target + ".old"
	_ = os.RemoveAll(staging)
	_ = os.RemoveAll(backup)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return err
	}
	for _, entry := range matched {
		canonical, _ := parseOriginDirUserContext(entry.Name())
		if err := copyOriginStorageDir(filepath.Join(srcRoot, entry.Name()), filepath.Join(staging, canonical), originDirToPrincipalOrigin(canonical)); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
	}
	hasBackup := false
	if _, statErr := os.Stat(target); statErr == nil {
		if err := os.Rename(target, backup); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		hasBackup = true
	}
	if err := os.Rename(staging, target); err != nil {
		_ = os.RemoveAll(staging)
		if hasBackup {
			_ = os.Rename(backup, target)
		}
		return err
	}
	if hasBackup {
		_ = os.RemoveAll(backup)
	}
	return nil
}

const profilePrefix = "aistudio-camoufox-"

const loginTempDirPrefix = "aistudio2api-account-login-"

// legacyLoginTempDirStaleAge 为无锁登录临时目录被判定为遗留的最短闲置时长
const legacyLoginTempDirStaleAge = time.Hour

const profileLockName = ".aistudio2api-profile.lock"

// CreateLoginTempDir 创建带进程锁的隔离登录临时目录，返回目录路径与清理函数；异常退出后由 RemoveStaleProfiles 清理
func CreateLoginTempDir() (string, func() error, error) {
	dir, err := os.MkdirTemp("", loginTempDirPrefix+"*")
	if err != nil {
		return "", nil, fmt.Errorf("创建隔离登录目录: %w", err)
	}
	lock := flock.New(filepath.Join(dir, profileLockName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		_ = os.RemoveAll(dir)
		return "", nil, errors.Join(fmt.Errorf("锁定隔离登录目录"), err)
	}
	return dir, func() error {
		return removeProfile(dir, lock)
	}, nil
}

func createProfile() (string, *flock.Flock, error) {
	profile, err := os.MkdirTemp("", profilePrefix+"*")
	if err != nil {
		return "", nil, fmt.Errorf("创建 Camoufox profile: %w", err)
	}
	lock := flock.New(filepath.Join(profile, profileLockName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		_ = os.RemoveAll(profile)
		return "", nil, errors.Join(fmt.Errorf("锁定 Camoufox profile"), err)
	}
	return profile, lock, nil
}

// removeProfile 先删除目录内除锁文件外的全部内容，确认清理成功后再释放并删除锁文件与目录，防止 Windows 文件占用报错时先删锁文件造成遗留僵尸目录
func removeProfile(profile string, lock *flock.Flock) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir(profile)
		if errors.Is(err, fs.ErrNotExist) {
			if lock != nil {
				_ = lock.Unlock()
			}
			return nil
		}
		if err != nil {
			if lock != nil {
				_ = lock.Unlock()
			}
			return err
		}
		var removeErr error
		for _, entry := range entries {
			if entry.Name() == profileLockName {
				continue
			}
			if err := os.RemoveAll(filepath.Join(profile, entry.Name())); err != nil {
				removeErr = err
			}
		}
		if removeErr == nil {
			break
		}
		if time.Now().After(deadline) {
			if lock != nil {
				_ = lock.Unlock()
			}
			return removeErr
		}
		time.Sleep(100 * time.Millisecond)
	}
	if lock != nil {
		if err := lock.Unlock(); err != nil {
			return fmt.Errorf("释放 Camoufox profile 锁: %w", err)
		}
	}
	for {
		err := os.RemoveAll(profile)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// RemoveStaleProfiles 结束仍在使用创建进程已退出的临时 profile 的进程树，再删除这些 profile 与遗留的隔离登录临时目录并返回删除数量
func RemoveStaleProfiles() (int, error) {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("读取临时目录: %w", err)
	}
	stale := map[string]*flock.Flock{}
	var legacyLoginDirs []string
	now := time.Now()
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		isProfile := strings.HasPrefix(name, profilePrefix)
		isLoginDir := strings.HasPrefix(name, loginTempDirPrefix)
		if !isProfile && !isLoginDir {
			continue
		}
		profile := filepath.Join(root, name)
		lockPath := filepath.Join(profile, profileLockName)
		if _, err := os.Stat(lockPath); err != nil {
			if isLoginDir && errors.Is(err, fs.ErrNotExist) && isLegacyStaleLoginTempDir(profile, name, entry, now) {
				legacyLoginDirs = append(legacyLoginDirs, profile)
			}
			continue
		}
		lock := flock.New(lockPath)
		if locked, err := lock.TryLock(); err == nil && locked {
			stale[profile] = lock
		}
	}
	if len(stale) == 0 && len(legacyLoginDirs) == 0 {
		return 0, nil
	}
	if len(stale) > 0 {
		err = endProfileProcesses(stale)
	}
	removed := 0
	for profile, lock := range stale {
		if removeErr := removeProfile(profile, lock); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("删除遗留 Camoufox profile %s: %w", profile, removeErr))
			continue
		}
		removed++
	}
	for _, dir := range legacyLoginDirs {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("删除遗留隔离登录目录 %s: %w", dir, removeErr))
			continue
		}
		removed++
	}
	return removed, err
}

// isLegacyStaleLoginTempDir 识别无锁隔离登录遗留目录：纯数字后缀、闲置满 1 小时且为空或仅含指纹文件
func isLegacyStaleLoginTempDir(dir, name string, entry fs.DirEntry, now time.Time) bool {
	suffix := strings.TrimPrefix(name, loginTempDirPrefix)
	if suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	info, err := entry.Info()
	if err != nil || now.Sub(info.ModTime()) < legacyLoginTempDirStaleAge {
		return false
	}
	children, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, child := range children {
		if child.IsDir() || child.Type()&fs.ModeSymlink != 0 {
			return false
		}
		childName := child.Name()
		isFingerprint := childName == "camoufox-fingerprint.json"
		isFingerprintTmp := strings.HasPrefix(childName, ".camoufox-fingerprint.json-") && strings.HasSuffix(childName, ".tmp")
		if !isFingerprint && !isFingerprintTmp {
			return false
		}
	}
	return true
}

// endProfileProcesses 结束命令行以 -profile 指向 profiles 中目录的进程及其全部子孙进程
func endProfileProcesses(profiles map[string]*flock.Flock) error {
	processes, err := procscan.List(context.Background())
	if err != nil {
		return fmt.Errorf("列出进程: %w", err)
	}
	var targets []int32
	seen := map[int32]bool{}
	for _, candidate := range processes {
		if index := slices.Index(candidate.Args, "-profile"); index >= 0 && index+1 < len(candidate.Args) && profiles[candidate.Args[index+1]] != nil {
			if !seen[candidate.PID] {
				seen[candidate.PID] = true
				targets = append(targets, candidate.PID)
			}
		}
	}
	if len(targets) == 0 {
		return nil
	}
	children := map[int32][]int32{}
	for _, candidate := range processes {
		if candidate.PPID > 0 {
			children[candidate.PPID] = append(children[candidate.PPID], candidate.PID)
		}
	}
	for index := 0; index < len(targets); index++ {
		for _, child := range children[targets[index]] {
			if !seen[child] {
				seen[child] = true
				targets = append(targets, child)
			}
		}
	}
	var killErrors []error
	for _, pid := range targets {
		if err := procscan.Kill(pid); err != nil && !errors.Is(err, os.ErrProcessDone) {
			killErrors = append(killErrors, fmt.Errorf("结束遗留 Camoufox 进程 %d: %w", pid, err))
		}
	}
	return errors.Join(killErrors...)
}
