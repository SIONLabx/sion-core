// 采样、输出限制、工具选择与兼容策略。

package chat

import (
	"errors"
	"fmt"
)

// ToolChoiceMode 表示模型选择工具的策略模式。
type ToolChoiceMode string

const (
	ToolChoiceAuto     ToolChoiceMode = "auto"     // 允许模型自行决定生成文本或调用一个或多个工具
	ToolChoiceNone     ToolChoiceMode = "none"     // 明确禁止模型调用任何工具
	ToolChoiceRequired ToolChoiceMode = "required" // 要求模型必须至少调用一个工具
	ToolChoiceNamed    ToolChoiceMode = "tool"     // 强制模型调用 ToolName 指定的具体工具
)

// ToolChoice 表示协议中立的工具调用选择意图。
// 零值 ToolChoice{}（Mode 与 ToolName 均为空）表示“未指定”，序列化到协议请求时省略 tool_choice 字段。
type ToolChoice struct {
	Mode     ToolChoiceMode `json:"mode,omitempty"`
	ToolName string         `json:"tool_name,omitempty"`
}

// AutoToolChoice 返回允许模型自行决定是否调用工具的选择策略。
func AutoToolChoice() ToolChoice {
	return ToolChoice{Mode: ToolChoiceAuto}
}

// NoneToolChoice 返回明确禁止模型调用任何工具的选择策略。
func NoneToolChoice() ToolChoice {
	return ToolChoice{Mode: ToolChoiceNone}
}

// RequiredToolChoice 返回要求模型必须至少调用一个工具的选择策略。
func RequiredToolChoice() ToolChoice {
	return ToolChoice{Mode: ToolChoiceRequired}
}

// NamedToolChoice 返回强制模型调用指定名称工具的选择策略。
func NamedToolChoice(name string) ToolChoice {
	return ToolChoice{
		Mode:     ToolChoiceNamed,
		ToolName: name,
	}
}

// IsZero 判断 ToolChoice 是否处于“未指定”零值状态。
func (tc ToolChoice) IsZero() bool {
	return tc.Mode == "" && tc.ToolName == ""
}

// Validate 校验单字段 ToolChoice 内部结构自洽性；与 Request.Tools 的存在性交叉检查由 Request.Validate 完成。
func (tc ToolChoice) Validate() error {
	if tc.IsZero() {
		return nil
	}
	switch tc.Mode {
	case ToolChoiceAuto, ToolChoiceNone, ToolChoiceRequired:
		if tc.ToolName != "" {
			return fmt.Errorf("tool_name must be empty when tool_choice mode is %q", tc.Mode)
		}
		return nil
	case ToolChoiceNamed:
		if err := validateToolName(tc.ToolName); err != nil {
			return fmt.Errorf("tool_name: %w", err)
		}
		return nil
	default:
		if tc.Mode == "" {
			return errors.New("tool_choice mode is required when tool_name is set")
		}
		return fmt.Errorf("invalid tool_choice mode %q", tc.Mode)
	}
}
