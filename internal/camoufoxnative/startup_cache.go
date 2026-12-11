package camoufoxnative

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gofrs/flock"
)

// profileStartupDirectoryName 为非共享路径下回退保存启动缓存的目录名，启用共享目录后自动清理
const profileStartupDirectoryName = "profile-startup"

// sharedStartupCacheDirectoryName 为账户根目录下按浏览器版本与语言共享的启动缓存目录
const sharedStartupCacheDirectoryName = ".camoufox-startup-cache"

// startupCacheEntries 为 profile 中同一 Camoufox 安装的新 profile 可复用的启动缓存
var startupCacheEntries = []string{"compatibility.ini", "startupCache"}

func sanitizeCacheToken(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "default"
	}
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// camoufoxVersionKey 从 application.ini [App] 读取 Version 与 BuildID 作为共享启动缓存版本前缀，缺失时回退 camoufoxRelease
func camoufoxVersionKey(executablePath string) string {
	candidates := []string{}
	if executablePath != "" {
		dir := filepath.Dir(executablePath)
		candidates = append(candidates, filepath.Join(dir, "application.ini"))
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, filepath.Join(filepath.Dir(dir), "Resources", "application.ini"))
		}
	}
	for _, iniPath := range candidates {
		file, err := os.Open(iniPath)
		if err != nil {
			continue
		}
		var section, version, buildID string
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = line
				continue
			}
			if section != "[App]" {
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok {
				switch strings.TrimSpace(k) {
				case "Version":
					version = strings.TrimSpace(v)
				case "BuildID":
					buildID = strings.TrimSpace(v)
				}
			}
		}
		_ = file.Close()
		if version != "" {
			if buildID != "" {
				return sanitizeCacheToken(version + "-" + buildID)
			}
			return sanitizeCacheToken(version)
		}
	}
	return sanitizeCacheToken(camoufoxRelease)
}

func startupCacheLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		locale = "en-US"
	}
	return sanitizeCacheToken(locale)
}

// sharedStartupCacheRoot 返回账户根目录下的共享启动缓存根目录；当 cacheDirectory 非标准账户 camoufox-cache 目录时返回空串
func sharedStartupCacheRoot(cacheDirectory string) string {
	if cacheDirectory == "" || filepath.Base(cacheDirectory) != accountCacheDirectoryName {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Dir(cacheDirectory)), sharedStartupCacheDirectoryName)
}

// restoreStartupCacheFor 按版本与语言将共享启动缓存恢复到新建 profile（startupCache 优先硬链接，compatibility.ini 始终复制）
// 命中共享桶时清理同级每账户副本；未命中时回退从每账户副本复制
func restoreStartupCacheFor(cacheDirectory, profile, versionKey, locale string) {
	if cacheDirectory == "" {
		return
	}
	legacy := filepath.Join(cacheDirectory, profileStartupDirectoryName)
	if root := sharedStartupCacheRoot(cacheDirectory); root != "" {
		bucket := filepath.Join(root, sanitizeCacheToken(versionKey)+"-"+startupCacheLocale(locale))
		if _, err := os.Stat(filepath.Join(bucket, "startupCache")); err == nil {
			if copyErr := copyStartupCache(bucket, profile, true); copyErr == nil {
				_ = os.RemoveAll(legacy)
				return
			}
		}
	}
	_ = copyStartupCache(legacy, profile, false)
}

// saveStartupCacheFor 在浏览器退出后将 profile 启动缓存按版本与语言写入共享目录
// 写入时清理不匹配当前 versionKey 的旧桶及每账户副本；共享桶已存在或锁争用时跳过
func saveStartupCacheFor(profile, cacheDirectory, versionKey, locale string) {
	if _, err := os.Stat(cacheDirectory); err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(profile, "startupCache")); err != nil {
		return
	}
	legacy := filepath.Join(cacheDirectory, profileStartupDirectoryName)
	if root := sharedStartupCacheRoot(cacheDirectory); root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return
		}
		lock := flock.New(filepath.Join(root, ".lock"))
		locked, err := lock.TryLock()
		if err != nil || !locked {
			return
		}
		defer func() { _ = lock.Unlock() }()
		prefix := sanitizeCacheToken(versionKey) + "-"
		bucketName := prefix + startupCacheLocale(locale)
		if entries, readErr := os.ReadDir(root); readErr == nil {
			for _, entry := range entries {
				name := entry.Name()
				if name == ".lock" || strings.HasPrefix(name, prefix) {
					continue
				}
				_ = os.RemoveAll(filepath.Join(root, name))
			}
		}
		target := filepath.Join(root, bucketName)
		if _, err := os.Stat(filepath.Join(target, "startupCache")); err == nil {
			_ = os.RemoveAll(legacy)
			return
		}
		staging := target + ".new." + filepath.Base(profile)
		_ = os.RemoveAll(staging)
		if err := copyStartupCache(profile, staging, false); err != nil {
			_ = os.RemoveAll(staging)
			return
		}
		_ = os.RemoveAll(target)
		if err := os.Rename(staging, target); err != nil {
			_ = os.RemoveAll(staging)
			return
		}
		_ = os.RemoveAll(legacy)
		return
	}
	target := legacy
	staging := target + ".new"
	_ = os.RemoveAll(staging)
	if err := copyStartupCache(profile, staging, false); err != nil {
		_ = os.RemoveAll(staging)
		return
	}
	_ = os.RemoveAll(target)
	_ = os.Rename(staging, target)
}

// copyStartupCache 复制启动缓存条目；allowLink 为真时 startupCache 优先硬链接，compatibility.ini 始终复制
func copyStartupCache(source, target string, allowLink bool) error {
	for _, name := range startupCacheEntries {
		if _, err := os.Stat(filepath.Join(source, name)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		useLink := allowLink && name == "startupCache"
		err := fs.WalkDir(os.DirFS(source), name, func(rel string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			from := filepath.Join(source, filepath.FromSlash(rel))
			to := filepath.Join(target, filepath.FromSlash(rel))
			if useLink {
				if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
					return err
				}
				if err := os.Link(from, to); err == nil {
					return nil
				}
			}
			return copyStartupFile(from, to)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func copyStartupFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(target, source); err != nil {
		_ = target.Close()
		return err
	}
	return target.Close()
}
