// 地址、认证、请求头、按操作配置的路由。

package provider

import "net/http"

// Provider 不保存本次的 Model 或 Messages。同一个入口可被多次调用复用，每次模型与消息由请求决定。
type Provider struct {
	ID      string              `json:"id"`       // 本地入口标识，不能为空或纯空白；与 Request.Provider 对应，合法值原样保留
	BaseURL string              `json:"base_url"` // 含 API 前缀的绝对 HTTP(S) 地址，例如 http://127.0.0.1:8080/v1
	Headers http.Header         `json:"headers"`  // 调用方提供的额外请求头，可省略；该类型能保存同名头的多个值
	Auth    *Auth               `json:"auth"`     // 可选静态 header 认证配置；nil 表示不由这个字段添加认证
	Routes  map[Operation]Route `json:"routes"`   // 按操作保存路由；本次至少需要 chat 对应的配置
}

// 组合规则要固定：Prefix 为空时直接使用 Value；非空时，在 Prefix 与 Value 之间插入一个空格。
// 例如，Authorization、Bearer、test-token 对应 Authorization: Bearer test-token；x-api-key、空前缀、
// test-token 对应 x-api-key: test-token。
type Auth struct {
	HeaderName string `json:"header_name"` // 放置凭证的请求头名称，例如 Authorization 或 x-api-key；Auth 非 nil 时不能为空或纯空白
	Prefix     string `json:"prefix"`      // 可选前缀，例如 Bearer；填写时前后不带空白
	Value      string `json:"value"`       // 调用方传入的凭证值；Auth 非 nil 时不能为空或纯空白，不自动 trim
}

type Route struct {
	Protocol Protocol `json:"protocol"` // 显式协议标识，例如 openai-chat，不能为空或纯空白
	Path     string   `json:"path"`     // 追加在 BaseURL 后的普通端点路径，例如 /chat/completions；不能为空
}

// 表示请求与响应使用的协议。
type Protocol string

const (
	ProtocolOpenAIChat        Protocol = "openai-chat"        // OpenAI Chat Completions
	ProtocolAnthropicMessages Protocol = "anthropic-messages" // Anthropic Messages
)

// 本次调用要执行的操作。
type Operation string

const (
	OperationChat Operation = "chat" // 对话
)
