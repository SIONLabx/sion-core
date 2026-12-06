// 定义消息角色与消息结构。

package chat

import (
	"errors"
	"fmt"
)

// Role 表示消息的角色。
type Role string

// 角色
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

// Message 表示一条消息，包含角色和有序的内容块。
type Message struct {
	Role    Role           // 消息角色，如用户或模型。
	Content []ContentBlock // 按顺序保存这条消息的内容块。
}

// Validate 验证消息合法性。
func (m *Message) Validate() error {
	var isEmpty = true
	var errs []error
	if !isValidRole(m.Role) {
		errs = append(errs, fmt.Errorf("invalid role: %s", m.Role))
	}
	for idx, content := range m.Content {
		if content.Text != "" {
			isEmpty = false
		}
		if err := content.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("message(role=%s).content[%d]: %w", m.Role, idx, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if len(m.Content) == 0 || isEmpty {
		return fmt.Errorf("message(role=%s) is empty", m.Role)
	}
	return nil
}

func NewMessage(role Role, content ...ContentBlock) (Message, error) {
	msg := Message{
		Role:    role,
		Content: append([]ContentBlock{}, content...),
	}
	if err := msg.Validate(); err != nil {
		return Message{}, err
	}
	return msg, nil
}
