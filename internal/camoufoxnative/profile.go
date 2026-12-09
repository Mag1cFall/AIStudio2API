package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/procscan"
	"github.com/gofrs/flock"
)

const (
	// profileStateDirectoryName 为账户缓存目录下保存跨会话精简持久状态的子目录
	profileStateDirectoryName = "profile-state"
	// profileStateMaxFileBytes 为持久化单个站点存储文件的体积上限，防止缓存型大文件无界增长
	profileStateMaxFileBytes = 16 << 20
)

// profileStateEntries 为跨会话保留的精简 Firefox 状态条目：HSTS/Alt-Svc、站点交互权限与站点 IndexedDB/localStorage，不含 cookies.sqlite、prefs.js 与历史记录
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

// restoreAccountProfileState 把账户缓存目录中保存的精简站点状态复制到新建的临时 profile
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

// copyProfileState 把 source 中属于白名单的精简站点状态文件复制到 target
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

// shouldSkipProfileStateFile 过滤锁文件、未检查点 WAL/SHM 与超大缓存文件
func shouldSkipProfileStateFile(rel string, size int64) bool {
	if size > profileStateMaxFileBytes {
		return true
	}
	base := filepath.Base(rel)
	return base == "parent.lock" || base == "lock" || strings.HasSuffix(base, "-wal") || strings.HasSuffix(base, "-shm")
}

// profilePrefix 为本服务创建的 Camoufox 临时 profile 目录名前缀
const profilePrefix = "aistudio-camoufox-"

// loginTempDirPrefix 为隔离登录流程创建的临时账户目录名前缀
const loginTempDirPrefix = "aistudio2api-account-login-"

// legacyLoginTempDirStaleAge 为无锁旧版登录临时目录被视为遗留的最短闲置时长
const legacyLoginTempDirStaleAge = time.Hour

// profileLockName 为 profile 内由创建进程持有的锁文件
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

// createProfile 创建临时 profile 并在浏览器生命周期内持有其锁文件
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

// isLegacyStaleLoginTempDir 判断无锁目录是否为旧版 os.MkdirTemp("", "aistudio2api-account-login-*") 遗留的隔离登录目录：纯数字后缀、闲置超过一小时且目录为空或仅含指纹文件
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
