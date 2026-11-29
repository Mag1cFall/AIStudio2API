package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// modelVisibility 是公开 API 中提供哪些模型的设置
type modelVisibility struct {
	// buildChatModels 表示提供 Build 对话模型（-build）
	buildChatModels bool
	// hidden 是不在公开 API 中提供的目录模型 ID
	hidden map[string]bool
}

// modelVisibilityOf 返回 cfg 中公开 API 提供哪些模型的设置
func modelVisibilityOf(cfg config.Config) *modelVisibility {
	hidden := make(map[string]bool)
	for _, id := range config.ModelList(cfg.HideModels) {
		hidden[id] = true
	}
	return &modelVisibility{buildChatModels: cfg.BuildChatModels, hidden: hidden}
}

// currentVisibility 返回之后的请求使用的模型可见性设置
func (service *trackedService) currentVisibility() modelVisibility {
	if visibility := service.visibility.Load(); visibility != nil {
		return *visibility
	}
	return modelVisibility{}
}

// visibleModels 去掉不在公开 API 中提供的模型：隐藏名单中的目录模型，Build 对话模型关闭时的 -build 模型
func (service *trackedService) visibleModels(models []aistudio.Model) []aistudio.Model {
	visibility := service.currentVisibility()
	return slices.DeleteFunc(models, func(model aistudio.Model) bool {
		return visibility.hidden[model.ID] || !visibility.buildChatModels && aistudio.IsAssistantModelID(model.ID)
	})
}

// modelUnavailable 返回已换算到目录 ID 的请求模型 model 因设置不在公开 API 中提供时的错误，可用时返回 nil
func (service *trackedService) modelUnavailable(model string) error {
	visibility := service.currentVisibility()
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	switch {
	case !visibility.buildChatModels && aistudio.IsAssistantModelID(model):
		return &modelHiddenError{model: model, build: true}
	case visibility.hidden[model]:
		return &modelHiddenError{model: model}
	}
	return nil
}

// modelHiddenError 是请求的模型已在设置中设为不在公开 API 中提供的错误，按模型不存在返回
type modelHiddenError struct {
	model string
	// build 表示模型是 Build 对话模型且 Build 对话模型已关闭
	build bool
}

func (err *modelHiddenError) Error() string {
	if err.build {
		return fmt.Sprintf("Build 对话模型 %s 已在设置中关闭", err.model)
	}
	return fmt.Sprintf("模型 %s 已在设置中隐藏", err.model)
}

// Is 让 errors.Is 把它视为 aistudio.ErrModelNotFound
func (err *modelHiddenError) Is(target error) bool {
	return target == aistudio.ErrModelNotFound
}
