// 每次运行独立的消息、回合、工具状态与逐次/汇总用量。

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// runState 保存单次 Agent.Run 内部私有的可变运行状态，绝不挂在共享 Agent 或 ModelCaller 上。
type runState struct {
	runID           string
	eventSeq        int64
	model           string
	provider        string
	messages        []chat.Message
	tools           []chat.Tool
	seenToolCallIDs map[string]struct{}
	toolResults     []ToolCallRecord
	callUsages      []CallUsageRecord
	toolUsages      []ToolUsageRecord
	lastResponse    *chat.Response
	partialResponse *chat.Response
	modelCallCount  int
	toolCallCount   int
}

func newRunState(runID string, req chat.Request, tools []chat.Tool) *runState {
	seenIDs := make(map[string]struct{})
	for i := range req.Messages {
		msg := &req.Messages[i]
		if msg.Role != chat.RoleAssistant {
			continue
		}
		for bi := range msg.Content {
			block := &msg.Content[bi]
			if block.Type == chat.ContentToolCall && block.ToolCall != nil && block.ToolCall.ID != "" {
				seenIDs[block.ToolCall.ID] = struct{}{}
			}
		}
	}

	return &runState{
		runID:           runID,
		model:           req.Model,
		provider:        req.Provider,
		messages:        cloneMessages(req.Messages),
		tools:           cloneTools(tools),
		seenToolCallIDs: seenIDs,
	}
}

// emit 为事件分配本次运行内严格单调递增的序号，并在配置了 Observer 时传入深拷贝只读快照。
func (s *runState) emit(ctx context.Context, observer Observer, ev Event) {
	s.eventSeq++
	if observer == nil {
		return
	}
	ev.RunID = s.runID
	ev.Sequence = s.eventSeq
	observer(ctx, cloneEvent(ev))
}

func (s *runState) nextRequest() chat.Request {
	req := chat.Request{
		Model:    s.model,
		Provider: s.provider,
		Messages: cloneMessages(s.messages),
	}
	if len(s.tools) > 0 {
		req.Tools = cloneTools(s.tools)
	}
	return req
}

// buildContextView 生成即将发起的下一次模型请求所用的只读深拷贝快照，供 PrepareContext 使用。
func (s *runState) buildContextView(nextTurnIdx int) ContextView {
	callUsages := cloneCallUsageRecords(s.callUsages)
	summary := summarizeCallUsages(callUsages)
	known := usage.Usage{}
	if cloned := cloneUsage(&summary.KnownUsage); cloned != nil {
		known = *cloned
	}
	return ContextView{
		RunID:      s.runID,
		TurnIndex:  nextTurnIdx,
		Provider:   s.provider,
		Model:      s.model,
		Messages:   cloneMessages(s.messages),
		Tools:      cloneTools(s.tools),
		KnownUsage: known,
	}
}

// beginModelCall 在每次实际发起模型请求时建立对应的单槽位用量记录。
func (s *runState) beginModelCall(modelCallIdx int, reqModel string) {
	s.callUsages = append(s.callUsages, CallUsageRecord{
		ModelCallIndex: modelCallIdx,
		Model:          reqModel,
		Status:         UsageStatusMissing,
	})
}

// updateModelCallUsage 将同一请求观测到的累计用量快照合并到对应槽位，绝不为同一请求重复累加或新增记录。
func (s *runState) updateModelCallUsage(modelCallIdx int, next *usage.Usage, diags []chat.Diagnostic) {
	if modelCallIdx <= 0 || modelCallIdx > len(s.callUsages) {
		return
	}
	rec := &s.callUsages[modelCallIdx-1]
	cleanNext, sanitizeDiags := sanitizeUsage(next)
	rec.Diagnostics = appendUniqueDiagnostics(rec.Diagnostics, diags)
	rec.Diagnostics = appendUniqueDiagnostics(rec.Diagnostics, sanitizeDiags)
	rec.Usage = mergeUsageSnapshot(rec.Usage, cleanNext)
	rec.Status = evaluateCallUsageStatus(rec.Usage, rec.Diagnostics, rec.ResponseComplete)
}

