package main

import (
	"os"
	"os/exec"
	"strings"
	"time"
)

// init 把本地时区设为 TZ 或系统设置中的时区，Go 在安卓上固定使用 UTC
func init() {
	zone := os.Getenv("TZ")
	if zone == "" {
		output, _ := exec.Command("/system/bin/getprop", "persist.sys.timezone").Output()
		zone = strings.TrimSpace(string(output))
	}
	if location, err := time.LoadLocation(zone); err == nil {
		time.Local = location
	}
}
