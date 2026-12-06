// 每次运行独立的消息、回合与工具状态。

package agent

import (
	"bytes"
	"slices"

	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// runState 保存单次 Agent.Run 内部私有的可变运行状态，绝不挂在共享 Agent 或 ModelCaller 上。
type runState struct {
	model           string
	provider        string
	messages        []chat.Message
	tools           []chat.Tool
	seenToolCallIDs map[string]struct{}
	toolResults     []ToolCallRecord
	lastResponse    *chat.Response
	partialResponse *chat.Response
	modelCallCount  int
	toolCallCount   int
}

func newRunState(req chat.Request, tools []chat.Tool) *runState {
	seenIDs := make(map[string]struct{})
	for i := range req.Messages {
		msg := &req.Messages[i]
		if msg.Role != chat.RoleAssistant {
			continue
		}
		for bi := range msg.Content {
			block := &msg.Content[bi]
			if block.Type == chat.ContentToolCall && block.ToolCall != nil && block.ToolCall.ID != "" {
				seenIDs[block.ToolCall.ID] = struct{}{}
			}
		}
	}

	return &runState{
		model:           req.Model,
		provider:        req.Provider,
		messages:        cloneMessages(req.Messages),
		tools:           cloneTools(tools),
		seenToolCallIDs: seenIDs,
	}
}

func (s *runState) nextRequest() chat.Request {
	req := chat.Request{
		Model:    s.model,
		Provider: s.provider,
		Messages: cloneMessages(s.messages),
	}
	if len(s.tools) > 0 {
		req.Tools = cloneTools(s.tools)
	}
	return req
}

func (s *runState) buildResult(reason StopReason) RunResult {
	var lastResp *chat.Response
	if s.lastResponse != nil {
		copied := cloneResponse(*s.lastResponse)
		lastResp = &copied
	}
	var partialResp *chat.Response
	if s.partialResponse != nil {
		copied := cloneResponse(*s.partialResponse)
		partialResp = &copied
	}
	return RunResult{
		StopReason:      reason,
		LastResponse:    lastResp,
		PartialResponse: partialResp,
		Messages:        cloneMessages(s.messages),
		ToolResults:     cloneToolCallRecords(s.toolResults),
		ModelCallCount:  s.modelCallCount,
		ToolCallCount:   s.toolCallCount,
	}
}

func cloneToolCallRecord(rec ToolCallRecord) ToolCallRecord {
	out := rec
	out.Result.Content = cloneContentBlocks(rec.Result.Content)
	return out
}

func cloneToolCallRecords(records []ToolCallRecord) []ToolCallRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]ToolCallRecord, len(records))
	for i, rec := range records {
		out[i] = cloneToolCallRecord(rec)
	}
	return out
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneUsage(u *usage.Usage) *usage.Usage {
	if u == nil {
		return nil
	}
	return &usage.Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		TotalTokens:      cloneInt64Ptr(u.TotalTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheWriteTokens),
		ReasoningTokens:  cloneInt64Ptr(u.ReasoningTokens),
		GeneratedImages:  cloneInt64Ptr(u.GeneratedImages),
		Raw:              bytes.Clone(u.Raw),
	}
}

func cloneContentBlock(b chat.ContentBlock) chat.ContentBlock {
	out := b
	if b.ToolCall != nil {
		tcCopy := *b.ToolCall
		tcCopy.Arguments = bytes.Clone(b.ToolCall.Arguments)
		out.ToolCall = &tcCopy
	}
	return out
}

func cloneContentBlocks(blocks []chat.ContentBlock) []chat.ContentBlock {
	if blocks == nil {
		return nil
	}
	out := make([]chat.ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = cloneContentBlock(b)
	}
	return out
}

func cloneMessage(m chat.Message) chat.Message {
	out := m
	out.Content = cloneContentBlocks(m.Content)
	return out
}

func cloneTools(tools []chat.Tool) []chat.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]chat.Tool, len(tools))
	for i, tool := range tools {
		out[i] = cloneDeclaration(tool)
	}
	return out
}

func cloneMessages(msgs []chat.Message) []chat.Message {
	if msgs == nil {
		return nil
	}
	out := make([]chat.Message, len(msgs))
	for i, m := range msgs {
		out[i] = cloneMessage(m)
	}
	return out
}

func cloneResponse(r chat.Response) chat.Response {
	out := r
	if r.Message != nil {
		msgCopy := cloneMessage(*r.Message)
		out.Message = &msgCopy
	}
	out.Usage = cloneUsage(r.Usage)
	out.Diagnostics = slices.Clone(r.Diagnostics)
	return out
}

func hasPartialResponseData(r chat.Response) bool {
	return r.Message != nil ||
		r.Usage != nil ||
		r.ID != "" ||
		r.RequestID != "" ||
		r.Model != "" ||
		r.FinishReason != "" ||
		r.RawFinishReason != "" ||
		len(r.Diagnostics) > 0
}
