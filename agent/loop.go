// 模型 → 工具 → 模型循环及终止判断。

package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

func (a *Agent) executorOrEmpty() *Executor {
	if a.executor != nil {
		return a.executor
	}
	return &Executor{}
}

// runLoop 执行顺序的“模型 → 工具 → 模型”循环，在明确预算、取消与完整性边界处停止。
func (a *Agent) runLoop(
	ctx context.Context,
	state *runState,
	opts resolvedRunOptions,
	origReq chat.Request,
) (RunResult, error) {
	const op = "agent.Agent.Run"
	exec := a.executorOrEmpty()

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return state.buildResult(classifyContextError(ctxErr)), ctxErr
		}
		if state.modelCallCount >= opts.maxModelCalls {
			return state.buildResult(StopReasonMaxModelCalls), nil
		}

		callReq := state.nextRequest()
		if err := callReq.Validate(); err != nil {
			return state.buildResult(StopReasonInvalidModelOutput), &aierr.Error{
				Kind:       aierr.KindValidation,
				Op:         op,
				ProviderID: origReq.Provider,
				Model:      origReq.Model,
				Operation:  "chat",
				Message:    "invalid derived chat request",
				Err:        err,
			}
		}

		state.partialResponse = nil
		state.modelCallCount++
		modelCallIdx := state.modelCallCount
		state.beginModelCall(modelCallIdx, callReq.Model)

		resp, err := a.caller.Chat(ctx, callReq)
		if err != nil {
			cleanedPartial := state.finalizeModelCall(modelCallIdx, &resp, false, err)
			if hasPartialResponseData(cleanedPartial) {
				state.partialResponse = &cleanedPartial
			}
			stopReason, outErr := classifyCallError(ctx, err)
			return state.buildResult(stopReason), outErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			cleanedPartial := state.finalizeModelCall(modelCallIdx, &resp, false, ctxErr)
			if hasPartialResponseData(cleanedPartial) {
				state.partialResponse = &cleanedPartial
			}
			return state.buildResult(classifyContextError(ctxErr)), ctxErr
		}

		clonedResp := state.finalizeModelCall(modelCallIdx, &resp, true, nil)
		state.lastResponse = &clonedResp

		if clonedResp.FinishReason == chat.FinishReasonLength {
			if clonedResp.Message != nil &&
				clonedResp.Message.Role == chat.RoleAssistant &&
				clonedResp.Message.Validate() == nil {
				state.messages = append(state.messages, cloneMessage(*clonedResp.Message))
			}
			return state.buildResult(StopReasonOutputLimit), nil
		}

		if clonedResp.FinishReason == chat.FinishReasonContentFilter {
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, &clonedResp, "assistant output stopped by content_filter",
				nil,
			)
		}

		if clonedResp.Message == nil || clonedResp.Message.Role != chat.RoleAssistant || len(clonedResp.Message.Content) == 0 {
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, &clonedResp, "assistant response is missing valid assistant message content",
				nil,
			)
		}
		if err := clonedResp.Message.Validate(); err != nil {
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, &clonedResp, fmt.Sprintf("assistant response contains invalid message: %v", err),
				err,
			)
		}

		toolCalls := extractToolCalls(clonedResp.Message.Content)

		switch clonedResp.FinishReason {
		case chat.FinishReasonStop:
			if len(toolCalls) > 0 {
				return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
					op, origReq, &clonedResp, "finish_reason is stop but assistant message contains unexpected tool_call blocks",
					nil,
				)
			}
			state.messages = append(state.messages, cloneMessage(*clonedResp.Message))
			return state.buildResult(StopReasonCompleted), nil

		case chat.FinishReasonToolCalls:
			if len(toolCalls) == 0 {
				return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
					op, origReq, &clonedResp, "finish_reason is tool_calls but assistant message contains no tool_call blocks",
					nil,
				)
			}
			if dupReason := checkAndRecordToolCallIDs(state.seenToolCallIDs, toolCalls); dupReason != "" {
				return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
					op, origReq, &clonedResp, dupReason, nil,
				)
			}

			state.messages = append(state.messages, cloneMessage(*clonedResp.Message))

			// 若模型调用预算已经耗尽，执行完工具也无法继续请求模型，直接保留待处理工具并停止。
			if state.modelCallCount >= opts.maxModelCalls {
				return state.buildResult(StopReasonMaxModelCalls), nil
			}

			// 仅计划实际调用本地 Handler 的工具消耗工具预算；若剩余预算不足以容纳整批，整批不开始。
			plannedHandlers := exec.CountExecutableCalls(toolCalls)
			if state.toolCallCount+plannedHandlers > opts.maxToolCalls {
				return state.buildResult(StopReasonMaxToolCalls), nil
			}

			for i := range toolCalls {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return state.buildResult(classifyContextError(ctxErr)), ctxErr
				}

				outcome, execErr := exec.Execute(ctx, toolCalls[i])
				if outcome.Executed {
					state.toolCallCount++
				}
				state.recordToolUsage(modelCallIdx, outcome)
				if execErr != nil {
					stopReason, outErr := classifyToolExecError(ctx, execErr)
					return state.buildResult(stopReason), outErr
				}

				state.toolResults = append(state.toolResults, ToolCallRecord{
					ModelCallIndex: modelCallIdx,
					ToolCallID:     outcome.ToolCallID,
					ToolName:       outcome.ToolName,
					Result:         outcome.Result,
					IsError:        outcome.Result.IsError,
					Executed:       outcome.Executed,
				})
				state.messages = append(state.messages, cloneMessage(outcome.Message))
			}

		default:
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, &clonedResp, fmt.Sprintf("unhandled model finish_reason %q", clonedResp.FinishReason),
				nil,
			)
		}
	}
}

