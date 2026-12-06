// 构造、运行配置与 Run 入口。

package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
)

// Config 定义构造无状态可复用 Agent 所需的配置。
type Config struct {
	// Caller 是执行单次模型调用的依赖接口（例如 *ai.Client），必填。
	Caller ModelCaller

	// Tools 是本次 Agent 可执行工具的唯一来源。
	// Run 发给模型的工具声明从这里派生，并用同一份 Schema 校验参数。
	Tools []Tool

	// DefaultOptions 是每次 Run 未显式覆盖时沿用的默认运行预算。
	DefaultOptions RunOptions
}

// RunInput 表示单次 Agent.Run 的输入请求与当次覆盖配置。
type RunInput struct {
	// Request 复用统一对话请求（模型、入口与初始消息历史）。
	// Request.Tools 与 Request.ToolChoice 必须为空：Agent 的工具声明将在注册可执行工具时统一派生。
	Request chat.Request

	// Options 可选覆盖 Agent 构造时的 DefaultOptions。
	Options RunOptions
}

// Agent 是协议无关的模型运行协调器，只持有冻结后的调用器、工具执行器与默认配置，不保存任何单次运行历史，可并发复用。
type Agent struct {
	caller         ModelCaller
	executor       *Executor
	defaultOptions RunOptions
}

// New 校验并构造一个可安全复用的 Agent 实例。
func New(cfg Config) (*Agent, error) {
	const op = "agent.New"

	var issues []aierr.FieldIssue
	if isNilModelCaller(cfg.Caller) {
		issues = append(issues, aierr.FieldIssue{
			Field:  "caller",
			Code:   aierr.CodeRequired,
			Reason: "model caller must not be nil",
		})
	}
	issues = append(issues, validateRunOptions(cfg.DefaultOptions, "default_options")...)
	if len(issues) > 0 {
		return nil, &aierr.Error{
			Kind:    aierr.KindValidation,
			Op:      op,
			Message: "invalid agent config",
			Err:     &aierr.ValidationError{Issues: issues},
		}
	}

	executor, err := NewExecutor(cfg.Tools)
	if err != nil {
		return nil, err
	}

	return &Agent{
		caller:         cfg.Caller,
		executor:       executor,
		defaultOptions: cloneRunOptions(cfg.DefaultOptions),
	}, nil
}

// Run 执行一次独立的运行并管理上下文边界、消息快照与停止原因判定。
// 当前阶段仅发起至多一次模型请求。已注册工具的声明会写入这次请求，但遇到工具调用时仍返回 StopReasonToolCallsPending，不自动执行工具。
func (a *Agent) Run(ctx context.Context, input RunInput) (RunResult, error) {
	const op = "agent.Agent.Run"

	if a == nil || isNilModelCaller(a.caller) {
		return RunResult{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: input.Request.Provider,
			Model:      input.Request.Model,
			Operation:  "chat",
			Message:    "agent is not initialized",
		}
	}
	if ctx == nil {
		return RunResult{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: input.Request.Provider,
			Model:      input.Request.Model,
			Operation:  "chat",
			Message:    "context must not be nil",
		}
	}

	var issues []aierr.FieldIssue
	issues = append(issues, validateRunOptions(input.Options, "options")...)
	if len(input.Request.Tools) > 0 {
		issues = append(issues, aierr.FieldIssue{
			Field:  "request.tools",
			Code:   aierr.CodeInvalidValue,
			Reason: "must be empty in RunInput; register executable tools on Agent instead",
		})
	}
	if !input.Request.ToolChoice.IsZero() {
		issues = append(issues, aierr.FieldIssue{
			Field:  "request.tool_choice",
			Code:   aierr.CodeInvalidValue,
			Reason: "must not be set directly on RunInput.Request without registered Agent tools",
		})
	}
	if len(issues) > 0 {
		return RunResult{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: input.Request.Provider,
			Model:      input.Request.Model,
			Operation:  "chat",
			Message:    "invalid run input",
			Err:        &aierr.ValidationError{Issues: issues},
		}
	}

	if err := input.Request.Validate(); err != nil {
		return RunResult{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: input.Request.Provider,
			Model:      input.Request.Model,
			Operation:  "chat",
			Message:    "invalid chat request",
			Err:        err,
		}
	}

	opts := resolveRunOptions(a.defaultOptions, input.Options)
	var tools []chat.Tool
	if a.executor != nil {
		tools = a.executor.Declarations()
	}
	state := newRunState(input.Request, tools)

	if ctxErr := ctx.Err(); ctxErr != nil {
		return state.buildResult(classifyContextError(ctxErr)), ctxErr
	}
	if state.modelCallCount >= opts.maxModelCalls {
		return state.buildResult(StopReasonMaxModelCalls), nil
	}

	callReq := state.nextRequest()
	if err := callReq.Validate(); err != nil {
		return RunResult{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: input.Request.Provider,
			Model:      input.Request.Model,
			Operation:  "chat",
			Message:    "invalid derived chat request",
			Err:        err,
		}
	}

	state.modelCallCount++
	resp, err := a.caller.Chat(ctx, callReq)
	if err != nil {
		if hasPartialResponseData(resp) {
			clonedPartial := cloneResponse(resp)
			state.partialResponse = &clonedPartial
		}
		stopReason, outErr := classifyCallError(ctx, err)
		return state.buildResult(stopReason), outErr
	}

	clonedResp := cloneResponse(resp)
	state.lastResponse = &clonedResp

	return finalizeSingleTurnResponse(state, &clonedResp, input.Request)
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

func finalizeSingleTurnResponse(state *runState, resp *chat.Response, origReq chat.Request) (RunResult, error) {
	const op = "agent.Agent.Run"

	if resp.FinishReason == chat.FinishReasonLength {
		if resp.Message != nil && resp.Message.Role == chat.RoleAssistant {
			state.messages = append(state.messages, cloneMessage(*resp.Message))
		}
		return state.buildResult(StopReasonOutputLimit), nil
	}

	if resp.FinishReason == chat.FinishReasonContentFilter {
		return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
			op, origReq, resp, "assistant output stopped by content_filter",
		)
	}

	if resp.Message == nil || resp.Message.Role != chat.RoleAssistant || len(resp.Message.Content) == 0 {
		return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
			op, origReq, resp, "assistant response is missing valid assistant message content",
		)
	}

	hasToolCalls := false
	for i := range resp.Message.Content {
		if resp.Message.Content[i].Type == chat.ContentToolCall {
			hasToolCalls = true
			break
		}
	}

	switch resp.FinishReason {
	case chat.FinishReasonToolCalls:
		if !hasToolCalls {
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, resp, "finish_reason is tool_calls but assistant message contains no tool_call blocks",
			)
		}
		state.messages = append(state.messages, cloneMessage(*resp.Message))
		return state.buildResult(StopReasonToolCallsPending), nil

	case chat.FinishReasonStop:
		if hasToolCalls {
			return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
				op, origReq, resp, "finish_reason is stop but assistant message contains unexpected tool_call blocks",
			)
		}
		state.messages = append(state.messages, cloneMessage(*resp.Message))
		return state.buildResult(StopReasonCompleted), nil

	default:
		return state.buildResult(StopReasonInvalidModelOutput), invalidModelOutputError(
			op, origReq, resp, fmt.Sprintf("unhandled model finish_reason %q", resp.FinishReason),
		)
	}
}

func invalidModelOutputError(op string, req chat.Request, resp *chat.Response, message string) error {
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
	}
}
