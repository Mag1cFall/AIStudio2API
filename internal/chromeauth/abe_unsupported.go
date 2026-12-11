//go:build !windows || !amd64

package chromeauth

import "fmt"

// Supported 表示当前平台是否支持从本机 Chrome 导入账户（仅 Windows amd64 为 true）
const Supported = false

func retrieveV20Key(string) ([]byte, error) {
	return nil, fmt.Errorf("自动读取 Chrome App-Bound 主密钥仅支持 Windows amd64")
}
