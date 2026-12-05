// 对话协议接口，以及消费流取得完整响应的辅助函数。

package api

import (
	"context"

	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

type Chat interface {
	Stream(ctx context.Context, target provider.Target, req chat.Request) (chat.Stream, error)
}

func Complete(ctx context.Context, c Chat, target provider.Target, req chat.Request) (resp chat.Response, err error) {
	stream, err := c.Stream(ctx, target, req)
	if err != nil {
		return chat.Response{}, err
	}
	defer func() {
		if closeErr := stream.Close(); err == nil {
			err = closeErr
		}
	}()
	return stream.Result()
}
