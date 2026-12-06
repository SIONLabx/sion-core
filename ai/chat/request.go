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

// Validate 验证请求体字段合法性、对话工具历史配对完整性，以及工具声明与工具选择的一致性。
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

	messagesValid := true
	for i := range r.Messages {
		if err := r.Messages[i].Validate(); err != nil {
			messagesValid = false
			errs = append(errs, fmt.Errorf("messages[%d]: %w", i, err))
		}
	}
	if messagesValid && len(r.Messages) > 0 {
		errs = append(errs, validateToolHistory(r.Messages)...)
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

func formatUnresolvedToolCallIDs(order []string, pending map[string]struct{}) string {
	remaining := make([]string, 0, len(pending))
	for _, id := range order {
		if _, ok := pending[id]; ok {
			remaining = append(remaining, id)
		}
	}
	return strings.Join(remaining, ", ")
}

// validateToolHistory 校验多轮消息中 Assistant 工具调用与紧随其后的 RoleTool 结果之间的严格一一配对关系：
// 1. 拦截全局或同轮重复的 ToolCall.ID；
// 2. 拦截无前置 Assistant 工具调用的孤立 RoleTool 消息、未知 ToolCallID 与同一调用的重复结果；
// 3. 拦截未在下一条非 RoleTool 消息前或历史末尾前补齐结果的悬空工具调用。
func validateToolHistory(msgs []Message) []error {
	var (
		errs           []error
		allCallIDs     = make(map[string]int)
		pendingTurnIdx = -1
		pendingOrder   []string
		pendingIDs     map[string]struct{}
		answeredIDs    map[string]struct{}
	)

	for i := range msgs {
		msg := &msgs[i]
		if msg.Role == RoleTool {
			if pendingTurnIdx == -1 {
				errs = append(errs, fmt.Errorf("messages[%d]: orphan tool result for tool_call_id %q without preceding assistant tool call", i, msg.ToolCallID))
				continue
			}
			if _, dup := answeredIDs[msg.ToolCallID]; dup {
				errs = append(errs, fmt.Errorf("messages[%d]: duplicate tool result for tool_call_id %q", i, msg.ToolCallID))
				continue
			}
			if _, ok := pendingIDs[msg.ToolCallID]; !ok {
				errs = append(errs, fmt.Errorf("messages[%d]: tool result tool_call_id %q does not match any tool call in messages[%d]", i, msg.ToolCallID, pendingTurnIdx))
				continue
			}
			delete(pendingIDs, msg.ToolCallID)
			answeredIDs[msg.ToolCallID] = struct{}{}
			continue
		}

		if pendingTurnIdx != -1 {
			if len(pendingIDs) > 0 {
				errs = append(errs, fmt.Errorf(
					"messages[%d]: assistant tool calls from messages[%d] missing tool results before %s message (unresolved: %s)",
					i, pendingTurnIdx, msg.Role, formatUnresolvedToolCallIDs(pendingOrder, pendingIDs),
				))
			}
			pendingTurnIdx = -1
			pendingOrder = nil
			pendingIDs = nil
			answeredIDs = nil
		}

		if msg.Role != RoleAssistant {
			continue
		}

		var turnOrder []string
		var turnPending map[string]struct{}
		for bi := range msg.Content {
			block := &msg.Content[bi]
			if block.Type != ContentToolCall || block.ToolCall == nil {
				continue
			}
			callID := block.ToolCall.ID
			if firstMsgIdx, dup := allCallIDs[callID]; dup {
				errs = append(errs, fmt.Errorf(
					"messages[%d].content[%d]: duplicate tool_call id %q (already used in messages[%d])",
					i, bi, callID, firstMsgIdx,
				))
				continue
			}
			allCallIDs[callID] = i
			if turnPending == nil {
				turnPending = make(map[string]struct{})
			}
			turnPending[callID] = struct{}{}
			turnOrder = append(turnOrder, callID)
		}

		if len(turnPending) > 0 {
			pendingTurnIdx = i
			pendingOrder = turnOrder
			pendingIDs = turnPending
			answeredIDs = make(map[string]struct{}, len(turnPending))
		}
	}

	if pendingTurnIdx != -1 && len(pendingIDs) > 0 {
		errs = append(errs, fmt.Errorf(
			"messages[%d]: assistant tool calls missing tool results (unresolved: %s)",
			pendingTurnIdx, formatUnresolvedToolCallIDs(pendingOrder, pendingIDs),
		))
	}

	return errs
}
