// 构造、运行配置与 Run 入口。

package agent

import (
	"context"
	"strings"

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
	// RunID 可选指定本次运行的稳定标识，用于将同步观察事件与最终 RunResult 关联。
	// 为空字符串时由 SDK 自动生成；显式传入时不得为纯空白字符串。
	RunID string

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

// Run 执行一次独立的顺序“模型 → 工具 → 模型”运行，管理上下文边界、消息快照、双预算上限与停止原因判定。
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
	if input.RunID != "" && strings.TrimSpace(input.RunID) == "" {
		issues = append(issues, aierr.FieldIssue{
			Field:  "run_id",
			Code:   aierr.CodeInvalidValue,
			Reason: "must not be whitespace-only when explicitly set",
		})
	}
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
	if opts.streamModel {
		streamCaller, ok := a.caller.(StreamModelCaller)
		if !ok || isNilModelCaller(streamCaller) {
			return RunResult{}, &aierr.Error{
				Kind:       aierr.KindUnsupported,
				Op:         op,
				ProviderID: input.Request.Provider,
				Model:      input.Request.Model,
				Operation:  "chat",
				Message:    "stream_model is enabled but model caller does not implement StreamModelCaller",
			}
		}
	}

	runCtx := ctx
	if opts.timeout != nil {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, *opts.timeout)
		defer cancel()
	}

	runID := input.RunID
	if runID == "" {
		runID = generateRunID()
	}

	var tools []chat.Tool
	if a.executor != nil {
		tools = a.executor.Declarations()
	}
	state := newRunState(runID, input.Request, tools)

	return a.runLoop(runCtx, state, opts, input.Request)
}
