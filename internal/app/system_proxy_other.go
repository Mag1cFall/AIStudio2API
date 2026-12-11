//go:build !windows && !darwin

package app

func osProxy() string {
	return ""
}
