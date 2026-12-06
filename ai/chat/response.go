// 完整结果、usage、元信息与转换诊断。

package chat

import "github.com/SIONLabx/sion-core/ai/usage"

type Response struct {
	ID              string       `json:"id"`                //响应ID，可空
	RequestID       string       `json:"request_id"`        //请求ID，可空
	Model           string       `json:"model"`             //上游实际返回的模型 ID，未报告时为空
	Message         *Message     `json:"message"`           //响应的消息，可空
	FinishReason    FinishReason `json:"finish_reason"`     //兼容不同模型的完成原因，可空
	RawFinishReason string       `json:"raw_finish_reason"` //原始模型完成原因，可空
	Usage           *usage.Usage `json:"usage"`             //用量，可空
	Diagnostics     []Diagnostic `json:"diagnostics"`       //不阻断正常结果的提示，例如某个 usage 计数不可用；nil 或空列表表示没有这类提示
}

type FinishReason string

const (
	FinishReasonStop          FinishReason = "stop"           // 正常结束
	FinishReasonContentFilter FinishReason = "content_filter" // 内容过滤
	FinishReasonToolCalls     FinishReason = "tool_calls"     // 工具调用
	FinishReasonLength        FinishReason = "length"         // 输出内容超过长度限制，因此被截断
	FinishReasonUnknown       FinishReason = "unknown"        // 未知原因
)

type Diagnostic struct {
	Code   string `json:"code"`   // 错误码
	Field  string `json:"field"`  // 字段名
	Reason string `json:"reason"` // 原因
}

// CanExecuteToolCalls 判断整条响应是否处于允许进入本地工具调度执行的完整终态。
// 仅当 FinishReason == FinishReasonToolCalls 且 Assistant 消息中存在至少一个通过 IsExecutable 校验的工具调用时返回 true；
// 若响应因输出长度截断（FinishReasonLength）、内容过滤或流中途失败结束，即使个别参数字符串看似合法 JSON 也一律返回 false。
func (r *Response) CanExecuteToolCalls() bool {
	if r == nil || r.FinishReason != FinishReasonToolCalls || r.Message == nil || r.Message.Role != RoleAssistant {
		return false
	}
	for i := range r.Message.Content {
		block := &r.Message.Content[i]
		if block.Type == ContentToolCall && block.ToolCall.IsExecutable(r.FinishReason) {
			return true
		}
	}
	return false
}
