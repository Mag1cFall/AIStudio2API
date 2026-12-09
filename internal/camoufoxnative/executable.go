package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// FindExecutable 定位与 camoufoxRelease 同版本的 Camoufox，都没有时经 proxy 下载，proxy 为空时直连；Linux 与 macOS 定位到已有浏览器时按需补齐 Windows 字体分包
func FindExecutable(ctx context.Context, proxy string) (string, error) {
	return findExecutableForOS(ctx, proxy, runtime.GOOS)
}

// findExecutableForOS 按指定宿主系统定位或安装 Camoufox，并在 Linux 与 macOS 定位到已有浏览器时补齐缺失的 Windows 字体分包
func findExecutableForOS(ctx context.Context, proxy string, hostOS string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if configured := strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")); configured != "" {
		path, err := validateCamoufoxExecutable(configured)
		if err != nil {
			return "", fmt.Errorf("CAMOUFOX_PATH: %w", err)
		}
		if err := ensureExecutableWindowsFonts(ctx, path, proxy, hostOS); err != nil {
			return "", fmt.Errorf("自动准备 Camoufox: %w", err)
		}
		return path, nil
	}
	name, err := camoufoxExecutablePathForOS(hostOS)
	if err != nil {
		return "", err
	}
	path, ok := installedExecutable(ctx, name)
	if !ok {
		if path, err = installCamoufox(ctx, name, proxy); err != nil {
			return "", fmt.Errorf("自动准备 Camoufox: %w", err)
		}
		return path, nil
	}
	if err := ensureExecutableWindowsFonts(ctx, path, proxy, hostOS); err != nil {
		return "", fmt.Errorf("自动准备 Camoufox: %w", err)
	}
	return path, nil
}

// Installed 表示本机已有与 camoufoxRelease 同版本的 Camoufox，不触发下载
func Installed() bool {
	if configured := strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")); configured != "" {
		path, err := validateCamoufoxExecutable(configured)
		return err == nil && hasWindowsFontsInDir(windowsFontsDirForExecutable(path, runtime.GOOS), runtime.GOOS)
	}
	name, err := camoufoxExecutablePath()
	if err != nil {
		return false
	}
	path, ok := installedExecutable(context.Background(), name)
	return ok && hasWindowsFontsInDir(windowsFontsDirForExecutable(path, runtime.GOOS), runtime.GOOS)
}

// installedExecutable 在运行目录与可执行文件旁查找已安装的 Camoufox
func installedExecutable(ctx context.Context, name string) (string, bool) {
	candidates := []string{filepath.Join("runtime", "camoufox", name)}
	if executable, executableErr := os.Executable(); executableErr == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "runtime", "camoufox", name))
	}
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return "", false
		}
		if path, err := validateCamoufoxExecutable(candidate); err == nil {
			return path, true
		}
	}
	return "", false
}

func camoufoxExecutablePath() (string, error) {
	return camoufoxExecutablePathForOS(runtime.GOOS)
}

func camoufoxExecutablePathForOS(hostOS string) (string, error) {
	switch hostOS {
	case "windows":
		return "camoufox.exe", nil
	case "linux":
		return "camoufox-bin", nil
	case "darwin":
		return filepath.Join("Camoufox.app", "Contents", "MacOS", "camoufox"), nil
	default:
		return "", fmt.Errorf("Camoufox 不支持 %s", hostOS)
	}
}

func validateCamoufoxExecutable(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("解析 Camoufox 路径: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("Camoufox 路径是目录")
	}
	version, err := camoufoxVersion(absolute)
	if err != nil {
		return "", err
	}
	if version != camoufoxRelease {
		return "", fmt.Errorf("Camoufox 版本 %s 与要求的 %s 不一致", version, camoufoxRelease)
	}
	return absolute, nil
}

// camoufoxVersion 读取发行目录 application.ini 中的 Camoufox 版本
func camoufoxVersion(executable string) (string, error) {
	directory := filepath.Dir(executable)
	for _, candidate := range []string{
		filepath.Join(directory, "application.ini"),
		filepath.Join(filepath.Dir(directory), "Resources", "application.ini"),
	} {
		data, err := os.ReadFile(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("读取 Camoufox 版本: %w", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if version, found := strings.CutPrefix(strings.TrimSpace(line), "Version="); found {
				return strings.TrimSpace(version), nil
			}
		}
	}
	return "", fmt.Errorf("Camoufox 缺少 application.ini 版本")
}
