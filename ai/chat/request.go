// 模型 ID、入口选择、消息、工具与参数。

package chat

import (
	"errors"
	"fmt"
	"strings"
)

type Request struct {
	Model      string     `json:"model"`                // 模型 ID，非空
	Provider   string     `json:"provider,omitempty"`   // 本地配置的入口标识
	Messages   []Message  `json:"messages"`             // 对话消息历史，至少一条
	Tools      []Tool     `json:"tools,omitempty"`      // 可选工具声明列表，同一请求内名称唯一
	ToolChoice ToolChoice `json:"tool_choice,omitzero"` // 工具选择策略；零值表示未指定
}

// Validate 验证请求体字段合法性及工具声明与工具选择的一致性。
func (r *Request) Validate() error {
	if r == nil {
		return errors.New("request is nil")
	}

	var errs []error
	if strings.TrimSpace(r.Model) == "" {
		errs = append(errs, fmt.Errorf("model is required"))
	}
	if len(r.Messages) == 0 {
		errs = append(errs, fmt.Errorf("messages are required"))
	}
	for i, msg := range r.Messages {
		if err := msg.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("messages[%d]: %w", i, err))
		}
	}

	seenTools := make(map[string]int, len(r.Tools))
	for i := range r.Tools {
		tool := &r.Tools[i]
		if err := tool.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("tools[%d]: %w", i, err))
		}
		if validateToolName(tool.Name) == nil {
			if firstIdx, dup := seenTools[tool.Name]; dup {
				errs = append(errs, fmt.Errorf("tools[%d]: duplicate tool name %q (already declared at tools[%d])", i, tool.Name, firstIdx))
			} else {
				seenTools[tool.Name] = i
			}
		}
	}

	if err := r.ToolChoice.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("tool_choice: %w", err))
	} else if !r.ToolChoice.IsZero() {
		if len(r.Tools) == 0 {
			errs = append(errs, errors.New("tool_choice requires at least one tool in tools"))
		} else if r.ToolChoice.Mode == ToolChoiceNamed {
			if _, ok := seenTools[r.ToolChoice.ToolName]; !ok {
				errs = append(errs, fmt.Errorf("tool_choice references undeclared tool %q", r.ToolChoice.ToolName))
			}
		}
	}

	return errors.Join(errs...)
}
