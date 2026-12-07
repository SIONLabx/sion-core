// 默认装配内置协议。

package ai

import (
	"net/http"

	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/api/anthropic"
	"github.com/SIONLabx/sion-core/ai/api/openaichat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// resolveHTTPClient 返回可供内置协议共享的 HTTPDoer；
// 当调用方未提供或传入类型化空指针 (*http.Client)(nil) 时，创建独立的 *http.Client。
func resolveHTTPClient(httpClient api.HTTPDoer) api.HTTPDoer {
	if httpClient == nil {
		return &http.Client{}
	}
	if c, ok := httpClient.(*http.Client); ok && c == nil {
		return &http.Client{}
	}
	return httpClient
}

// builtinChatAdapters 创建默认内置的对话协议分派表，共享同一个底层 HTTPDoer。
func builtinChatAdapters(httpClient api.HTTPDoer) map[provider.Protocol]api.Chat {
	return map[provider.Protocol]api.Chat{
		provider.ProtocolOpenAIChat:        openaichat.NewAdapter(httpClient),
		provider.ProtocolAnthropicMessages: anthropic.NewAdapter(httpClient),
	}
}
