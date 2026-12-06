// 调用次数、超时、执行及上下文策略。

package agent

import (
	"time"

	"github.com/SIONLabx/sion-core/ai/aierr"
)

// DefaultMaxModelCalls 是单次 Agent.Run 未显式配置时的默认最大模型调用次数。
const DefaultMaxModelCalls = 8

// DefaultMaxToolCalls 是单次 Agent.Run 未显式配置时的默认最大工具 Handler 执行次数。
const DefaultMaxToolCalls = 32

// RunOptions 控制单次 Agent.Run 的调用预算、整体超时与运行策略。
type RunOptions struct {
	// MaxModelCalls 限制单次 Run 最多实际发起的模型请求次数。
	// nil 表示未显式配置（沿用 Agent 默认值或 DefaultMaxModelCalls = 8）；
	// 非 nil 时必须严格大于 0，显式传入 0 或负数在运行开始前即报错。
	MaxModelCalls *int

	// MaxToolCalls 限制单次 Run 最多实际调用本地工具 Handler 的次数（未知工具与参数校验失败不消耗该次数）。
	// nil 表示未显式配置（沿用 Agent 默认值或 DefaultMaxToolCalls = 32）；
	// 非 nil 时必须严格大于 0，显式传入 0 或负数在运行开始前即报错。
	MaxToolCalls *int

	// Timeout 可选限制整次 Agent.Run 的总耗时上限。
	// nil 表示不额外附加超时（仅受传入 ctx 控制）；
	// 非 nil 时必须严格大于 0，并与外部 ctx 的截止时间自动取更早者。
	Timeout *time.Duration

	// Observer 可选接收本次运行期间同步发出的 Run/Turn/Tool 生命周期事件快照。
	// nil 表示不观察；RunInput.Options.Observer 非 nil 时覆盖 Config.DefaultOptions.Observer。
	Observer Observer
}

type resolvedRunOptions struct {
	maxModelCalls int
	maxToolCalls  int
	timeout       *time.Duration
	observer      Observer
}

// IntPtr 返回 v 的独立指针副本，方便调用方显式指定整型预算配置。
func IntPtr(v int) *int {
	return &v
}

// DurationPtr 返回 d 的独立指针副本，方便调用方显式指定超时配置。
func DurationPtr(d time.Duration) *time.Duration {
	return &d
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneDurationPtr(p *time.Duration) *time.Duration {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneRunOptions(opts RunOptions) RunOptions {
	return RunOptions{
		MaxModelCalls: cloneIntPtr(opts.MaxModelCalls),
		MaxToolCalls:  cloneIntPtr(opts.MaxToolCalls),
		Timeout:       cloneDurationPtr(opts.Timeout),
		Observer:      opts.Observer,
	}
}

func validateRunOptions(opts RunOptions, fieldPrefix string) []aierr.FieldIssue {
	var issues []aierr.FieldIssue
	if opts.MaxModelCalls != nil && *opts.MaxModelCalls <= 0 {
		issues = append(issues, aierr.FieldIssue{
			Field:  fieldPrefix + ".max_model_calls",
			Code:   aierr.CodeInvalidValue,
			Reason: "must be greater than 0 when explicitly set",
		})
	}
	if opts.MaxToolCalls != nil && *opts.MaxToolCalls <= 0 {
		issues = append(issues, aierr.FieldIssue{
			Field:  fieldPrefix + ".max_tool_calls",
			Code:   aierr.CodeInvalidValue,
			Reason: "must be greater than 0 when explicitly set",
		})
	}
	if opts.Timeout != nil && *opts.Timeout <= 0 {
		issues = append(issues, aierr.FieldIssue{
			Field:  fieldPrefix + ".timeout",
			Code:   aierr.CodeInvalidValue,
			Reason: "must be greater than 0 when explicitly set",
		})
	}
	return issues
}

func resolveRunOptions(defaults, override RunOptions) resolvedRunOptions {
	maxModelCalls := DefaultMaxModelCalls
	if defaults.MaxModelCalls != nil {
		maxModelCalls = *defaults.MaxModelCalls
	}
	if override.MaxModelCalls != nil {
		maxModelCalls = *override.MaxModelCalls
	}

	maxToolCalls := DefaultMaxToolCalls
	if defaults.MaxToolCalls != nil {
		maxToolCalls = *defaults.MaxToolCalls
	}
	if override.MaxToolCalls != nil {
		maxToolCalls = *override.MaxToolCalls
	}

	timeout := cloneDurationPtr(defaults.Timeout)
	if override.Timeout != nil {
		timeout = cloneDurationPtr(override.Timeout)
	}

	observer := defaults.Observer
	if override.Observer != nil {
		observer = override.Observer
	}

	return resolvedRunOptions{
		maxModelCalls: maxModelCalls,
		maxToolCalls:  maxToolCalls,
		timeout:       timeout,
		observer:      observer,
	}
}
