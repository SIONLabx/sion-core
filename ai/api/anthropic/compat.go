// Anthropic Messages 的类型化兼容配置、默认值与校验。

package anthropic

import "strings"

// DefaultAnthropicVersion 是未在 Provider.Headers 或 Options.Version 中显式指定时默认发送的协议版本头。
const DefaultAnthropicVersion = "2026-10-21"

// Options 配置 Anthropic Messages 适配器的协议兼容与默认参数。
type Options struct {
	// DefaultMaxTokens 指定单次请求未提供输出上限（T26 引入公共 MaxOutputTokens 前）时必填的 max_tokens。
	// nil 或 <= 0 时在本地构造请求阶段即返回 KindValidation 错误，不发送无效 HTTP 请求。
	DefaultMaxTokens *int

	// Version 可选覆盖默认请求头 Anthropic-Version（仅当 target.Headers 未显式指定该头时生效）。
	// nil 表示使用 DefaultAnthropicVersion ("2026-10-21")；
	// 显式指向空串 "" 表示不自动附加 Anthropic-Version 头，以兼容禁止该头的第三方网关；
	// 显式指向纯空白或含首尾空白的字符串时在构造请求阶段返回 KindValidation 错误。
	Version *string
}

// IntPtr 返回 v 的独立指针副本，便于显式配置 DefaultMaxTokens。
func IntPtr(v int) *int {
	return &v
}

// StringPtr 返回 s 的独立指针副本，便于显式配置或抑制 Version 请求头。
func StringPtr(s string) *string {
	return &s
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneOptions(opts Options) Options {
	return Options{
		DefaultMaxTokens: cloneIntPtr(opts.DefaultMaxTokens),
		Version:          cloneStringPtr(opts.Version),
	}
}

func resolveMaxTokens(opts Options) (int, string) {
	if opts.DefaultMaxTokens == nil {
		return 0, "max_tokens is required for anthropic-messages; configure anthropic.Options.DefaultMaxTokens"
	}
	if *opts.DefaultMaxTokens <= 0 {
		return 0, "default_max_tokens must be greater than 0"
	}
	return *opts.DefaultMaxTokens, ""
}

func resolveVersionHeader(opts Options) (string, string) {
	if opts.Version == nil {
		return DefaultAnthropicVersion, ""
	}
	raw := *opts.Version
	if raw == "" {
		return "", ""
	}
	if strings.TrimSpace(raw) != raw {
		return "", "anthropic version header value must not be whitespace-only or have leading/trailing whitespace"
	}
	return raw, ""
}
