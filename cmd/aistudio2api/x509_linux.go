//go:build linux

package main

import _ "golang.org/x/crypto/x509roots/fallback" // 系统没有根证书时使用的 Mozilla 根证书
