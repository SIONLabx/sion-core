// 文本、推理、工具、用量与终止事件。

package chat

import "github.com/SIONLabx/sion-core/ai/usage"

// EventKind 表示对话流事件的具体种类。
type EventKind string

const (
	EventContentStart  EventKind = "content_start"   // 某个位置的内容块开始生成（ContentText 或 ContentToolCall）
	EventTextDelta     EventKind = "text_delta"      // 文本内容块收到一段新增文字
	EventToolCallDelta EventKind = "tool_call_delta" // 工具调用内容块收到元信息更新或一段原始参数字符串分片
	EventUsage         EventKind = "usage"           // 收到本次请求的最新用量快照（非增量差值）
	EventDone          EventKind = "done"            // 流按协议成功完成（与 error 互斥，必为最后一条事件）
	EventError         EventKind = "error"           // 流在打开后读取、解析或取消失败（与 done 互斥，必为最后一条事件）
)

// Event 表示对话流在单次迭代步中向调用方暴露的一条类型化事件。
// 各事件仅填写与自身 Kind 对应的字段；未开始、已耗尽、已调用 Result 或已 Close 后为零值 Event{}。
type Event struct {
	Kind            EventKind    // 事件种类
	ContentIndex    int          // 内容块在最终 Message.Content 中的位置（从 0 开始，content_start / text_delta / tool_call_delta 使用）
	ContentType     ContentType  // 内容块类型（content_start 使用）
	TextDelta       string       // 新增文本片段（text_delta 使用，保留原始首尾空白）
	ToolCallIndex   int          // 工具调用在当前响应工具列表中的序号（从 0 开始，工具块的 content_start 与 tool_call_delta 使用）
	ToolCallID      string       // 工具调用唯一标识（工具块的 content_start 与 tool_call_delta 在已知时填充）
	ToolCallName    string       // 目标工具名称（工具块的 content_start 与 tool_call_delta 在已知时填充）
	ArgumentsDelta  string       // 原始参数 JSON 字符串增量（tool_call_delta 使用；仅供展示，不可当作可执行参数）
	Usage           *usage.Usage // 当前请求的最新用量快照（usage 使用；不得当作增量与前次快照相加）
	FinishReason    FinishReason // 归一化完成原因（done 使用）
	RawFinishReason string       // 上游原始完成原因字符串（done 使用）
	Err             error        // 流中途终止错误（error 使用，与 Result 返回的错误一致）
}
