package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// FindExecutable 定位 Camoufox，本地缺失时经 proxy（空则直连）自动下载
// 查找顺序：CAMOUFOX_PATH（文件或安装目录）、指定 CAMOUFOX_VERSION 时的 runtime/camoufox-versions/<版本>、未指定时的 runtime/camoufox
// Linux 与 macOS 下按需补齐 Windows 字体分包
func FindExecutable(ctx context.Context, proxy string) (string, error) {
	return findExecutableForOS(ctx, proxy, runtime.GOOS)
}

func findExecutableForOS(ctx context.Context, proxy string, hostOS string) (string, error) {
	configuredPath, configuredVersion, _ := currentSource()
	return findExecutableForSource(ctx, proxy, hostOS, configuredPath, configuredVersion)
}

func findExecutableForSource(ctx context.Context, proxy string, hostOS string, configuredPath string, configuredVersion string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if configuredPath != "" {
		path, build, err := validateExecutablePathForOS(configuredPath, hostOS)
		if err != nil {
			return "", fmt.Errorf("CAMOUFOX_PATH: %w", err)
		}
		if err := ensureExecutableWindowsFonts(ctx, path, proxy, hostOS); err != nil {
			return "", fmt.Errorf("自动准备 Camoufox: %w", err)
		}
		logBuildNotice(build)
		return path, nil
	}
	name, err := camoufoxExecutablePathForOS(hostOS)
	if err != nil {
		return "", err
	}
	if configuredVersion != "" {
		version, verErr := ValidateReleaseVersion(configuredVersion)
		if verErr != nil {
			return "", verErr
		}
		path, ok := installedExecutableForVersion(ctx, name, version)
		if !ok {
			if path, err = installCamoufoxVersion(ctx, name, proxy, version); err != nil {
				return "", fmt.Errorf("自动准备 Camoufox: %w", err)
			}
			return path, nil
		}
		if err := ensureExecutableWindowsFonts(ctx, path, proxy, hostOS); err != nil {
			return "", fmt.Errorf("自动准备 Camoufox: %w", err)
		}
		if build, buildErr := inspectBuild(path, hostOS); buildErr == nil {
			logBuildNotice(build)
		}
		return path, nil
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

// Installed 检查本机是否已就绪当前配置的 Camoufox 及其 Windows 字体分包
func Installed() bool {
	configuredPath, configuredVersion, _ := currentSource()
	if configuredPath != "" {
		path, _, err := validateExecutablePathForOS(configuredPath, runtime.GOOS)
		return err == nil && hasWindowsFontsInDir(windowsFontsDirForExecutable(path, runtime.GOOS), runtime.GOOS)
	}
	name, err := camoufoxExecutablePath()
	if err != nil {
		return false
	}
	if configuredVersion != "" {
		version, verErr := ValidateReleaseVersion(configuredVersion)
		if verErr != nil {
			return false
		}
		path, ok := installedExecutableForVersion(context.Background(), name, version)
		return ok && hasWindowsFontsInDir(windowsFontsDirForExecutable(path, runtime.GOOS), runtime.GOOS)
	}
	path, ok := installedExecutable(context.Background(), name)
	return ok && hasWindowsFontsInDir(windowsFontsDirForExecutable(path, runtime.GOOS), runtime.GOOS)
}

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
	case "android":
		return "", errors.New("Camoufox 没有安卓版：添加账户用“粘贴 Cookie”或“远程添加”，WAA 后端选 SpiderMonkey")
	default:
		return "", fmt.Errorf("Camoufox 不支持 %s", hostOS)
	}
}

// requireRegularExecutable 校验 path 存在且不是目录，返回绝对路径
func requireRegularExecutable(path string) (string, error) {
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
	return absolute, nil
}

func validateCamoufoxExecutable(path string) (string, error) {
	absolute, err := requireRegularExecutable(path)
	if err != nil {
		return "", err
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

// camoufoxVersion 从 application.ini 读取版本，复用 camoufoxVersionAndBuildID 解析规则
func camoufoxVersion(executable string) (string, error) {
	version, _, err := camoufoxVersionAndBuildID(executable)
	return version, err
}
