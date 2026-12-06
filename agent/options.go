// 调用次数、超时、执行及上下文策略。

package agent

import "github.com/SIONLabx/sion-core/ai/aierr"

// DefaultMaxModelCalls 是单次 Agent.Run 未显式配置时的默认最大模型调用次数。
const DefaultMaxModelCalls = 8

// DefaultMaxToolCalls 是单次 Agent.Run 未显式配置时的默认最大工具 Handler 执行次数。
const DefaultMaxToolCalls = 32

// RunOptions 控制单次 Agent.Run 的调用预算与运行策略。
type RunOptions struct {
	// MaxModelCalls 限制单次 Run 最多实际发起的模型请求次数。
	// nil 表示未显式配置（沿用 Agent 默认值或 DefaultMaxModelCalls = 8）；
	// 非 nil 时必须严格大于 0，显式传入 0 或负数在运行开始前即报错。
	MaxModelCalls *int

	// MaxToolCalls 限制单次 Run 最多实际调用本地工具 Handler 的次数（未知工具与参数校验失败不消耗该次数）。
	// nil 表示未显式配置（沿用 Agent 默认值或 DefaultMaxToolCalls = 32）；
	// 非 nil 时必须严格大于 0，显式传入 0 或负数在运行开始前即报错。
	MaxToolCalls *int
}

type resolvedRunOptions struct {
	maxModelCalls int
	maxToolCalls  int
}

// IntPtr 返回 v 的独立指针副本，方便调用方显式指定整型预算配置。
func IntPtr(v int) *int {
	return &v
}

func cloneIntPtr(p *int) *int {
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

	return resolvedRunOptions{
		maxModelCalls: maxModelCalls,
		maxToolCalls:  maxToolCalls,
	}
}
