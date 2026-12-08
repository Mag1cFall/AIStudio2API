package app

import (
	"path/filepath"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
)

// logFileName 是日志目录中当前日志文件的名称
const logFileName = "aistudio2api.log"

// logOutput 把控制台日志写到标准错误与可开关的轮转日志文件
type logOutput struct {
	dir        string
	mu         sync.Mutex
	enabled    bool
	maxTotalMB int
	file       *lumberjack.Logger
}

// set 开启或关闭日志文件；单文件按 config.LogFileMB 轮转，目录总量超过 maxTotalMB 时删除最旧的文件
func (output *logOutput) set(enabled bool, maxTotalMB int) error {
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.enabled == enabled && (!enabled || output.maxTotalMB == maxTotalMB) && (output.file != nil) == enabled {
		return nil
	}
	if output.file != nil {
		if err := output.file.Close(); err != nil {
			return err
		}
		output.file = nil
	}
	output.enabled = enabled
	output.maxTotalMB = maxTotalMB
	if !enabled {
		return nil
	}
	output.file = &lumberjack.Logger{
		Filename:   filepath.Join(output.dir, logFileName),
		MaxSize:    config.LogFileMB,
		MaxBackups: maxTotalMB/config.LogFileMB - 1,
		LocalTime:  true,
		Compress:   true,
	}
	return nil
}

// Write 把一条日志按系统语言写到标准错误，按原文写到日志文件
func (output *logOutput) Write(data []byte) (int, error) {
	i18n.Stderr.Write(data)
	output.mu.Lock()
	defer output.mu.Unlock()
	if output.file != nil {
		return output.file.Write(data)
	}
	return len(data), nil
}
