// 模型 → 工具 → 模型循环、生命周期事件发射与终止判断。

package agent

import (
	"context"
	"encoding/json"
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

// runLoop 执行顺序的“模型 → 工具 → 模型”循环，在明确预算、取消与完整性边界处停止，并按顺序发射成对闭合的生命周期事件。
func (a *Agent) runLoop(
	ctx context.Context,
	state *runState,
	opts resolvedRunOptions,
	origReq chat.Request,
) (RunResult, error) {
	const op = "agent.Agent.Run"
	exec := a.executorOrEmpty()

	state.emit(ctx, opts.observer, Event{
		Kind:     EventRunStarted,
		Provider: origReq.Provider,
		Model:    origReq.Model,
	})

	finishRun := func(reason StopReason, runErr error) (RunResult, error) {
		res := state.buildResult(reason)
		usageCopy := res.Usage
		state.emit(ctx, opts.observer, Event{
			Kind:           EventRunEnded,
			Provider:       origReq.Provider,
			Model:          origReq.Model,
			StopReason:     res.StopReason,
			Usage:          &usageCopy,
			ToolKnownUsage: res.ToolKnownUsage,
			ModelCallCount: res.ModelCallCount,
			ToolCallCount:  res.ToolCallCount,
			Err:            runErr,
		})
		return res, runErr
	}

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return finishRun(classifyContextError(ctxErr), ctxErr)
		}
		if state.modelCallCount >= opts.maxModelCalls {
			return finishRun(StopReasonMaxModelCalls, nil)
		}

		callReq := state.nextRequest()
		prepared := false
		if opts.prepareContext != nil {
			view := state.buildContextView(state.modelCallCount + 1)
			preparedMsgs, prepErr := opts.prepareContext(ctx, view)
			if prepErr != nil {
				if errors.Is(prepErr, context.Canceled) || errors.Is(prepErr, context.DeadlineExceeded) {
					return finishRun(classifyContextError(prepErr), prepErr)
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return finishRun(classifyContextError(ctxErr), fmt.Errorf("%w: %w", prepErr, ctxErr))
				}
				outErr := &aierr.Error{
					Kind:       aierr.KindValidation,
					Op:         op,
					ProviderID: origReq.Provider,
					Model:      origReq.Model,
					Operation:  "chat",
					Message:    "context preparation failed",
					Err:        prepErr,
				}
				return finishRun(StopReasonContextPreparationError, outErr)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return finishRun(classifyContextError(ctxErr), ctxErr)
			}
			callReq.Messages = cloneMessages(preparedMsgs)
			prepared = true
		}
		if err := callReq.Validate(); err != nil {
			outErr := &aierr.Error{
				Kind:       aierr.KindValidation,
				Op:         op,
				ProviderID: origReq.Provider,
				Model:      origReq.Model,
				Operation:  "chat",
				Message:    "invalid derived chat request",
				Err:        err,
			}
			if prepared {
				outErr.Message = "context preparation produced invalid chat request"
				return finishRun(StopReasonContextPreparationError, outErr)
			}
			return finishRun(StopReasonInvalidModelOutput, outErr)
		}

		state.partialResponse = nil
		state.modelCallCount++
		modelCallIdx := state.modelCallCount
		state.beginModelCall(modelCallIdx, callReq.Model)
		turnToolsCompleted := 0

		state.emit(ctx, opts.observer, Event{
			Kind:      EventTurnStarted,
			TurnIndex: modelCallIdx,
			Provider:  callReq.Provider,
			Model:     callReq.Model,
		})

		emitTurnEnded := func(turnResp *chat.Response, partialResp *chat.Response, turnErr error) {
			var callUsage *CallUsageRecord
			if modelCallIdx > 0 && modelCallIdx <= len(state.callUsages) {
				rec := cloneCallUsageRecord(state.callUsages[modelCallIdx-1])
				callUsage = &rec
			}
			model := callReq.Model
			if turnResp != nil && turnResp.Model != "" {
				model = turnResp.Model
			} else if partialResp != nil && partialResp.Model != "" {
				model = partialResp.Model
			}
			state.emit(ctx, opts.observer, Event{
				Kind:            EventTurnEnded,
				TurnIndex:       modelCallIdx,
				Provider:        callReq.Provider,
				Model:           model,
				Response:        turnResp,
				PartialResponse: partialResp,
				CallUsage:       callUsage,
				TurnToolCount:   turnToolsCompleted,
				Err:             turnErr,
			})
		}

		var resp chat.Response
		var err error
		if opts.streamModel {
			streamCaller, ok := a.caller.(StreamModelCaller)
			if !ok || isNilModelCaller(streamCaller) {
				err = &aierr.Error{
					Kind:       aierr.KindUnsupported,
					Op:         op,
					ProviderID: callReq.Provider,
					Model:      callReq.Model,
					Operation:  "chat",
					Message:    "stream_model is enabled but model caller does not implement StreamModelCaller",
				}
			} else {
				resp, err = consumeModelStream(ctx, streamCaller, state, opts, modelCallIdx, callReq)
			}
		} else {
			resp, err = a.caller.Chat(ctx, callReq)
		}
		if err != nil {
			cleanedPartial := state.finalizeModelCall(modelCallIdx, &resp, false, err)
			if hasPartialResponseData(cleanedPartial) {
				state.partialResponse = &cleanedPartial
			}
			stopReason, outErr := classifyCallError(ctx, err)
			emitTurnEnded(nil, state.partialResponse, outErr)
			return finishRun(stopReason, outErr)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			cleanedPartial := state.finalizeModelCall(modelCallIdx, &resp, false, ctxErr)
			if hasPartialResponseData(cleanedPartial) {
				state.partialResponse = &cleanedPartial
			}
			emitTurnEnded(nil, state.partialResponse, ctxErr)
			return finishRun(classifyContextError(ctxErr), ctxErr)
		}

		clonedResp := state.finalizeModelCall(modelCallIdx, &resp, true, nil)
		state.lastResponse = &clonedResp

		if clonedResp.FinishReason == chat.FinishReasonLength {
			if clonedResp.Message != nil &&
				clonedResp.Message.Role == chat.RoleAssistant &&
				clonedResp.Message.Validate() == nil {
				state.messages = append(state.messages, cloneMessage(*clonedResp.Message))
			}
			emitTurnEnded(&clonedResp, nil, nil)
			return finishRun(StopReasonOutputLimit, nil)
		}

		if clonedResp.FinishReason == chat.FinishReasonContentFilter {
			outErr := invalidModelOutputError(
				op, origReq, &clonedResp, "assistant output stopped by content_filter",
				nil,
			)
			emitTurnEnded(&clonedResp, nil, outErr)
			return finishRun(StopReasonInvalidModelOutput, outErr)
		}

		if clonedResp.Message == nil || clonedResp.Message.Role != chat.RoleAssistant || len(clonedResp.Message.Content) == 0 {
			outErr := invalidModelOutputError(
				op, origReq, &clonedResp, "assistant response is missing valid assistant message content",
				nil,
			)
			emitTurnEnded(&clonedResp, nil, outErr)
			return finishRun(StopReasonInvalidModelOutput, outErr)
		}
		if err := clonedResp.Message.Validate(); err != nil {
			outErr := invalidModelOutputError(
				op, origReq, &clonedResp, fmt.Sprintf("assistant response contains invalid message: %v", err),
				err,
			)
			emitTurnEnded(&clonedResp, nil, outErr)
			return finishRun(StopReasonInvalidModelOutput, outErr)
		}

		toolCalls := extractToolCalls(clonedResp.Message.Content)

		switch clonedResp.FinishReason {
		case chat.FinishReasonStop:
			if len(toolCalls) > 0 {
				outErr := invalidModelOutputError(
					op, origReq, &clonedResp, "finish_reason is stop but assistant message contains unexpected tool_call blocks",
					nil,
				)
				emitTurnEnded(&clonedResp, nil, outErr)
				return finishRun(StopReasonInvalidModelOutput, outErr)
			}
			state.messages = append(state.messages, cloneMessage(*clonedResp.Message))
			emitTurnEnded(&clonedResp, nil, nil)
			return finishRun(StopReasonCompleted, nil)

		case chat.FinishReasonToolCalls:
			if len(toolCalls) == 0 {
				outErr := invalidModelOutputError(
					op, origReq, &clonedResp, "finish_reason is tool_calls but assistant message contains no tool_call blocks",
					nil,
				)
				emitTurnEnded(&clonedResp, nil, outErr)
				return finishRun(StopReasonInvalidModelOutput, outErr)
			}
			if dupReason := checkAndRecordToolCallIDs(state.seenToolCallIDs, toolCalls); dupReason != "" {
				outErr := invalidModelOutputError(
					op, origReq, &clonedResp, dupReason, nil,
				)
				emitTurnEnded(&clonedResp, nil, outErr)
				return finishRun(StopReasonInvalidModelOutput, outErr)
			}

			state.messages = append(state.messages, cloneMessage(*clonedResp.Message))

			// 若模型调用预算已经耗尽，执行完工具也无法继续请求模型，直接保留待处理工具并停止。
			if state.modelCallCount >= opts.maxModelCalls {
				emitTurnEnded(&clonedResp, nil, nil)
				return finishRun(StopReasonMaxModelCalls, nil)
			}

			// 仅计划实际调用本地 Handler 的工具消耗工具预算；若剩余预算不足以容纳整批，整批不开始。
			plannedHandlers := exec.CountExecutableCalls(toolCalls)
			if state.toolCallCount+plannedHandlers > opts.maxToolCalls {
				emitTurnEnded(&clonedResp, nil, nil)
				return finishRun(StopReasonMaxToolCalls, nil)
			}

			for i := range toolCalls {
				if ctxErr := ctx.Err(); ctxErr != nil {
					emitTurnEnded(&clonedResp, nil, ctxErr)
					return finishRun(classifyContextError(ctxErr), ctxErr)
				}

				tc := toolCalls[i]
				toolStarted := false
				outcome, execErr := exec.executeWithHooks(ctx, tc, func(validatedArgs json.RawMessage) {
					toolStarted = true
					state.emit(ctx, opts.observer, Event{
						Kind:          EventToolStarted,
						TurnIndex:     modelCallIdx,
						ToolCallID:    tc.ID,
						ToolName:      tc.Name,
						ToolArguments: validatedArgs,
					})
				})
				if outcome.Executed {
					state.toolCallCount++
				}
				state.recordToolUsage(modelCallIdx, outcome)
				if execErr != nil {
					stopReason, outErr := classifyToolExecError(ctx, execErr)
					if toolStarted {
						var abortedRes *ToolResult
						if outcome.Result.Usage != nil {
							resCopy := outcome.Result
							abortedRes = &resCopy
						}
						state.emit(ctx, opts.observer, Event{
							Kind:         EventToolEnded,
							TurnIndex:    modelCallIdx,
							ToolCallID:   tc.ID,
							ToolName:     tc.Name,
							ToolResult:   abortedRes,
							ToolExecuted: boolPtr(true),
							ToolIsError:  boolPtr(true),
							Err:          outErr,
						})
					}
					emitTurnEnded(&clonedResp, nil, outErr)
					return finishRun(stopReason, outErr)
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
				turnToolsCompleted++

				resSnapshot := outcome.Result
				state.emit(ctx, opts.observer, Event{
					Kind:         EventToolEnded,
					TurnIndex:    modelCallIdx,
					ToolCallID:   outcome.ToolCallID,
					ToolName:     outcome.ToolName,
					ToolResult:   &resSnapshot,
					ToolExecuted: boolPtr(outcome.Executed),
					ToolIsError:  boolPtr(outcome.Result.IsError),
				})
			}

			emitTurnEnded(&clonedResp, nil, nil)

		default:
			outErr := invalidModelOutputError(
				op, origReq, &clonedResp, fmt.Sprintf("unhandled model finish_reason %q", clonedResp.FinishReason),
				nil,
			)
			emitTurnEnded(&clonedResp, nil, outErr)
			return finishRun(StopReasonInvalidModelOutput, outErr)
		}
	}
}

