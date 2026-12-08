package camoufoxnative

import (
	"context"
	"encoding/json"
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
	// profileStateLocalStorageName 为账户持久状态目录中保存运行期 localStorage 快照的文件名
	profileStateLocalStorageName = "local-storage.json"
	// profileStateMaxFileBytes 为持久化单个站点存储文件的体积上限，防止缓存型大文件无界增长
	profileStateMaxFileBytes = 16 << 20
)

// profileStateEntries 为跨会话保留的精简 Firefox 状态条目：HSTS/Alt-Svc 与站点 IndexedDB/localStorage，不含 cookies.sqlite、prefs.js 与历史记录
var profileStateEntries = []string{
	"SiteSecurityServiceState.bin",
	"SiteSecurityServiceState.txt",
	"AlternateServices.bin",
	"storage.sqlite",
	"storage/ls-archive.sqlite",
	"storage/default",
}

// cleanStaleProfileStaging 删除上次异常退出在账户缓存目录中遗留的临时暂存目录
func cleanStaleProfileStaging(cacheDirectory string) {
	if cacheDirectory == "" {
		return
	}
	for _, name := range []string{profileStateDirectoryName + ".new", profileStartupDirectoryName + ".new"} {
		_ = os.RemoveAll(filepath.Join(cacheDirectory, name))
	}
}

// restoreAccountProfileState 把账户缓存目录中保存的精简站点状态复制到新建的临时 profile
func restoreAccountProfileState(cacheDirectory, profile string) {
	if cacheDirectory == "" {
		return
	}
	source := filepath.Join(cacheDirectory, profileStateDirectoryName)
	_, _ = copyProfileState(source, profile)
}

// saveAccountProfileState 在浏览器干净退出后，把临时 profile 中的精简站点状态原子替换到账户缓存目录
func saveAccountProfileState(profile, cacheDirectory string) {
	if cacheDirectory == "" {
		return
	}
	if _, err := os.Stat(cacheDirectory); err != nil {
		return
	}
	target := filepath.Join(cacheDirectory, profileStateDirectoryName)
	staging := target + ".new"
	_ = os.RemoveAll(staging)
	copied, err := copyProfileState(profile, staging)
	if err != nil || copied == 0 {
		_ = os.RemoveAll(staging)
		return
	}
	// 保留退出前写入的运行期 localStorage 快照
	savedLS := filepath.Join(target, profileStateLocalStorageName)
	if _, statErr := os.Stat(savedLS); statErr == nil {
		_ = copyStartupFile(savedLS, filepath.Join(staging, profileStateLocalStorageName))
	}
	_ = os.RemoveAll(target)
	if err := os.Rename(staging, target); err != nil {
		_ = os.RemoveAll(staging)
	}
}

// copyProfileState 把 source 中属于白名单的精简站点状态文件复制到 target，返回复制的文件数
func copyProfileState(source, target string) (int, error) {
	copied := 0
	for _, name := range profileStateEntries {
		root := filepath.Join(source, filepath.FromSlash(name))
		info, err := os.Stat(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return copied, err
		}
		if !info.IsDir() {
			if shouldSkipProfileStateFile(name, info.Size()) {
				continue
			}
			if err := copyStartupFile(root, filepath.Join(target, filepath.FromSlash(name))); err != nil {
				return copied, err
			}
			copied++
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
			copied++
			return nil
		})
		if err != nil {
			return copied, err
		}
	}
	return copied, nil
}

// shouldSkipProfileStateFile 过滤锁文件、未检查点 WAL/SHM 与超大缓存文件
func shouldSkipProfileStateFile(rel string, size int64) bool {
	if size > profileStateMaxFileBytes {
		return true
	}
	base := filepath.Base(rel)
	return base == "parent.lock" || base == "lock" || strings.HasSuffix(base, "-wal") || strings.HasSuffix(base, "-shm")
}

// loadAccountLocalStorage 读取账户缓存目录中保存的运行期 localStorage 快照，不存在或损坏时返回 nil
func loadAccountLocalStorage(cacheDirectory string) []storageOrigin {
	if cacheDirectory == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(cacheDirectory, profileStateDirectoryName, profileStateLocalStorageName))
	if err != nil {
		return nil
	}
	var origins []storageOrigin
	if json.Unmarshal(data, &origins) != nil {
		return nil
	}
	return origins
}

// saveAccountLocalStorage 原子保存运行期 localStorage 快照到账户持久状态目录
func saveAccountLocalStorage(cacheDirectory string, origins []storageOrigin) {
	if cacheDirectory == "" || len(origins) == 0 {
		return
	}
	dir := filepath.Join(cacheDirectory, profileStateDirectoryName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.Marshal(origins)
	if err != nil {
		return
	}
	target := filepath.Join(dir, profileStateLocalStorageName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
	}
}

// mergeStorageOrigins 把运行期保存的 localStorage 与 storage-state.json 的 origins 合并，同源同键以 configured 为准
func mergeStorageOrigins(saved, configured []storageOrigin) []storageOrigin {
	if len(saved) == 0 {
		return configured
	}
	if len(configured) == 0 {
		return saved
	}
	byOrigin := make(map[string]map[string]string, len(saved)+len(configured))
	order := make([]string, 0, len(saved)+len(configured))
	add := func(list []storageOrigin) {
		for _, item := range list {
			if item.Origin == "" || len(item.LocalStorage) == 0 {
				continue
			}
			kv, ok := byOrigin[item.Origin]
			if !ok {
				kv = make(map[string]string, len(item.LocalStorage))
				byOrigin[item.Origin] = kv
				order = append(order, item.Origin)
			}
			for _, entry := range item.LocalStorage {
				kv[entry.Name] = entry.Value
			}
		}
	}
	add(saved)
	add(configured)
	merged := make([]storageOrigin, 0, len(order))
	for _, origin := range order {
		kv := byOrigin[origin]
		items := make([]localStorageItem, 0, len(kv))
		for name, value := range kv {
			items = append(items, localStorageItem{Name: name, Value: value})
		}
		merged = append(merged, storageOrigin{Origin: origin, LocalStorage: items})
	}
	return merged
}

// profilePrefix 为本服务创建的 Camoufox 临时 profile 目录名前缀
const profilePrefix = "aistudio-camoufox-"

// profileLockName 为 profile 内由创建进程持有的锁文件
const profileLockName = ".aistudio2api-profile.lock"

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

// removeProfile 释放 profile 锁后删除目录，文件仍被占用时在 2 秒内重试
func removeProfile(profile string, lock *flock.Flock) error {
	if lock != nil {
		if err := lock.Unlock(); err != nil {
			return fmt.Errorf("释放 Camoufox profile 锁: %w", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := os.RemoveAll(profile)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// RemoveStaleProfiles 结束仍在使用创建进程已退出的临时 profile 的进程树，再删除这些 profile 并返回删除数量
func RemoveStaleProfiles() (int, error) {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("读取临时目录: %w", err)
	}
	stale := map[string]*flock.Flock{}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), profilePrefix) {
			continue
		}
		profile := filepath.Join(root, entry.Name())
		lockPath := filepath.Join(profile, profileLockName)
		if _, err := os.Stat(lockPath); err != nil {
			continue
		}
		lock := flock.New(lockPath)
		if locked, err := lock.TryLock(); err == nil && locked {
			stale[profile] = lock
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	err = endProfileProcesses(stale)
	removed := 0
	for profile, lock := range stale {
		if removeErr := removeProfile(profile, lock); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("删除遗留 Camoufox profile %s: %w", profile, removeErr))
			continue
		}
		removed++
	}
	return removed, err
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