// finalizeModelCall 在单次模型请求结束（正常、截断、取消或报错）时封存该次记录，并返回经非负清洗后的响应快照。
func (s *runState) finalizeModelCall(
	modelCallIdx int,
	resp *chat.Response,
	responseComplete bool,
	callErr error,
) chat.Response {
	var cleanedResp chat.Response
	if resp != nil {
		cleanedResp = cloneResponse(*resp)
		if cleanedResp.Usage != nil {
			cleanUsage, sanitizeDiags := sanitizeUsage(cleanedResp.Usage)
			cleanedResp.Usage = cleanUsage
			cleanedResp.Diagnostics = appendUniqueDiagnostics(cleanedResp.Diagnostics, sanitizeDiags)
		}
	}

	if modelCallIdx <= 0 || modelCallIdx > len(s.callUsages) {
		return cleanedResp
	}
	rec := &s.callUsages[modelCallIdx-1]
	rec.ResponseComplete = responseComplete
	if resp != nil {
		if cleanedResp.ID != "" {
			rec.ResponseID = cleanedResp.ID
		}
		if cleanedResp.RequestID != "" {
			rec.RequestID = cleanedResp.RequestID
		}
		if cleanedResp.Model != "" {
			rec.Model = cleanedResp.Model
		}
		rec.Diagnostics = appendUniqueDiagnostics(rec.Diagnostics, cleanedResp.Diagnostics)
		rec.Usage = mergeUsageSnapshot(rec.Usage, cleanedResp.Usage)
	}
	if rec.RequestID == "" && callErr != nil {
		var aiErr *aierr.Error
		if errors.As(callErr, &aiErr) && aiErr.RequestID != "" {
			rec.RequestID = aiErr.RequestID
		}
	}
	rec.Status = evaluateCallUsageStatus(rec.Usage, rec.Diagnostics, rec.ResponseComplete)
	return cleanedResp
}

// recordToolUsage 仅在工具显式上报了 ToolResult.Usage 时独立记录工具内部用量，未上报的工具绝不推断或补零。
func (s *runState) recordToolUsage(modelCallIdx int, outcome ToolCallOutcome) {
	if outcome.Result.Usage == nil {
		return
	}
	s.toolUsages = append(s.toolUsages, ToolUsageRecord{
		ModelCallIndex: modelCallIdx,
		ToolCallID:     outcome.ToolCallID,
		ToolName:       outcome.ToolName,
		Usage:          *cloneUsage(outcome.Result.Usage),
		Diagnostics:    slices.Clone(outcome.UsageDiagnostics),
	})
}

func (s *runState) buildResult(reason StopReason) RunResult {
	var lastResp *chat.Response
	if s.lastResponse != nil {
		copied := cloneResponse(*s.lastResponse)
		lastResp = &copied
	}
	var partialResp *chat.Response
	if s.partialResponse != nil {
		copied := cloneResponse(*s.partialResponse)
		partialResp = &copied
	}
	callUsages := cloneCallUsageRecords(s.callUsages)
	toolUsages := cloneToolUsageRecords(s.toolUsages)
	return RunResult{
		RunID:           s.runID,
		StopReason:      reason,
		LastResponse:    lastResp,
		PartialResponse: partialResp,
		Messages:        cloneMessages(s.messages),
		ToolResults:     cloneToolCallRecords(s.toolResults),
		CallUsages:      callUsages,
		Usage:           summarizeCallUsages(callUsages),
		ToolUsages:      toolUsages,
		ToolKnownUsage:  summarizeToolUsages(toolUsages),
		ModelCallCount:  s.modelCallCount,
		ToolCallCount:   s.toolCallCount,
	}
}

