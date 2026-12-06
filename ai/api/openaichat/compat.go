// OpenAI Chat Completions 的类型化兼容配置、默认值与校验。

package openaichat

// Options 配置 OpenAI Chat Completions 适配器的协议兼容选项。
type Options struct {
	// IncludeStreamUsage 控制流式请求是否发送 "stream_options": {"include_usage": true}。
	// nil 表示使用默认值 true；显式指向 false 时省略 stream_options 字段，兼容不支持该字段的旧网关。
	IncludeStreamUsage *bool

	// SupportsStrictTools 声明目标网关是否支持 function.strict 字段。
	// nil 表示未知（当调用方未设置 Tool.Strict 时省略该字段；显式设置时按协议原样发送交由上游验证）；
	// 显式指向 false 表示已知目标网关不支持 strict（调用方若请求 Tool.Strict = true 将在本地报 KindUnsupported；
	// 若设置 Tool.Strict = false 则省略该字段以避免未知字段 HTTP 400）。
	SupportsStrictTools *bool
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneOptions 深拷贝 Options 内的指针字段，防止构造 Adapter 后外部修改原布尔变量。
func cloneOptions(opts Options) Options {
	return Options{
		IncludeStreamUsage:  cloneBoolPtr(opts.IncludeStreamUsage),
		SupportsStrictTools: cloneBoolPtr(opts.SupportsStrictTools),
	}
}

// resolveIncludeStreamUsage 解析流式请求是否附带 stream_options.include_usage，缺省开启。
func resolveIncludeStreamUsage(opts Options) bool {
	if opts.IncludeStreamUsage == nil {
		return true
	}
	return *opts.IncludeStreamUsage
}
