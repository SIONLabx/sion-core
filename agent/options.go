// 调用次数、超时、执行及上下文策略。

package agent

import "github.com/SIONLabx/sion-core/ai/aierr"

// DefaultMaxModelCalls 是单次 Agent.Run 未显式配置时的默认最大模型调用次数。
const DefaultMaxModelCalls = 8

// RunOptions 控制单次 Agent.Run 的调用预算与运行策略。
type RunOptions struct {
	// MaxModelCalls 限制单次 Run 最多实际发起的模型请求次数。
	// nil 表示未显式配置（沿用 Agent 默认值或 DefaultMaxModelCalls = 8）；
	// 非 nil 时必须严格大于 0，显式传入 0 或负数在运行开始前即报错。
	MaxModelCalls *int
}

type resolvedRunOptions struct {
	maxModelCalls int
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
	}
}

func validateRunOptions(opts RunOptions, fieldPrefix string) []aierr.FieldIssue {
	if opts.MaxModelCalls != nil && *opts.MaxModelCalls <= 0 {
		return []aierr.FieldIssue{{
			Field:  fieldPrefix + ".max_model_calls",
			Code:   aierr.CodeInvalidValue,
			Reason: "must be greater than 0 when explicitly set",
		}}
	}
	return nil
}

func resolveRunOptions(defaults, override RunOptions) resolvedRunOptions {
	maxCalls := DefaultMaxModelCalls
	if defaults.MaxModelCalls != nil {
		maxCalls = *defaults.MaxModelCalls
	}
	if override.MaxModelCalls != nil {
		maxCalls = *override.MaxModelCalls
	}
	return resolvedRunOptions{
		maxModelCalls: maxCalls,
	}
}
