// Anthropic Messages 的角色、图文、工具历史与状态重放。

package anthropic

import (
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

// wireMessage 表示发往 Anthropic Messages 端点的单条对话消息（仅允许 user 与 assistant）。
type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// wireTextBlock 表示顶层 system 数组或消息 content 数组中的单个原生文本块。
type wireTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// convertTextBlocks 校验并转换一组纯文本内容块：跳过纯空串块后，单块编码为字符串，多块编码为保留顺序与边界的块数组。
func convertTextBlocks(blocks []chat.ContentBlock, allowToolCall bool) ([]wireTextBlock, aierr.Kind, string) {
	if len(blocks) == 0 {
		return nil, aierr.KindValidation, "content must not be empty"
	}
	out := make([]wireTextBlock, 0, len(blocks))
	for i, block := range blocks {
		switch {
		case block.Type == "":
			return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: content block type is required", i)
		case block.Type == chat.ContentToolCall:
			if !allowToolCall {
				return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: tool_call content block is only allowed in assistant messages", i)
			}
			return nil, aierr.KindUnsupported, fmt.Sprintf("content[%d]: tool_call content block is not supported yet in anthropic-messages", i)
		case block.Type != chat.ContentText:
			return nil, aierr.KindUnsupported, fmt.Sprintf("content[%d]: content block type %q is not supported yet in anthropic-messages", i, block.Type)
		case block.ToolCall != nil:
			return nil, aierr.KindValidation, fmt.Sprintf("content[%d]: text content block must not carry tool_call", i)
		}
		if block.Text == "" {
			continue
		}
		out = append(out, wireTextBlock{
			Type: "text",
			Text: block.Text,
		})
	}
	if len(out) == 0 {
		return nil, aierr.KindValidation, "content must contain at least one non-empty text block"
	}
	return out, "", ""
}

// convertMessages 将统一消息序列拆分为顶层 system 与 user/assistant 交替的原生 messages 列表。
// 仅接受位于对话最前方的 RoleSystem 文本消息；中途出现的 RoleSystem 明确返回 KindUnsupported。
func convertMessages(msgs []chat.Message) (any, []wireMessage, aierr.Kind, string) {
	if len(msgs) == 0 {
		return nil, nil, aierr.KindValidation, "messages must not be empty"
	}

	var sysBlocks []wireTextBlock
	idx := 0
	for idx < len(msgs) && msgs[idx].Role == chat.RoleSystem {
		blocks, kind, reason := convertTextBlocks(msgs[idx].Content, false)
		if kind != "" {
			return nil, nil, kind, fmt.Sprintf("messages[%d].%s", idx, reason)
		}
		sysBlocks = append(sysBlocks, blocks...)
		idx++
	}

	var wireSystem any
	switch len(sysBlocks) {
	case 0:
		wireSystem = nil
	case 1:
		wireSystem = sysBlocks[0].Text
	default:
		wireSystem = sysBlocks
	}

	conv := msgs[idx:]
	if len(conv) == 0 {
		return nil, nil, aierr.KindValidation, "anthropic-messages requires at least one non-system message"
	}

	wireMsgs := make([]wireMessage, 0, len(conv))
	for relIdx, msg := range conv {
		absIdx := idx + relIdx
		switch msg.Role {
		case chat.RoleSystem:
			return nil, nil, aierr.KindUnsupported, fmt.Sprintf("messages[%d]: mid-conversation system message is not supported by anthropic-messages", absIdx)
		case chat.RoleTool:
			return nil, nil, aierr.KindUnsupported, fmt.Sprintf("messages[%d]: tool result message is not supported yet in anthropic-messages", absIdx)
		case chat.RoleUser, chat.RoleAssistant:
		default:
			return nil, nil, aierr.KindValidation, fmt.Sprintf("messages[%d]: invalid message role %q", absIdx, msg.Role)
		}

		if relIdx == 0 && msg.Role != chat.RoleUser {
			return nil, nil, aierr.KindValidation, fmt.Sprintf("messages[%d]: first non-system message in anthropic-messages must have user role, got %q", absIdx, msg.Role)
		}
		if relIdx > 0 && msg.Role == conv[relIdx-1].Role {
			return nil, nil, aierr.KindValidation, fmt.Sprintf("messages[%d]: consecutive %q messages are not allowed in anthropic-messages", absIdx, msg.Role)
		}

		blocks, kind, reason := convertTextBlocks(msg.Content, msg.Role == chat.RoleAssistant)
		if kind != "" {
			return nil, nil, kind, fmt.Sprintf("messages[%d].%s", absIdx, reason)
		}

		var content any = blocks
		if len(blocks) == 1 {
			content = blocks[0].Text
		}
		wireMsgs = append(wireMsgs, wireMessage{
			Role:    string(msg.Role),
			Content: content,
		})
	}

	return wireSystem, wireMsgs, "", ""
}
