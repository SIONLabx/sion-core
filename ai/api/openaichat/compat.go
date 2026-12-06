// OpenAI Chat Completions 的类型化兼容配置、默认值与校验。

package openaichat

// Options 配置 OpenAI Chat Completions 适配器的协议兼容选项。
type Options struct {
	// IncludeStreamUsage 控制流式请求是否发送 "stream_options": {"include_usage": true}。
	// nil 表示使用默认值 true；显式指向 false 时省略 stream_options 字段，兼容不支持该字段的旧网关。
	IncludeStreamUsage *bool
}

// resolveIncludeStreamUsage 解析流式请求是否附带 stream_options.include_usage，缺省开启。
func resolveIncludeStreamUsage(opts Options) bool {
	if opts.IncludeStreamUsage == nil {
		return true
	}
	return *opts.IncludeStreamUsage
}