func extractToolCalls(blocks []chat.ContentBlock) []chat.ToolCall {
	var calls []chat.ToolCall
	for i := range blocks {
		if blocks[i].Type == chat.ContentToolCall && blocks[i].ToolCall != nil {
			cloned := cloneContentBlock(blocks[i])
			calls = append(calls, *cloned.ToolCall)
		}
	}
	return calls
}

func checkAndRecordToolCallIDs(seen map[string]struct{}, calls []chat.ToolCall) string {
	batch := make(map[string]struct{}, len(calls))
	for i := range calls {
		id := calls[i].ID
		if _, exists := seen[id]; exists {
			return fmt.Sprintf("assistant response reuses tool_call id %q from an earlier turn", id)
		}
		if _, dup := batch[id]; dup {
			return fmt.Sprintf("assistant response contains duplicate tool_call id %q within the same message", id)
		}
		batch[id] = struct{}{}
	}
	for id := range batch {
		seen[id] = struct{}{}
	}
	return ""
}

func classifyContextError(ctxErr error) StopReason {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return StopReasonDeadlineExceeded
	}
	return StopReasonCanceled
}

func classifyCallError(ctx context.Context, err error) (StopReason, error) {
	if errors.Is(err, context.DeadlineExceeded) {
		return StopReasonDeadlineExceeded, err
	}
	if errors.Is(err, context.Canceled) {
		return StopReasonCanceled, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return classifyContextError(ctxErr), fmt.Errorf("%w: %w", err, ctxErr)
	}
	return StopReasonModelError, err
}

func classifyToolExecError(ctx context.Context, err error) (StopReason, error) {
	if errors.Is(err, context.DeadlineExceeded) {
		return StopReasonDeadlineExceeded, err
	}
	if errors.Is(err, context.Canceled) {
		return StopReasonCanceled, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return classifyContextError(ctxErr), fmt.Errorf("%w: %w", err, ctxErr)
	}
	return StopReasonInvalidModelOutput, err
}

func invalidModelOutputError(op string, req chat.Request, resp *chat.Response, message string, cause error) error {
	model := req.Model
	if resp != nil && resp.Model != "" {
		model = resp.Model
	}
	var reqID string
	if resp != nil {
		reqID = resp.RequestID
	}
	return &aierr.Error{
		Kind:       aierr.KindDecode,
		Op:         op,
		ProviderID: req.Provider,
		Model:      model,
		Operation:  "chat",
		RequestID:  reqID,
		Message:    message,
		Err:        cause,
	}
}
