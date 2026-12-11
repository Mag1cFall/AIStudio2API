//go:build !windows

package camoufoxnative

func RemoveStaleHostArtifacts() (HostCleanupResult, error) {
	return HostCleanupResult{}, nil
}
