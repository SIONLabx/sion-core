// OpenAI Chat Completions 的角色、图文、工具历史与状态重放。

package openaichat

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

// wireMessage 表示发往 Chat Completions 端点的单条原生消息。
// Content 使用 any 加 omitempty：
//   - 当接口值为 nil（例如仅含 tool_calls 且无文本的 assistant 消息）时省略 "content" 字段；
//   - 当接口值为非 nil 字符串（包括空串 "" 的 tool 结果消息）时正常序列化出 "content": "..."。
type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// wireContentPart 表示多块消息中 content 数组里的单个原生内容块。
type wireContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// wireToolCall 表示 assistant 消息中 tool_calls 数组内的单个原生函数工具调用。
type wireToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function wireToolCallFunction `json:"function"`
}

// wireToolCallFunction 表示原生函数工具调用的名称与 JSON 字符串参数。
type wireToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// mapRole 将 SDK 统一角色映射为 Chat Completions 原生角色名。
func mapRole(role chat.Role) (string, aierr.Kind, string) {
	switch role {
	case chat.RoleSystem, chat.RoleUser, chat.RoleAssistant, chat.RoleTool:
		return string(role), "", ""
	default:
		return "", aierr.KindValidation, fmt.Sprintf("invalid message role %q", role)
	}
}

// convertTextBlocks 将纯文本内容块列表转换为原生 content：单块编码为字符串，多块编码为保留边界与空白的块数组。
func convertTextBlocks(blocks []chat.ContentBlock) (any, aierr.Kind, string) {
	if len(blocks) == 0 {
		return nil, aierr.KindValidation, "content must not be empty"
	}
	for i, block := range blocks {
		switch {
		case block.Type == "":
			return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: content block type is required", i)
		case block.Type == chat.ContentToolCall:
			return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: tool_call content block is only allowed in assistant messages", i)
		case block.Type != chat.ContentText:
			return nil, aierr.KindUnsupported, fmt.Sprintf("content[%d]: content block type %q is not supported yet", i, block.Type)
		}
	}
	if len(blocks) == 1 {
		return blocks[0].Text, "", ""
	}
	parts := make([]wireContentPart, len(blocks))
	for i, block := range blocks {
		parts[i] = wireContentPart{
			Type: "text",
			Text: block.Text,
		}
	}
	return parts, "", ""
}

// convertAssistantMessage 将 Assistant 消息转换为原生格式，支持纯文本、纯工具调用以及“文本 + 多个工具调用”混合历史。
func convertAssistantMessage(msg chat.Message) (wireMessage, aierr.Kind, string) {
	if len(msg.Content) == 0 {
		return wireMessage{}, aierr.KindValidation, "content must not be empty"
	}

	hasToolCall := false
	for _, block := range msg.Content {
		if block.Type == chat.ContentToolCall {
			hasToolCall = true
			break
		}
	}
	if !hasToolCall {
		content, kind, reason := convertTextBlocks(msg.Content)
		if kind != "" {
			return wireMessage{}, kind, reason
		}
		return wireMessage{
			Role:    string(chat.RoleAssistant),
			Content: content,
		}, "", ""
	}

	var (
		textBuf         strings.Builder
		hasNonEmptyText bool
		toolCalls       = make([]wireToolCall, 0, len(msg.Content))
	)

	for i, block := range msg.Content {
		switch block.Type {
		case "":
			return wireMessage{}, aierr.KindValidation, fmt.Sprintf("content[%d]: content block type is required", i)
		case chat.ContentText:
			if block.ToolCall != nil {
				return wireMessage{}, aierr.KindValidation, fmt.Sprintf("content[%d]: text content block must not carry tool_call", i)
			}
			if block.Text != "" {
				hasNonEmptyText = true
				textBuf.WriteString(block.Text)
			}
		case chat.ContentToolCall:
			if err := block.Validate(); err != nil {
				return wireMessage{}, aierr.KindValidation, fmt.Sprintf("content[%d]: %v", i, err)
			}
			tc := block.ToolCall
			argsStr := tc.RawArguments
			if tc.ArgumentsError == "" {
				argsStr = string(bytes.TrimSpace(tc.Arguments))
			}
			toolCalls = append(toolCalls, wireToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: wireToolCallFunction{
					Name:      tc.Name,
					Arguments: argsStr,
				},
			})
		default:
			return wireMessage{}, aierr.KindUnsupported, fmt.Sprintf("content[%d]: content block type %q is not supported yet", i, block.Type)
		}
	}

	var content any
	if hasNonEmptyText {
		content = textBuf.String()
	}

	return wireMessage{
		Role:      string(chat.RoleAssistant),
		Content:   content,
		ToolCalls: toolCalls,
	}, "", ""
}

// convertToolMessage 将 RoleTool 结果消息转换为 Chat Completions 原生 tool 消息。
// 原生 tool 消息无独立的布尔 is_error 字段，错误描述由 Content 文本承载。
func convertToolMessage(msg chat.Message) (wireMessage, aierr.Kind, string) {
	if strings.TrimSpace(msg.ToolCallID) == "" {
		return wireMessage{}, aierr.KindValidation, "tool_call_id is required on tool message"
	}
	content, kind, reason := convertTextBlocks(msg.Content)
	if kind != "" {
		return wireMessage{}, kind, reason
	}
	return wireMessage{
		Role:       string(chat.RoleTool),
		Content:    content,
		ToolCallID: msg.ToolCallID,
	}, "", ""
}

// convertMessages 按原始顺序将统一消息历史转换为 Chat Completions 原生 messages 列表，出错时附带消息下标。
func convertMessages(msgs []chat.Message) ([]wireMessage, aierr.Kind, string) {
	if len(msgs) == 0 {
		return nil, aierr.KindValidation, "messages are required"
	}
	out := make([]wireMessage, 0, len(msgs))
	for i, msg := range msgs {
		role, kind, reason := mapRole(msg.Role)
		if kind != "" {
			return nil, kind, fmt.Sprintf("messages[%d]: %s", i, reason)
		}

		switch msg.Role {
		case chat.RoleAssistant:
			wireMsg, kind, reason := convertAssistantMessage(msg)
			if kind != "" {
				return nil, kind, fmt.Sprintf("messages[%d]: %s", i, reason)
			}
			out = append(out, wireMsg)
		case chat.RoleTool:
			wireMsg, kind, reason := convertToolMessage(msg)
			if kind != "" {
				return nil, kind, fmt.Sprintf("messages[%d]: %s", i, reason)
			}
			out = append(out, wireMsg)
		default:
			content, kind, reason := convertTextBlocks(msg.Content)
			if kind != "" {
				return nil, kind, fmt.Sprintf("messages[%d]: %s", i, reason)
			}
			out = append(out, wireMessage{
				Role:    role,
				Content: content,
			})
		}
	}
	return out, "", ""
}