// sanitizeUsage 深拷贝 Usage 并将任何非法负数计数置为 nil，同时生成非致命 Diagnostic，保证不阻断正常循环也不污染累计值。
func sanitizeUsage(u *usage.Usage) (*usage.Usage, []chat.Diagnostic) {
	if u == nil {
		return nil, nil
	}
	out := cloneUsage(u)
	var diags []chat.Diagnostic
	checkField := func(ptr **int64, fieldName string) {
		if *ptr != nil && **ptr < 0 {
			diags = append(diags, chat.Diagnostic{
				Code:   "usage.invalid_count",
				Field:  "usage." + fieldName,
				Reason: fmt.Sprintf("usage.%s must be >= 0, got %d", fieldName, **ptr),
			})
			*ptr = nil
		}
	}
	checkField(&out.InputTokens, "InputTokens")
	checkField(&out.OutputTokens, "OutputTokens")
	checkField(&out.TotalTokens, "TotalTokens")
	checkField(&out.CacheReadTokens, "CacheReadTokens")
	checkField(&out.CacheWriteTokens, "CacheWriteTokens")
	checkField(&out.ReasoningTokens, "ReasoningTokens")
	checkField(&out.GeneratedImages, "GeneratedImages")
	return out, diags
}

func mergeUsageSnapshot(cur, next *usage.Usage) *usage.Usage {
	if next == nil {
		return cloneUsage(cur)
	}
	if cur == nil {
		return cloneUsage(next)
	}
	merged := cloneUsage(cur)
	if next.InputTokens != nil {
		merged.InputTokens = cloneInt64Ptr(next.InputTokens)
	}
	if next.OutputTokens != nil {
		merged.OutputTokens = cloneInt64Ptr(next.OutputTokens)
	}
	if next.TotalTokens != nil {
		merged.TotalTokens = cloneInt64Ptr(next.TotalTokens)
	}
	if next.CacheReadTokens != nil {
		merged.CacheReadTokens = cloneInt64Ptr(next.CacheReadTokens)
	}
	if next.CacheWriteTokens != nil {
		merged.CacheWriteTokens = cloneInt64Ptr(next.CacheWriteTokens)
	}
	if next.ReasoningTokens != nil {
		merged.ReasoningTokens = cloneInt64Ptr(next.ReasoningTokens)
	}
	if next.GeneratedImages != nil {
		merged.GeneratedImages = cloneInt64Ptr(next.GeneratedImages)
	}
	if len(next.Raw) > 0 {
		merged.Raw = bytes.Clone(next.Raw)
	}
	return merged
}

func hasAnyUsageCount(u *usage.Usage) bool {
	if u == nil {
		return false
	}
	return u.InputTokens != nil ||
		u.OutputTokens != nil ||
		u.TotalTokens != nil ||
		u.CacheReadTokens != nil ||
		u.CacheWriteTokens != nil ||
		u.ReasoningTokens != nil ||
		u.GeneratedImages != nil
}

func hasUsageDiagnostic(diags []chat.Diagnostic) bool {
	for i := range diags {
		d := &diags[i]
		if strings.HasPrefix(d.Code, "usage.") || d.Field == "usage" || strings.HasPrefix(d.Field, "usage.") {
			return true
		}
	}
	return false
}

func evaluateCallUsageStatus(u *usage.Usage, diags []chat.Diagnostic, responseComplete bool) UsageStatus {
	if !hasAnyUsageCount(u) {
		return UsageStatusMissing
	}
	if !responseComplete || hasUsageDiagnostic(diags) || u.InputTokens == nil || u.OutputTokens == nil {
		return UsageStatusPartial
	}
	return UsageStatusComplete
}

