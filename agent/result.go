// 停止原因、完整/部分结果与逐次/累计用量。

package agent

import "github.com/SIONLabx/sion-core/ai/chat"

// StopReason 表示一次 Agent.Run 结束时的确切停止原因。
type StopReason string

const (
	StopReasonCompleted          StopReason = "completed"            // 模型正常返回最终文本回答，无待执行工具
	StopReasonToolCallsPending   StopReason = "tool_calls_pending"   // 模型提出了工具调用，尚未执行
	StopReasonOutputLimit        StopReason = "output_limit"         // 模型输出因长度上限（FinishReasonLength）被截断
	StopReasonInvalidModelOutput StopReason = "invalid_model_output" // 模型返回内容过滤、缺失消息、重复工具 ID 或自相矛盾的结束状态
	StopReasonMaxModelCalls      StopReason = "max_model_calls"      // 达到最大模型调用次数预算上限
	StopReasonMaxToolCalls       StopReason = "max_tool_calls"       // 剩余工具执行次数预算不足以容纳当前批次计划执行的 Handler
	StopReasonCanceled           StopReason = "canceled"             // 运行因 context.Canceled 取消
	StopReasonDeadlineExceeded   StopReason = "deadline_exceeded"    // 运行因 context.DeadlineExceeded 超时
	StopReasonModelError         StopReason = "model_error"          // 模型调用发生传输、鉴权、HTTP 或解码失败
)

// ToolCallRecord 记录一次 Run 中已完成处理的单个工具调用结果及其所属模型调用序号。
type ToolCallRecord struct {
	ModelCallIndex int        `json:"model_call_index"` // 触发本次工具调用的模型请求序号（从 1 开始，与当时 ModelCallCount 一致）
	ToolCallID     string     `json:"tool_call_id"`     // 关联的模型 ToolCall.ID
	ToolName       string     `json:"tool_name"`        // 目标工具名称
	Result         ToolResult `json:"result"`           // 工具执行结果（含 Content、IsError 与调用方私有 Details）
	IsError        bool       `json:"is_error"`         // 是否为失败结果（未知工具、参数校验失败或业务错误均为 true）
	Executed       bool       `json:"executed"`         // 是否实际调用了本地 Handler（未知工具或参数校验失败时为 false）
}

// RunResult 保存一次 Agent.Run 停止时的完整或部分运行结果快照。
// 当运行中途因取消、超时、预算上限、模型错误或异常模型输出停止时，仍会返回已产生的历史拷贝、工具结果、计数与 PartialResponse。
type RunResult struct {
	StopReason      StopReason       `json:"stop_reason"`                // 本次运行停止的确切原因
	LastResponse    *chat.Response   `json:"last_response,omitempty"`    // 最近一次完整返回的模型响应（不保证是最终答案）
	PartialResponse *chat.Response   `json:"partial_response,omitempty"` // 模型调用失败或中断时附带的部分响应快照（若存在）
	Messages        []chat.Message   `json:"messages,omitempty"`         // 截止停止时的独立有序消息历史（含初始输入、完整 Assistant 消息及已落地的工具结果）
	ToolResults     []ToolCallRecord `json:"tool_results,omitempty"`     // 按执行顺序记录的已完成工具结果（含所属模型序号与私有 Details）
	ModelCallCount  int              `json:"model_call_count"`           // 本次运行实际已向 ModelCaller 发起的调用次数
	ToolCallCount   int              `json:"tool_call_count"`            // 本次运行实际已调用本地工具 Handler 的次数
}