// consumeModelStream 打开并消费单次模型流：转发 EventModel、单槽更新 Usage，并在全路径关闭 Stream。
// 流消费期间绝不执行工具；完整/部分结果交回 runLoop 原有终态分支处理。
func consumeModelStream(
	ctx context.Context,
	streamCaller StreamModelCaller,
	state *runState,
	opts resolvedRunOptions,
	modelCallIdx int,
	callReq chat.Request,
) (chat.Response, error) {
	const op = "agent.Agent.Run"

	stream, err := streamCaller.StreamChat(ctx, callReq)
	if stream != nil {
		defer stream.Close()
	}
	if err != nil {
		return chat.Response{}, err
	}
	if stream == nil {
		return chat.Response{}, &aierr.Error{
			Kind:       aierr.KindTransport,
			Op:         op,
			ProviderID: callReq.Provider,
			Model:      callReq.Model,
			Operation:  "chat",
			Message:    "stream_model caller returned a nil chat.Stream without error",
		}
	}

	for stream.Next() {
		chatEv := stream.Event()
		if chatEv.Kind == chat.EventUsage && chatEv.Usage != nil {
			state.updateModelCallUsage(modelCallIdx, chatEv.Usage, nil)
		}
		evCopy := chatEv
		state.emit(ctx, opts.observer, Event{
			Kind:       EventModel,
			TurnIndex:  modelCallIdx,
			Provider:   callReq.Provider,
			Model:      callReq.Model,
			ModelEvent: &evCopy,
		})
	}

	resp, resErr := stream.Result()
	closeErr := stream.Close()
	if resErr == nil && closeErr != nil {
		return resp, closeErr
	}
	return resp, resErr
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
