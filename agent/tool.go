// chat.Tool 声明与执行函数绑定。

package agent

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// ToolHandler 是调用方提供的工具业务执行函数。
// arguments 保证已通过完整性检查与注册时的 JSON Schema 校验，且为独立深拷贝字节切片。
type ToolHandler func(ctx context.Context, toolCallID string, arguments json.RawMessage) (ToolResult, error)

// Tool 将模型可见的工具声明与本地可执行函数绑定在一起。
// 只有 Declaration 会进入发给模型的请求；Handler 留在 Runtime 内。
type Tool struct {
	Declaration chat.Tool
	Handler     ToolHandler
}

// ToolResult 表示一次工具执行产生的结果。
// Content 与 IsError 可以回给模型；Details 只留给调用方、日志或界面，不进入对话历史；
// Usage 仅在工具内部另行发起模型或图片生成调用时由工具显式上报，独立汇总且不进入历史或主循环用量。
type ToolResult struct {
	Content []chat.ContentBlock
	IsError bool
	Details any
	Usage   *usage.Usage
}

// TextToolResult 构造一条正常的单文本块工具结果。
func TextToolResult(text string) ToolResult {
	return ToolResult{
		Content: []chat.ContentBlock{{
			Type: chat.ContentText,
			Text: text,
		}},
	}
}

// ErrorToolResult 构造一条明确标记失败的单文本块工具结果。
func ErrorToolResult(text string) ToolResult {
	return ToolResult{
		Content: []chat.ContentBlock{{
			Type: chat.ContentText,
			Text: text,
		}},
		IsError: true,
	}
}

// ToChatMessage 将工具结果转换为关联指定 toolCallID 的 RoleTool 消息。
// 转换结果只保留 ToolCallID、Content 与 IsError，Details 不会写入消息。
func (r ToolResult) ToChatMessage(toolCallID string) (chat.Message, error) {
	content := r.Content
	if len(content) == 0 {
		content = []chat.ContentBlock{{Type: chat.ContentText}}
	}
	return chat.NewToolResultMessage(chat.ToolResult{
		ToolCallID: toolCallID,
		Content:    content,
		IsError:    r.IsError,
	})
}

func cloneDeclaration(tool chat.Tool) chat.Tool {
	cloned := tool
	cloned.Parameters = bytes.Clone(tool.Parameters)
	if tool.Strict != nil {
		strict := *tool.Strict
		cloned.Strict = &strict
	}
	return cloned
}