func summarizeCallUsages(records []CallUsageRecord) UsageSummary {
	totalCalls := len(records)
	sumField := func(extract func(*usage.Usage) *int64) (*int64, UsageFieldCoverage, bool) {
		var sum int64
		var reported int
		var overflowed bool
		for i := range records {
			if records[i].Usage == nil {
				continue
			}
			valPtr := extract(records[i].Usage)
			if valPtr == nil {
				continue
			}
			reported++
			if !overflowed {
				if next, ok := addCheckedInt64(sum, *valPtr); ok {
					sum = next
				} else {
					overflowed = true
				}
			}
		}
		cov := UsageFieldCoverage{
			ReportedCalls: reported,
			TotalCalls:    totalCalls,
			Complete:      totalCalls > 0 && reported == totalCalls && !overflowed,
		}
		if reported == 0 || overflowed {
			return nil, cov, overflowed
		}
		return &sum, cov, false
	}

	var known usage.Usage
	var cov UsageCoverage
	var anyOverflow bool
	combine := func(dst **int64, dstCov *UsageFieldCoverage, extract func(*usage.Usage) *int64) {
		val, fieldCov, overflowed := sumField(extract)
		*dst = val
		*dstCov = fieldCov
		if overflowed {
			anyOverflow = true
		}
	}

	combine(&known.InputTokens, &cov.InputTokens, func(u *usage.Usage) *int64 { return u.InputTokens })
	combine(&known.OutputTokens, &cov.OutputTokens, func(u *usage.Usage) *int64 { return u.OutputTokens })
	combine(&known.TotalTokens, &cov.TotalTokens, func(u *usage.Usage) *int64 { return u.TotalTokens })
	combine(&known.CacheReadTokens, &cov.CacheReadTokens, func(u *usage.Usage) *int64 { return u.CacheReadTokens })
	combine(&known.CacheWriteTokens, &cov.CacheWriteTokens, func(u *usage.Usage) *int64 { return u.CacheWriteTokens })
	combine(&known.ReasoningTokens, &cov.ReasoningTokens, func(u *usage.Usage) *int64 { return u.ReasoningTokens })
	combine(&known.GeneratedImages, &cov.GeneratedImages, func(u *usage.Usage) *int64 { return u.GeneratedImages })

	if totalCalls == 0 {
		return UsageSummary{
			Status:     UsageStatusMissing,
			Complete:   false,
			KnownUsage: known,
			Coverage:   cov,
		}
	}

	allComplete := !anyOverflow
	allMissing := true
	for i := range records {
		if records[i].Status != UsageStatusComplete {
			allComplete = false
		}
		if records[i].Status != UsageStatusMissing {
			allMissing = false
		}
	}

	status := UsageStatusPartial
	switch {
	case allMissing:
		status = UsageStatusMissing
	case allComplete:
		status = UsageStatusComplete
	}

	return UsageSummary{
		Status:     status,
		Complete:   allComplete,
		KnownUsage: known,
		Coverage:   cov,
	}
}

func summarizeToolUsages(records []ToolUsageRecord) *usage.Usage {
	if len(records) == 0 {
		return nil
	}
	sumToolField := func(extract func(*usage.Usage) *int64) *int64 {
		var sum int64
		var reported int
		for i := range records {
			valPtr := extract(&records[i].Usage)
			if valPtr == nil {
				continue
			}
			reported++
			next, ok := addCheckedInt64(sum, *valPtr)
			if !ok {
				return nil
			}
			sum = next
		}
		if reported == 0 {
			return nil
		}
		return &sum
	}

	known := usage.Usage{
		InputTokens:      sumToolField(func(u *usage.Usage) *int64 { return u.InputTokens }),
		OutputTokens:     sumToolField(func(u *usage.Usage) *int64 { return u.OutputTokens }),
		TotalTokens:      sumToolField(func(u *usage.Usage) *int64 { return u.TotalTokens }),
		CacheReadTokens:  sumToolField(func(u *usage.Usage) *int64 { return u.CacheReadTokens }),
		CacheWriteTokens: sumToolField(func(u *usage.Usage) *int64 { return u.CacheWriteTokens }),
		ReasoningTokens:  sumToolField(func(u *usage.Usage) *int64 { return u.ReasoningTokens }),
		GeneratedImages:  sumToolField(func(u *usage.Usage) *int64 { return u.GeneratedImages }),
	}
	if !hasAnyUsageCount(&known) {
		return nil
	}
	return &known
}

func addCheckedInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func appendUniqueDiagnostics(dst, extra []chat.Diagnostic) []chat.Diagnostic {
	if len(extra) == 0 {
		return dst
	}
	out := slices.Clone(dst)
	for i := range extra {
		if !slices.Contains(out, extra[i]) {
			out = append(out, extra[i])
		}
	}
	return out
}

func cloneCallUsageRecord(rec CallUsageRecord) CallUsageRecord {
	out := rec
	out.Usage = cloneUsage(rec.Usage)
	out.Diagnostics = slices.Clone(rec.Diagnostics)
	return out
}

func cloneCallUsageRecords(records []CallUsageRecord) []CallUsageRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]CallUsageRecord, len(records))
	for i, rec := range records {
		out[i] = cloneCallUsageRecord(rec)
	}
	return out
}

func cloneToolUsageRecord(rec ToolUsageRecord) ToolUsageRecord {
	out := rec
	if cloned := cloneUsage(&rec.Usage); cloned != nil {
		out.Usage = *cloned
	}
	out.Diagnostics = slices.Clone(rec.Diagnostics)
	return out
}

func cloneToolUsageRecords(records []ToolUsageRecord) []ToolUsageRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]ToolUsageRecord, len(records))
	for i, rec := range records {
		out[i] = cloneToolUsageRecord(rec)
	}
	return out
}

func cloneToolCallRecord(rec ToolCallRecord) ToolCallRecord {
	out := rec
	out.Result.Content = cloneContentBlocks(rec.Result.Content)
	out.Result.Usage = cloneUsage(rec.Result.Usage)
	return out
}

func cloneToolCallRecords(records []ToolCallRecord) []ToolCallRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]ToolCallRecord, len(records))
	for i, rec := range records {
		out[i] = cloneToolCallRecord(rec)
	}
	return out
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneUsage(u *usage.Usage) *usage.Usage {
	if u == nil {
		return nil
	}
	return &usage.Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		TotalTokens:      cloneInt64Ptr(u.TotalTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheWriteTokens),
		ReasoningTokens:  cloneInt64Ptr(u.ReasoningTokens),
		GeneratedImages:  cloneInt64Ptr(u.GeneratedImages),
		Raw:              bytes.Clone(u.Raw),
	}
}

func cloneContentBlock(b chat.ContentBlock) chat.ContentBlock {
	out := b
	if b.ToolCall != nil {
		tcCopy := *b.ToolCall
		tcCopy.Arguments = bytes.Clone(b.ToolCall.Arguments)
		out.ToolCall = &tcCopy
	}
	return out
}

func cloneContentBlocks(blocks []chat.ContentBlock) []chat.ContentBlock {
	if blocks == nil {
		return nil
	}
	out := make([]chat.ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = cloneContentBlock(b)
	}
	return out
}

func cloneMessage(m chat.Message) chat.Message {
	out := m
	out.Content = cloneContentBlocks(m.Content)
	return out
}

func cloneTools(tools []chat.Tool) []chat.Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]chat.Tool, len(tools))
	for i, tool := range tools {
		out[i] = cloneDeclaration(tool)
	}
	return out
}

func cloneMessages(msgs []chat.Message) []chat.Message {
	if msgs == nil {
		return nil
	}
	out := make([]chat.Message, len(msgs))
	for i, m := range msgs {
		out[i] = cloneMessage(m)
	}
	return out
}

func cloneResponse(r chat.Response) chat.Response {
	out := r
	if r.Message != nil {
		msgCopy := cloneMessage(*r.Message)
		out.Message = &msgCopy
	}
	out.Usage = cloneUsage(r.Usage)
	out.Diagnostics = slices.Clone(r.Diagnostics)
	return out
}

func hasPartialResponseData(r chat.Response) bool {
	return r.Message != nil ||
		r.Usage != nil ||
		r.ID != "" ||
		r.RequestID != "" ||
		r.Model != "" ||
		r.FinishReason != "" ||
		r.RawFinishReason != "" ||
		len(r.Diagnostics) > 0
}
