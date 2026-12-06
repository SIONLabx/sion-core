// 默认入口、HTTP 客户端与扩展注入。

package ai

import (
	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// Config 定义构造 ai.Client 所需的显式配置。
// 构造完成后 Client 会深拷贝并冻结内部状态，外部后续修改 Config 不会影响已创建的 Client。
type Config struct {
	// Providers 是显式声明的入口列表，至少需要配置一个入口且 ID 不能重复。
	Providers []provider.Provider

	// DefaultProvider 是当请求未指定 Provider（为空串）时使用的默认入口 ID。
	// 允许留空；留空时每次请求都必须显式填写 Request.Provider，SDK 不会按切片顺序或模型名猜测入口。
	DefaultProvider string

	// HTTPClient 供内置协议适配器共享复用；为 nil 时创建独立的 *http.Client（超时由每次调用的 ctx 控制）。
	HTTPClient api.HTTPDoer

	// ChatAdapters 按协议标识注入自定义对话适配器，可替换同名内置协议（如 openai-chat）或扩展新协议。
	ChatAdapters map[provider.Protocol]api.Chat
}
