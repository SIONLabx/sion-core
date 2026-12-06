// 消息构造、历史、工具结果与重放信息。

package chat

import (
	"errors"
	"fmt"
)

// Role 表示消息的角色。
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
	RoleTool      Role = "tool"
)

// isValidRole 判断角色是否属于统一消息允许的角色枚举（纯函数无全局可变状态）。
func isValidRole(r Role) bool {
	switch r {
	case RoleUser, RoleAssistant, RoleSystem, RoleTool:
		return true
	default:
		return false
	}
}

// ToolResult 表示调用方针对某次 ToolCall 回传的执行结果。
type ToolResult struct {
	ToolCallID string         `json:"tool_call_id"`       // 对应 Assistant 消息中 ToolCall.ID
	Content    []ContentBlock `json:"content"`            // 工具输出内容块（当前支持文本块，允许空字符串输出）
	IsError    bool           `json:"is_error,omitempty"` // 标记该工具执行结果是否为错误
}

// Message 表示一条消息，包含角色、有序内容块以及工具结果关联元信息。
type Message struct {
	Role       Role           `json:"role"`                   // 消息角色
	Content    []ContentBlock `json:"content"`                // 按顺序保存的内容块列表
	ToolCallID string         `json:"tool_call_id,omitempty"` // 仅 RoleTool 使用：关联的 ToolCall.ID
	IsError    bool           `json:"is_error,omitempty"`     // 仅 RoleTool 使用：标记工具结果是否为错误
}

// Validate 验证消息角色、专属元信息与内容块组合的合法性。
func (m *Message) Validate() error {
	if m == nil {
		return errors.New("message is nil")
	}

	var (
		hasSubstantiveContent bool
		errs                  []error
	)

	roleValid := isValidRole(m.Role)
	if !roleValid {
		errs = append(errs, fmt.Errorf("invalid role: %s", m.Role))
	} else {
		if m.Role == RoleTool {
			if err := validateToolCallID(m.ToolCallID); err != nil {
				errs = append(errs, fmt.Errorf("message(role=tool): %w", err))
			}
		} else {
			if m.ToolCallID != "" {
				errs = append(errs, fmt.Errorf("message(role=%s): tool_call_id is only allowed on tool messages", m.Role))
			}
			if m.IsError {
				errs = append(errs, fmt.Errorf("message(role=%s): is_error is only allowed on tool messages", m.Role))
			}
		}
	}

	for idx := range m.Content {
		block := &m.Content[idx]
		if err := block.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("message(role=%s).content[%d]: %w", m.Role, idx, err))
			continue
		}
		if !roleValid {
			continue
		}

		switch m.Role {
		case RoleSystem, RoleUser:
			if block.Type != ContentText {
				errs = append(errs, fmt.Errorf("message(role=%s).content[%d]: content type %q is not allowed for role %q", m.Role, idx, block.Type, m.Role))
				continue
			}
			if block.Text != "" {
				hasSubstantiveContent = true
			}
		case RoleAssistant:
			if block.Type != ContentText && block.Type != ContentToolCall {
				errs = append(errs, fmt.Errorf("message(role=%s).content[%d]: content type %q is not allowed for role %q", m.Role, idx, block.Type, m.Role))
				continue
			}
			if (block.Type == ContentText && block.Text != "") || block.Type == ContentToolCall {
				hasSubstantiveContent = true
			}
		case RoleTool:
			if block.Type != ContentText {
				errs = append(errs, fmt.Errorf("message(role=%s).content[%d]: content type %q is not allowed for role %q", m.Role, idx, block.Type, m.Role))
				continue
			}
			// 工具执行成功但标准输出为空串 "" 属于合法结果载荷
			hasSubstantiveContent = true
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if len(m.Content) == 0 || !hasSubstantiveContent {
		return fmt.Errorf("message(role=%s) is empty", m.Role)
	}
	return nil
}

// NewMessage 构造并校验一条非工具结果消息（如 System / User / Assistant），深拷贝内容块切片以隔离外部修改。
func NewMessage(role Role, content ...ContentBlock) (Message, error) {
	msg := Message{
		Role:    role,
		Content: cloneContentBlocks(content),
	}
	if err := msg.Validate(); err != nil {
		return Message{}, err
	}
	return msg, nil
}

// NewToolResultMessage 根据 ToolResult 构造并校验一条 RoleTool 消息，深拷贝内容块以隔离外部修改。
func NewToolResultMessage(res ToolResult) (Message, error) {
	msg := Message{
		Role:       RoleTool,
		ToolCallID: res.ToolCallID,
		IsError:    res.IsError,
		Content:    cloneContentBlocks(res.Content),
	}
	if err := msg.Validate(); err != nil {
		return Message{}, err
	}
	return msg, nil
}

// NewToolResultTextMessage 构造并校验一条包含单个文本结果块（允许空字符串 ""）的 RoleTool 消息。
func NewToolResultTextMessage(toolCallID, text string, isError bool) (Message, error) {
	block, err := NewContentBlock(ContentText, text)
	if err != nil {
		return Message{}, err
	}
	return NewToolResultMessage(ToolResult{
		ToolCallID: toolCallID,
		Content:    []ContentBlock{block},
		IsError:    isError,
	})
}
