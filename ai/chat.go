// 单次对话与流式对话调用。

package ai

import (
	"context"
	"fmt"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// prepareChatCall 完成 Chat 与 StreamChat 共用的前置校验、入口选择、Target 解析与协议分派查找。
// 下层 provider.Resolve 已生成的 *aierr.Error 原样返回，不重复包装第二层 *aierr.Error。
func (c *Client) prepareChatCall(ctx context.Context, op string, req chat.Request) (api.Chat, provider.Target, error) {
	if c == nil || len(c.providers) == 0 {
		return nil, provider.Target{}, &aierr.Error{
			Kind:      aierr.KindValidation,
			Op:        op,
			Model:     req.Model,
			Operation: string(provider.OperationChat),
			Message:   "client is not initialized",
		}
	}
	if ctx == nil {
		return nil, provider.Target{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: req.Provider,
			Model:      req.Model,
			Operation:  string(provider.OperationChat),
			Message:    "context must not be nil",
		}
	}

	if err := req.Validate(); err != nil {
		return nil, provider.Target{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: req.Provider,
			Model:      req.Model,
			Operation:  string(provider.OperationChat),
			Message:    "invalid chat request",
			Err:        err,
		}
	}

	p, err := c.selectProvider(op, req.Provider, req.Model)
	if err != nil {
		return nil, provider.Target{}, err
	}

	target, err := provider.Resolve(p, req.Model, provider.OperationChat)
	if err != nil {
		return nil, provider.Target{}, err
	}

	adapter, ok := c.chatAdapters[target.Protocol]
	if !ok {
		return nil, provider.Target{}, &aierr.Error{
			Kind:       aierr.KindUnsupported,
			Op:         op,
			ProviderID: target.ProviderID,
			Model:      req.Model,
			Operation:  string(provider.OperationChat),
			Message:    fmt.Sprintf("no chat adapter registered for protocol %q", target.Protocol),
		}
	}

	return adapter, target, nil
}

// StreamChat 解析目标并调用对应协议适配器的 Stream，返回由调用方负责读取和关闭的 chat.Stream。
func (c *Client) StreamChat(ctx context.Context, req chat.Request) (chat.Stream, error) {
	adapter, target, err := c.prepareChatCall(ctx, "ai.Client.StreamChat", req)
	if err != nil {
		return nil, err
	}
	return adapter.Stream(ctx, target, req)
}

// Chat 执行一次完整的对话请求，内部通过 api.Complete 消费底层协议流并返回最终 chat.Response。
func (c *Client) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	adapter, target, err := c.prepareChatCall(ctx, "ai.Client.Chat", req)
	if err != nil {
		return chat.Response{}, err
	}
	return api.Complete(ctx, adapter, target, req)
}
