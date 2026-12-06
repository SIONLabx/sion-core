// 对话协议接口，以及消费流取得完整响应的辅助函数。

package api

import (
	"context"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// Chat 是对话协议适配器的唯一公开接口。
// 适配器统一返回可逐条读取也可直接取最终结果的 chat.Stream；完整单次响应由 Complete 消费该流获得。
type Chat interface {
	Stream(ctx context.Context, target provider.Target, req chat.Request) (chat.Stream, error)
}

// Complete 打开协议流并通过 Result 取得完整响应，不主动循环调用 Next。
// 流打开成功后无论 Result 成功或失败都会调用 Close；当 Result 已返回错误时优先保留该错误。
func Complete(ctx context.Context, c Chat, target provider.Target, req chat.Request) (resp chat.Response, err error) {
	opName := string(target.Operation)
	if opName == "" {
		opName = string(provider.OperationChat)
	}
	if c == nil {
		return chat.Response{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         "api.Complete",
			ProviderID: target.ProviderID,
			Model:      req.Model,
			Operation:  opName,
			Message:    "chat adapter must not be nil",
		}
	}

	stream, err := c.Stream(ctx, target, req)
	if err != nil {
		return chat.Response{}, err
	}
	if stream == nil {
		return chat.Response{}, &aierr.Error{
			Kind:       aierr.KindTransport,
			Op:         "api.Complete",
			ProviderID: target.ProviderID,
			Model:      req.Model,
			Operation:  opName,
			Message:    "chat adapter returned nil stream",
		}
	}

	defer func() {
		if closeErr := stream.Close(); err == nil {
			err = closeErr
		}
	}()
	return stream.Result()
}
