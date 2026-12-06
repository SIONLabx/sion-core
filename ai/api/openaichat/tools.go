// OpenAI Chat Completions 的工具 Schema、选择与约束支持。

package openaichat

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

// wireTool 表示发往 Chat Completions 端点的单个原生函数工具声明。
type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

// wireToolFunction 表示函数工具的名称、描述、无损保留的原始 JSON Schema 与可选 strict 标志。
type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}

// wireNamedToolChoice 表示强制调用指定函数工具时的原生 tool_choice 对象。
type wireNamedToolChoice struct {
	Type     string                `json:"type"`
	Function wireNamedToolFunction `json:"function"`
}

type wireNamedToolFunction struct {
	Name string `json:"name"`
}

// convertTools 将统一工具声明转换为 Chat Completions 原生 tools 数组，并按网关兼容配置处理 Strict 意图。
func convertTools(tools []chat.Tool, supportsStrictTools *bool) ([]wireTool, aierr.Kind, string) {
	if len(tools) == 0 {
		return nil, "", ""
	}

	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		var strictPtr *bool
		if t.Strict != nil {
			if supportsStrictTools != nil && !*supportsStrictTools {
				if *t.Strict {
					return nil, aierr.KindUnsupported, fmt.Sprintf(
						"tool %q requests strict schema validation, which is not supported by target gateway",
						t.Name,
					)
				}
				// 目标网关已知不支持 strict 字段且调用方意图为非严格模式时，省略该字段避免未知字段 400。
			} else {
				strictPtr = cloneBoolPtr(t.Strict)
			}
		}

		out = append(out, wireTool{
			Type: "function",
			Function: wireToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  bytes.Clone(bytes.TrimSpace(t.Parameters)),
				Strict:      strictPtr,
			},
		})
	}
	return out, "", ""
}

// convertToolChoice 将协议中立的 ToolChoice 映射为 Chat Completions 原生 tool_choice 值。
// 未指定时返回 nil，使 wireRequest 通过 omitempty 完全省略 tool_choice 字段。
func convertToolChoice(tc chat.ToolChoice) (any, aierr.Kind, string) {
	if tc.IsZero() {
		return nil, "", ""
	}
	switch tc.Mode {
	case chat.ToolChoiceAuto:
		return "auto", "", ""
	case chat.ToolChoiceNone:
		return "none", "", ""
	case chat.ToolChoiceRequired:
		return "required", "", ""
	case chat.ToolChoiceNamed:
		return wireNamedToolChoice{
			Type:     "function",
			Function: wireNamedToolFunction{Name: tc.ToolName},
		}, "", ""
	default:
		return nil, aierr.KindValidation, fmt.Sprintf("unsupported tool_choice mode %q", tc.Mode)
	}
}
