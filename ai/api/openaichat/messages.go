// OpenAI Chat Completions 的角色、图文、工具历史与状态重放。

package openaichat

import (
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

// wireMessage 表示发往 Chat Completions 端点的单条原生消息。
// Content 在单文本块时为 string，多内容块时为 []wireContentPart。
type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// wireContentPart 表示多块消息中 content 数组里的单个原生内容块。
type wireContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// mapRole 将 SDK 统一角色映射为 Chat Completions 原生角色名，并拦截当前阶段尚未支持的 RoleTool 与非法角色。
func mapRole(role chat.Role) (string, aierr.Kind, string) {
	switch role {
	case chat.RoleSystem, chat.RoleUser, chat.RoleAssistant:
		return string(role), "", ""
	case chat.RoleTool:
		return "", aierr.KindUnsupported, "tool message role is not supported yet"
	default:
		return "", aierr.KindValidation, fmt.Sprintf("invalid message role %q", role)
	}
}

// convertContent 将单条消息的内容块转换为原生 content：单块编码为字符串，多块编码为保留边界与空白的块数组。
func convertContent(blocks []chat.ContentBlock) (any, aierr.Kind, string) {
	if len(blocks) == 0 {
		return nil, aierr.KindValidation, "content must not be empty"
	}
	for i, block := range blocks {
		switch {
		case block.Type == "":
			return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: content block type is required", i)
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
		content, kind, reason := convertContent(msg.Content)
		if kind != "" {
			return nil, kind, fmt.Sprintf("messages[%d]: %s", i, reason)
		}
		out = append(out, wireMessage{
			Role:    role,
			Content: content,
		})
	}
	return out, "", ""
}
