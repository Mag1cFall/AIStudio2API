package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/gofrs/flock"
)

// legacyRuntimeDirectories 是启动清理时从 runtime/ 删除的遗留目录名
var legacyRuntimeDirectories = []string{"cloakbrowser", "webview", "geoip"}

// waaInterpreterKeepCount 是每个账户根目录的 .waa-interpreters 中至少保留的最新解释器文件数
const waaInterpreterKeepCount = 4

// waaInterpreterProtectAge 是保护期内不被清理的解释器文件修改时长，避免误删仍在使用的解释器
const waaInterpreterProtectAge = 24 * time.Hour

// runtimeCleanupOnce 保证每进程只在服务就绪后在后台执行一次旧目录与缓存清理
var runtimeCleanupOnce sync.Once

// runtimeCleanupResult 记录启动清理实际删除的旧目录、缓存文件与释放字节数
type runtimeCleanupResult struct {
	LegacyDirs   int
	Interpreters int
	Leases       int
	FreedBytes   int64
}

func (r runtimeCleanupResult) totalRemoved() int {
	return r.LegacyDirs + r.Interpreters + r.Leases
}

// removeLegacyRuntimeArtifactsAsync 每进程后台执行一次遗留目录、过期解释器缓存与孤立锁文件清理
func removeLegacyRuntimeArtifactsAsync(runtimeDir string, authStates string, log func(level, message string, attrs ...any)) {
	runtimeCleanupOnce.Do(func() {
		roots := splitAuthRoots(authStates)
		go func() {
			result, err := cleanupLegacyRuntimeArtifacts(runtimeDir, roots, time.Now())
			if err != nil {
				log("WARN", "清理旧版遗留目录或过期缓存失败", "removed", result.totalRemoved(), "bytes", result.FreedBytes, "error", err)
				return
			}
			if result.totalRemoved() > 0 {
				log("INFO", "已清理旧版遗留目录与过期缓存", "removed", result.LegacyDirs, "files", result.Interpreters+result.Leases, "bytes", result.FreedBytes)
			}
		}()
	})
}

func splitAuthRoots(raw string) []string {
	seen := make(map[string]struct{})
	var roots []string
	for part := range strings.SplitSeq(raw, ",") {
		cleaned := strings.TrimSpace(part)
		if cleaned == "" {
			continue
		}
		abs, err := filepath.Abs(cleaned)
		if err == nil {
			cleaned = abs
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		roots = append(roots, cleaned)
	}
	return roots
}

func cleanupLegacyRuntimeArtifacts(runtimeDir string, authRoots []string, now time.Time) (runtimeCleanupResult, error) {
	var result runtimeCleanupResult
	var errs []error

	for _, name := range legacyRuntimeDirectories {
		target := filepath.Join(runtimeDir, name)
		info, err := os.Lstat(target)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		size := directoryBytes(target)
		if err := os.RemoveAll(target); err != nil {
			errs = append(errs, err)
			continue
		}
		result.LegacyDirs++
		result.FreedBytes += size
	}

	for _, root := range authRoots {
		removedInterpreters, freedInterpreters, err := pruneWAAInterpreters(filepath.Join(root, config.WAAInterpreterCacheName), now)
		result.Interpreters += removedInterpreters
		result.FreedBytes += freedInterpreters
		if err != nil {
			errs = append(errs, err)
		}

		removedLeases, freedLeases, err := pruneStaleLeases(root)
		result.Leases += removedLeases
		result.FreedBytes += freedLeases
		if err != nil {
			errs = append(errs, err)
		}
	}

	return result, errors.Join(errs...)
}

func directoryBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, statErr := entry.Info(); statErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// pruneWAAInterpreters 清理 .waa-interpreters 中超过保留份数且超出保护期的旧解释器文件
func pruneWAAInterpreters(dir string, now time.Time) (int, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	type item struct {
		path    string
		modTime time.Time
		size    int64
	}
	files := make([]item, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, item{
			path:    filepath.Join(dir, entry.Name()),
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}
	if len(files) <= waaInterpreterKeepCount {
		return 0, 0, nil
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	var removed int
	var freed int64
	var errs []error
	for _, file := range files[waaInterpreterKeepCount:] {
		if now.Sub(file.modTime) < waaInterpreterProtectAge {
			continue
		}
		if err := os.Remove(file.path); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		removed++
		freed += file.size
	}
	return removed, freed, errors.Join(errs...)
}

// pruneStaleLeases 清理账户目录已不存在且当前未被持有的孤立 .leases 锁文件
func pruneStaleLeases(authRoot string) (int, int64, error) {
	leaseDir := filepath.Join(authRoot, ".leases")
	entries, err := os.ReadDir(leaseDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	var removed int
	var freed int64
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		accountID, ok := leaseAccountID(name)
		if !ok || accountID == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(authRoot, accountID)); err == nil || !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		lockPath := filepath.Join(leaseDir, name)
		lock := flock.New(lockPath)
		locked, err := lock.TryLock()
		if err != nil || !locked {
			continue
		}
		_ = lock.Unlock()
		var size int64
		if info, statErr := entry.Info(); statErr == nil {
			size = info.Size()
		}
		if err := os.Remove(lockPath); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		removed++
		freed += size
	}
	return removed, freed, errors.Join(errs...)
}

func leaseAccountID(fileName string) (string, bool) {
	if id, ok := strings.CutSuffix(fileName, ".runtime.lock"); ok {
		return id, true
	}
	if id, ok := strings.CutSuffix(fileName, ".lock"); ok {
		return id, true
	}
	return "", false
}
