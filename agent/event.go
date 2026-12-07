// Run/Turn/Tool 生命周期事件、单调序号与同步 Observer 快照契约。

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// EventKind 表示一次 Agent.Run 生命周期中的可观察事件类别。
type EventKind string

const (
	EventRunStarted  EventKind = "run_started"  // 本次 Run 已通过静态输入校验并正式开始
	EventTurnStarted EventKind = "turn_started" // 即将发起第 TurnIndex 次模型请求
	EventModel       EventKind = "model_event"  // 模型流增量事件，包装统一 chat.Event（仅 StreamModel 开启时出现）
	EventToolStarted EventKind = "tool_started" // 工具已通过查找与 Schema 校验，即将实际调用本地 Handler
	EventToolEnded   EventKind = "tool_ended"   // 单个工具调用处理结束（含未执行的校验失败、正常/失败结果或取消中止）
	EventTurnEnded   EventKind = "turn_ended"   // 第 TurnIndex 回合（含模型响应及其后工具批次处理）结束
	EventRunEnded    EventKind = "run_ended"    // 本次 Run 返回前的唯一终止事件，携带最终 StopReason 与汇总用量
)

// Observer 是调用方注入的可选同步事件观察函数。
// Runtime 按事件发生的真实顺序在同一 goroutine 内同步调用 Observer；
// event 中的可变切片、字节与指针均为独立深拷贝快照，观察方读取或就地修改它们不会影响运行中的历史与最终结果。
// Observer 应尽快返回并配合 ctx 取消信号，不得用于篡改请求或隐式控制循环。
type Observer func(ctx context.Context, event Event)

// Event 表示一次运行期间发出的单条只读快照事件。
// 为避免 O(N^2) 拷贝开销，单条事件不复制整份对话历史 Messages，仅按事件类别携带关联标识与当次动作负载。
type Event struct {
	RunID      string    `json:"run_id"`                 // 本次运行的稳定标识（与最终 RunResult.RunID 一致）
	Sequence   int64     `json:"sequence"`               // 本次 Run 内从 1 开始严格单调递增的事件序号
	Kind       EventKind `json:"kind"`                   // 事件类别
	TurnIndex  int       `json:"turn_index,omitempty"`   // 所属回合/模型调用序号（从 1 开始；turn_* 与 tool_* 事件非零）
	ToolCallID string    `json:"tool_call_id,omitempty"` // 关联的模型 ToolCall.ID（tool_* 事件非空）
	ToolName   string    `json:"tool_name,omitempty"`    // 目标工具名称（tool_* 事件非空）

	Provider string `json:"provider,omitempty"` // 入口标识（run_started / turn_started / turn_ended 按需携带）
	Model    string `json:"model,omitempty"`    // 模型标识（run_started / turn_started / turn_ended 按需携带）

	// 工具事件负载：tool_started 携带已校验的 ToolArguments；tool_ended 携带执行标记、错误标记与结果快照。
	ToolArguments json.RawMessage `json:"tool_arguments,omitempty"`
	ToolResult    *ToolResult     `json:"tool_result,omitempty"`
	ToolExecuted  *bool           `json:"tool_executed,omitempty"`
	ToolIsError   *bool           `json:"tool_is_error,omitempty"`

	// 模型流增量负载：model_event 包装底层统一 chat.Event 快照（含 Usage 深拷贝）。
	ModelEvent *chat.Event `json:"model_event,omitempty"`

	// 回合结束负载：turn_ended 携带本轮完整 Response 或中断 PartialResponse、当次 CallUsage 与已完成工具数。
	Response        *chat.Response   `json:"response,omitempty"`
	PartialResponse *chat.Response   `json:"partial_response,omitempty"`
	CallUsage       *CallUsageRecord `json:"call_usage,omitempty"`
	TurnToolCount   int              `json:"turn_tool_count,omitempty"`

	// 运行结束负载：run_ended 携带与最终 RunResult 一致的停止原因、计数与用量汇总。
	StopReason     StopReason    `json:"stop_reason,omitempty"`
	Usage          *UsageSummary `json:"usage,omitempty"`
	ToolKnownUsage *usage.Usage  `json:"tool_known_usage,omitempty"`
	ModelCallCount int           `json:"model_call_count,omitempty"`
	ToolCallCount  int           `json:"tool_call_count,omitempty"`

	// Err 在 tool_ended、turn_ended 或 run_ended 因错误或取消终止时保留原始可检查错误。
	Err error `json:"-"`
}

var fallbackRunSeq atomic.Uint64

func generateRunID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "run_" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("run_seq_%d", fallbackRunSeq.Add(1))
}

func boolPtr(v bool) *bool {
	return &v
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneToolResultPtr(r *ToolResult) *ToolResult {
	if r == nil {
		return nil
	}
	out := *r
	out.Content = cloneContentBlocks(r.Content)
	out.Usage = cloneUsage(r.Usage)
	return &out
}

func cloneResponsePtr(r *chat.Response) *chat.Response {
	if r == nil {
		return nil
	}
	copied := cloneResponse(*r)
	return &copied
}

func cloneCallUsagePtr(rec *CallUsageRecord) *CallUsageRecord {
	if rec == nil {
		return nil
	}
	copied := cloneCallUsageRecord(*rec)
	return &copied
}

func cloneUsageSummaryPtr(s *UsageSummary) *UsageSummary {
	if s == nil {
		return nil
	}
	out := *s
	if clonedKnown := cloneUsage(&s.KnownUsage); clonedKnown != nil {
		out.KnownUsage = *clonedKnown
	}
	return &out
}

func cloneChatEventPtr(ev *chat.Event) *chat.Event {
	if ev == nil {
		return nil
	}
	out := *ev
	out.Usage = cloneUsage(ev.Usage)
	return &out
}

func cloneEvent(ev Event) Event {
	out := ev
	out.ToolArguments = bytes.Clone(ev.ToolArguments)
	out.ToolResult = cloneToolResultPtr(ev.ToolResult)
	out.ToolExecuted = cloneBoolPtr(ev.ToolExecuted)
	out.ToolIsError = cloneBoolPtr(ev.ToolIsError)
	out.ModelEvent = cloneChatEventPtr(ev.ModelEvent)
	out.Response = cloneResponsePtr(ev.Response)
	out.PartialResponse = cloneResponsePtr(ev.PartialResponse)
	out.CallUsage = cloneCallUsagePtr(ev.CallUsage)
	out.Usage = cloneUsageSummaryPtr(ev.Usage)
	out.ToolKnownUsage = cloneUsage(ev.ToolKnownUsage)
	return out
}
