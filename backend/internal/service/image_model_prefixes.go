package service

import (
	"strings"
	"sync/atomic"
)

// imageModelExtraPrefixes 是内置生图模型前缀之外、由配置追加的前缀表。
//
// 生图识别散落在多个包级纯函数里（isOpenAIImageGenerationModel、
// isImageGenerationModel 等），这些调用点拿不到 *config.Config，因此这里用
// 进程级快照：服务构造时由 SetImageModelExtraPrefixes 写入一次。
var imageModelExtraPrefixes atomic.Value // []string

// SetImageModelExtraPrefixes 发布生图模型追加前缀。
// 传入空列表等价于清空，内置前缀始终生效。
func SetImageModelExtraPrefixes(prefixes []string) {
	cleaned := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		if prefix != "" {
			cleaned = append(cleaned, prefix)
		}
	}
	imageModelExtraPrefixes.Store(cleaned)
}

// imageModelMatchesExtraPrefixes 判断模型名是否命中配置追加的前缀。
// model 必须已转小写并去掉 models/ 前缀。
func imageModelMatchesExtraPrefixes(model string) bool {
	if model == "" {
		return false
	}
	value := imageModelExtraPrefixes.Load()
	if value == nil {
		return false
	}
	prefixes, _ := value.([]string)
	for _, prefix := range prefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}
