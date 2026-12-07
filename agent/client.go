// Runtime 需要的最小模型调用接口。

package agent

import (
	"context"
	"reflect"

	"github.com/SIONLabx/sion-core/ai/chat"
)

// ModelCaller 定义 Agent Runtime 发起单次模型对话请求所需的最小接口。
// 接口归使用者 agent 所有；*ai.Client 天然隐式满足该签名，使 agent 无需导入 ai 入口包或任何协议实现。
type ModelCaller interface {
	Chat(ctx context.Context, req chat.Request) (chat.Response, error)
}

// StreamModelCaller 是可选的模型流式对话扩展接口。
// *ai.Client 同时满足 ModelCaller 与 StreamModelCaller；仅测试非流式逻辑的模拟调用器只需实现 ModelCaller。
type StreamModelCaller interface {
	ModelCaller
	StreamChat(ctx context.Context, req chat.Request) (chat.Stream, error)
}

// ModelCallerFunc 将普通函数适配为 ModelCaller，便于在测试中编写脚本化模拟模型。
type ModelCallerFunc func(ctx context.Context, req chat.Request) (chat.Response, error)

// Chat 调用底层函数完成一次模型请求。
func (f ModelCallerFunc) Chat(ctx context.Context, req chat.Request) (chat.Response, error) {
	return f(ctx, req)
}

// isNilModelCaller 检查接口本身是否为 nil，或是否包装了值为 nil 的指针、函数等引用类型。
func isNilModelCaller(c ModelCaller) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	switch v.Kind() {
	case reflect.Pointer, reflect.Func, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}
