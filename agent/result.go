// 停止原因、完整/部分结果与逐次/累计用量。

package agent

import (
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// StopReason 表示一次 Agent.Run 结束时的确切停止原因。
type StopReason string

const (
	StopReasonCompleted               StopReason = "completed"                 // 模型正常返回最终文本回答，无待执行工具
	StopReasonToolCallsPending        StopReason = "tool_calls_pending"        // 模型提出了工具调用，尚未执行
	StopReasonOutputLimit             StopReason = "output_limit"              // 模型输出因长度上限（FinishReasonLength）被截断
	StopReasonInvalidModelOutput      StopReason = "invalid_model_output"      // 模型返回内容过滤、缺失消息、重复工具 ID 或自相矛盾的结束状态
	StopReasonMaxModelCalls           StopReason = "max_model_calls"           // 达到最大模型调用次数预算上限
	StopReasonMaxToolCalls            StopReason = "max_tool_calls"            // 剩余工具执行次数预算不足以容纳当前批次计划执行的 Handler
	StopReasonCanceled                StopReason = "canceled"                  // 运行因 context.Canceled 取消
	StopReasonDeadlineExceeded        StopReason = "deadline_exceeded"         // 运行因 context.DeadlineExceeded 超时
	StopReasonModelError              StopReason = "model_error"               // 模型调用发生传输、鉴权、HTTP 或解码失败
	StopReasonContextPreparationError StopReason = "context_preparation_error" // 请求前上下文准备函数失败或返回非法历史
)

// UsageStatus 表示单次模型请求或整次运行主循环用量的完整性状态。
// 注意：模型响应本身是否正常完成（ResponseComplete）与用量统计是否完整（UsageStatus）是两个独立维度。
type UsageStatus string

const (
	// UsageStatusComplete 表示请求正常返回、无任何 usage 诊断异常，且完整报告了基础输入与输出计数（InputTokens 与 OutputTokens）。
	UsageStatusComplete UsageStatus = "complete"
	// UsageStatusPartial 表示已获得至少一个可用非负计数，但响应未完整结束、存在 usage 诊断降级、缺少基础输入/输出计数，或跨轮汇总中仅有部分请求完整。
	UsageStatusPartial UsageStatus = "partial"
	// UsageStatusMissing 表示未获得任何可用计数字段（如 Usage 为 nil、所有计数字段均为 nil，或尚未实际发起模型请求）。
	UsageStatusMissing UsageStatus = "missing"
)

// CallUsageRecord 按实际向 ModelCaller 发起请求的顺序一对一保存每次请求的用量、追溯标识与完整性状态。
// 失败或中断的请求同样生成记录，因此 len(CallUsages) 恒等于 ModelCallCount。
type CallUsageRecord struct {
	ModelCallIndex   int               `json:"model_call_index"`      // 实际模型请求序号（从 1 开始，与当时 ModelCallCount 一致）
	ResponseID       string            `json:"response_id,omitempty"` // 上游响应 ID（若已获得）
	RequestID        string            `json:"request_id,omitempty"`  // 上游请求 ID（来自响应或调用错误，便于排障追溯）
	Model            string            `json:"model,omitempty"`       // 上游实际响应模型 ID（未返回时保留本次请求的 Model）
	Usage            *usage.Usage      `json:"usage,omitempty"`       // 本次请求的用量快照；未报告时保持 nil，绝不填零值
	Status           UsageStatus       `json:"status"`                // 本次请求用量的完整性状态：complete / partial / missing
	ResponseComplete bool              `json:"response_complete"`     // 本次模型响应本身是否完整返回（未因网络错误或取消中断）
	Diagnostics      []chat.Diagnostic `json:"diagnostics,omitempty"` // 本次响应携带或 Runtime 用量清洗产生的非致命诊断
}

// UsageFieldCoverage 描述单个统一计数字段在本次运行全部实际模型请求中的覆盖情况。
type UsageFieldCoverage struct {
	ReportedCalls int  `json:"reported_calls"` // 明确报告了该字段合法非负值的模型请求次数
	TotalCalls    int  `json:"total_calls"`    // 本次运行实际发起的模型请求总次数（即 ModelCallCount）
	Complete      bool `json:"complete"`       // 当且仅当 TotalCalls > 0、ReportedCalls == TotalCalls 且无溢出等汇总异常时为 true
}

// UsageCoverage 分别展示七个统一用量计数字段各自的覆盖情况，避免因存在 TotalTokens 就误判全部明细完整。
type UsageCoverage struct {
	InputTokens      UsageFieldCoverage `json:"input_tokens"`
	OutputTokens     UsageFieldCoverage `json:"output_tokens"`
	TotalTokens      UsageFieldCoverage `json:"total_tokens"`
	CacheReadTokens  UsageFieldCoverage `json:"cache_read_tokens"`
	CacheWriteTokens UsageFieldCoverage `json:"cache_write_tokens"`
	ReasoningTokens  UsageFieldCoverage `json:"reasoning_tokens"`
	GeneratedImages  UsageFieldCoverage `json:"generated_images"`
}

// UsageSummary 汇总一次 Run 主循环全部模型请求的已知用量小计与完整性结论。
type UsageSummary struct {
	Status     UsageStatus   `json:"status"`      // 整体状态：0 次调用或全 missing 为 missing；全 complete 且无溢出为 complete；其余为 partial
	Complete   bool          `json:"complete"`    // 当且仅当 TotalCalls > 0 且所有实际请求的 Status 均为 complete（且无汇总溢出）时为 true
	KnownUsage usage.Usage   `json:"known_usage"` // 各字段已知值独立相加的小计；0 次报告保持 nil，子明细不重复加到父计数
	Coverage   UsageCoverage `json:"coverage"`    // 七个计数字段各自的逐字段覆盖详情
}

// ToolUsageRecord 独立保存单个工具在 ToolResult.Usage 中显式上报的内部模型或生图用量。
type ToolUsageRecord struct {
	ModelCallIndex int               `json:"model_call_index"`      // 触发该工具的所属模型请求序号
	ToolCallID     string            `json:"tool_call_id"`          // 关联的模型 ToolCall.ID
	ToolName       string            `json:"tool_name"`             // 目标工具名称
	Usage          usage.Usage       `json:"usage"`                 // 工具显式上报并经非负清洗后的用量快照
	Diagnostics    []chat.Diagnostic `json:"diagnostics,omitempty"` // 工具上报负数计数被降级为 nil 时保留的非致命诊断
}

// ToolCallRecord 记录一次 Run 中已完成处理的单个工具调用结果及其所属模型调用序号。
type ToolCallRecord struct {
	ModelCallIndex int        `json:"model_call_index"` // 触发本次工具调用的模型请求序号（从 1 开始，与当时 ModelCallCount 一致）
	ToolCallID     string     `json:"tool_call_id"`     // 关联的模型 ToolCall.ID
	ToolName       string     `json:"tool_name"`        // 目标工具名称
	Result         ToolResult `json:"result"`           // 工具执行结果（含 Content、IsError、私有 Details 与显式 Usage）
	IsError        bool       `json:"is_error"`         // 是否为失败结果（未知工具、参数校验失败或业务错误均为 true）
	Executed       bool       `json:"executed"`         // 是否实际调用了本地 Handler（未知工具或参数校验失败时为 false）
}

// RunResult 保存一次 Agent.Run 停止时的完整或部分运行结果快照。
// 当运行中途因取消、超时、预算上限、模型错误或异常模型输出停止时，仍会返回已产生的历史拷贝、工具结果、计数、逐次与汇总用量以及 PartialResponse。
type RunResult struct {
	RunID           string            `json:"run_id,omitempty"`           // 本次运行的稳定标识（与 Observer 收到的所有 Event.RunID 一致）
	StopReason      StopReason        `json:"stop_reason"`                // 本次运行停止的确切原因
	LastResponse    *chat.Response    `json:"last_response,omitempty"`    // 最近一次完整返回的模型响应（不保证是最终答案）
	PartialResponse *chat.Response    `json:"partial_response,omitempty"` // 模型调用失败或中断时附带的部分响应快照（若存在）
	Messages        []chat.Message    `json:"messages,omitempty"`         // 截止停止时的独立有序消息历史（含初始输入、完整 Assistant 消息及已落地的工具结果）
	ToolResults     []ToolCallRecord  `json:"tool_results,omitempty"`     // 按执行顺序记录的已完成工具结果（含所属模型序号与私有 Details）
	CallUsages      []CallUsageRecord `json:"call_usages,omitempty"`      // 按实际模型请求顺序保存的逐次用量记录（长度恒等于 ModelCallCount）
	Usage           UsageSummary      `json:"usage"`                      // 主循环模型请求的已知用量小计、整体状态与逐字段覆盖率
	ToolUsages      []ToolUsageRecord `json:"tool_usages,omitempty"`      // 仅收集工具显式上报的内部模型/生图用量记录（与主循环隔离）
	ToolKnownUsage  *usage.Usage      `json:"tool_known_usage,omitempty"` // 工具显式上报用量的字段级独立已知小计（无任何有效上报时为 nil）
	ModelCallCount  int               `json:"model_call_count"`           // 本次运行实际已向 ModelCaller 发起的调用次数
	ToolCallCount   int               `json:"tool_call_count"`            // 本次运行实际已调用本地工具 Handler 的次数
}
