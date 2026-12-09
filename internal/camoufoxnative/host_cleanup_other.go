//go:build !windows

package camoufoxnative

// RemoveStaleHostArtifacts 在非 Windows 平台上为空操作
func RemoveStaleHostArtifacts() (HostCleanupResult, error) {
	return HostCleanupResult{}, nil
}
