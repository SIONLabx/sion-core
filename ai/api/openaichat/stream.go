// OpenAI Chat Completions 的原生增量事件解析与最终结果汇总。

package openaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/internal/sse"
	"github.com/SIONLabx/sion-core/ai/provider"
	"github.com/SIONLabx/sion-core/ai/usage"
)

const streamOp = "openaichat.Stream"

// wireStreamChunk 表示 Chat Completions SSE 流中单条 JSON data 帧的顶层结构。
// Choices 不做初始化兜底，利用 nil（未携带 choices 键）与非 nil 空切片（"choices": []）区分陌生非法事件与合法尾随 usage 帧。
type wireStreamChunk struct {
	ID      string             `json:"id"`
	Model   string             `json:"model"`
	Choices []wireStreamChoice `json:"choices"`
	Usage   json.RawMessage    `json:"usage"`
	Error   *wireErrorBody     `json:"error"`
}

// wireStreamChoice 表示流式帧中的单个候选增量项。
type wireStreamChoice struct {
	Index        int             `json:"index"`
	Delta        *wireChunkDelta `json:"delta"`
	FinishReason *string         `json:"finish_reason"`
	Usage        json.RawMessage `json:"usage"`
}

// wireChunkDelta 表示流式候选中的增量内容，并探测当前阶段尚未接入的协议字段。
type wireChunkDelta struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	Refusal          *string         `json:"refusal"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
	FunctionCall     json.RawMessage `json:"function_call"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	Audio            json.RawMessage `json:"audio"`
}

// wireToolCallDelta 表示流式 delta.tool_calls 数组中的单个工具调用增量项。
type wireToolCallDelta struct {
	Index    *int                       `json:"index"`
	ID       string                     `json:"id"`
	Type     string                     `json:"type"`
	Function *wireToolCallFunctionDelta `json:"function"`
}

// wireToolCallFunctionDelta 表示流式工具调用中的函数名与参数字符串分片。
type wireToolCallFunctionDelta struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type streamBlockKind uint8

const (
	streamBlockText streamBlockKind = iota + 1
	streamBlockToolCall
)

type streamToolCallAcc struct {
	wireIndex    int
	contentIndex int
	id           string
	name         string
	argsBuf      strings.Builder
}

type streamBlockAcc struct {
	kind    streamBlockKind
	textBuf strings.Builder
	toolPos int // 当 kind == streamBlockToolCall 时指向 s.toolCalls 的下标
}

// chatStreamState 保存单次 Chat Completions SSE 流消费过程中的累计快照状态。
type chatStreamState struct {
	ctx        context.Context
	cancel     context.CancelFunc
	statusCode int
	requestID  string
	body       io.ReadCloser
	dec        *sse.Decoder
	target     provider.Target
	reqModel   string

	responseID       string
	responseModel    string
	blocks           []streamBlockAcc
	toolCalls        []streamToolCallAcc
	toolCallIndexMap map[int]int
	toolCallIDMap    map[string]int
	hasFinishReason  bool
	finishReason     chat.FinishReason
	rawFinishReason  string
	usage            *usage.Usage
	diagnostics      []chat.Diagnostic
}

// newChatStream 基于已打开的 2xx SSE 响应体构造满足 T11 消费契约的 chat.Stream。
func newChatStream(
	ctx context.Context,
	cancel context.CancelFunc,
	statusCode int,
	headers http.Header,
	body io.ReadCloser,
	dec *sse.Decoder,
	target provider.Target,
	reqModel string,
) chat.Stream {
	state := &chatStreamState{
		ctx:        ctx,
		cancel:     cancel,
		statusCode: statusCode,
		requestID:  extractRequestID(headers),
		body:       body,
		dec:        dec,
		target:     target,
		reqModel:   reqModel,
	}
	return chat.NewStream(ctx, chat.StreamHooks{
		Step:  state.step,
		Build: state.build,
		Close: state.close,
	})
}

// mergeStreamUsage 将单帧携带的 usage 按非空字段合并进累计快照：
// 同一指标后帧覆盖前帧而不累加，后帧省略（nil）的明细不抹掉已知值，统计瑕疵记入 Diagnostics 而不中断流。
func (s *chatStreamState) mergeStreamUsage(raw json.RawMessage) bool {
	if isNullOrEmptyJSON(raw) {
		return false
	}

	next, diags, isObject := parseUsagePayload(raw)
	if len(diags) > 0 {
		s.diagnostics = append(s.diagnostics, diags...)
	}
	if !isObject {
		if s.usage == nil {
			s.usage = next
		}
		return false
	}
	if s.usage == nil {
		s.usage = next
		return true
	}

	if next.InputTokens != nil {
		s.usage.InputTokens = next.InputTokens
	}
	if next.OutputTokens != nil {
		s.usage.OutputTokens = next.OutputTokens
	}
	if next.TotalTokens != nil {
		s.usage.TotalTokens = next.TotalTokens
	}
	if next.CacheReadTokens != nil {
		s.usage.CacheReadTokens = next.CacheReadTokens
	}
	if next.CacheWriteTokens != nil {
		s.usage.CacheWriteTokens = next.CacheWriteTokens
	}
	if next.ReasoningTokens != nil {
		s.usage.ReasoningTokens = next.ReasoningTokens
	}
	if next.GeneratedImages != nil {
		s.usage.GeneratedImages = next.GeneratedImages
	}
	s.usage.Raw = next.Raw
	return true
}

// validateCompletedContent 校验已收到 finish_reason 的流在正常收尾时是否满足内容与工具标识完整性要求。
func (s *chatStreamState) validateCompletedContent() error {
	if len(s.blocks) == 0 && s.finishReason != chat.FinishReasonContentFilter {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"assistant stream completed with empty content",
			nil,
		)
	}

	if s.finishReason == chat.FinishReasonToolCalls && len(s.toolCalls) == 0 {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"finish_reason is tool_calls but stream contained no tool calls",
			nil,
		)
	}

	isTruncatedOrFiltered := s.finishReason == chat.FinishReasonLength || s.finishReason == chat.FinishReasonContentFilter
	seenIDs := make(map[string]struct{}, len(s.toolCalls))
	for i := range s.toolCalls {
		acc := &s.toolCalls[i]
		if !isValidWireIdentifier(acc.id) {
			if isTruncatedOrFiltered && acc.id == "" {
				continue
			}
			return responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				fmt.Sprintf("tool_call at wire index %d has missing or invalid id %q", acc.wireIndex, acc.id),
				nil,
			)
		}
		if !isValidWireIdentifier(acc.name) {
			if isTruncatedOrFiltered && acc.name == "" {
				if _, dup := seenIDs[acc.id]; dup {
					return responseError(
						aierr.KindDecode,
						streamOp,
						s.statusCode,
						s.requestID,
						s.target,
						s.reqModel,
						"",
						fmt.Sprintf("duplicate tool_call id %q in assistant response", acc.id),
						nil,
					)
				}
				seenIDs[acc.id] = struct{}{}
				continue
			}
			return responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				fmt.Sprintf("tool_call %q at wire index %d has missing or invalid function name %q", acc.id, acc.wireIndex, acc.name),
				nil,
			)
		}
		if _, dup := seenIDs[acc.id]; dup {
			return responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				fmt.Sprintf("duplicate tool_call id %q in assistant response", acc.id),
				nil,
			)
		}
		seenIDs[acc.id] = struct{}{}
	}

	return nil
}

// bindToolCallID 校验并登记工具调用的唯一 ID，拦截同一索引下前后冲突或跨不同索引重用相同 ID。
func (s *chatStreamState) bindToolCallID(pos int, newID string) (bool, error) {
	if newID == "" {
		return false, nil
	}
	acc := &s.toolCalls[pos]
	if acc.id != "" && acc.id != newID {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			fmt.Sprintf("conflicting tool_call id %q after %q at index %d", newID, acc.id, acc.wireIndex),
			nil,
		)
	}
	if existingPos, exists := s.toolCallIDMap[newID]; exists && existingPos != pos {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			fmt.Sprintf("duplicate tool_call id %q across wire indices %d and %d", newID, s.toolCalls[existingPos].wireIndex, acc.wireIndex),
			nil,
		)
	}
	if acc.id == newID {
		return false, nil
	}
	acc.id = newID
	if s.toolCallIDMap == nil {
		s.toolCallIDMap = make(map[string]int)
	}
	s.toolCallIDMap[newID] = pos
	return true, nil
}

// applyToolCallDeltas 解析并按原生调用索引和 ID 追踪累积 delta.tool_calls 分片，实时发射开始与原始参数增量事件。
func (s *chatStreamState) applyToolCallDeltas(raw json.RawMessage, emit func(chat.Event)) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	if trimmed[0] != '[' {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"stream delta tool_calls must be a JSON array",
			nil,
		)
	}

	var deltas []wireToolCallDelta
	if err := json.Unmarshal(trimmed, &deltas); err != nil {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"failed to decode stream delta tool_calls",
			err,
		)
	}
	if len(deltas) == 0 {
		return nil
	}
	if s.hasFinishReason {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"received tool_calls delta after finish_reason",
			nil,
		)
	}

	for _, tcDelta := range deltas {
		if tcDelta.Type != "" && tcDelta.Type != "function" {
			return responseError(
				aierr.KindUnsupported,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				fmt.Sprintf("tool_call type %q is not supported", tcDelta.Type),
				nil,
			)
		}

		var (
			pos    int
			exists bool
		)
		switch {
		case tcDelta.Index != nil:
			if *tcDelta.Index < 0 {
				return responseError(
					aierr.KindDecode,
					streamOp,
					s.statusCode,
					s.requestID,
					s.target,
					s.reqModel,
					"",
					"tool_call delta index must be a non-negative integer",
					nil,
				)
			}
			pos, exists = s.toolCallIndexMap[*tcDelta.Index]
		case tcDelta.ID != "" && s.toolCallIDMap != nil:
			pos, exists = s.toolCallIDMap[tcDelta.ID]
		}
		if !exists && tcDelta.Index == nil {
			return responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"tool_call delta requires non-negative index or known id",
				nil,
			)
		}

		isNewBlock := !exists
		if isNewBlock {
			wireIdx := *tcDelta.Index
			if s.toolCallIndexMap == nil {
				s.toolCallIndexMap = make(map[int]int)
			}
			pos = len(s.toolCalls)
			contentIdx := len(s.blocks)
			s.toolCalls = append(s.toolCalls, streamToolCallAcc{
				wireIndex:    wireIdx,
				contentIndex: contentIdx,
			})
			s.toolCallIndexMap[wireIdx] = pos
			s.blocks = append(s.blocks, streamBlockAcc{
				kind:    streamBlockToolCall,
				toolPos: pos,
			})
		}

		idUpdated, err := s.bindToolCallID(pos, tcDelta.ID)
		if err != nil {
			return err
		}

		acc := &s.toolCalls[pos]
		nameUpdated := false
		argDelta := ""
		if tcDelta.Function != nil {
			if tcDelta.Function.Name != "" {
				if acc.name == "" {
					acc.name = tcDelta.Function.Name
					nameUpdated = true
				} else if acc.name != tcDelta.Function.Name {
					return responseError(
						aierr.KindDecode,
						streamOp,
						s.statusCode,
						s.requestID,
						s.target,
						s.reqModel,
						"",
						fmt.Sprintf("conflicting tool_call function name %q after %q at index %d", tcDelta.Function.Name, acc.name, acc.wireIndex),
						nil,
					)
				}
			}
			if len(tcDelta.Function.Arguments) > 0 {
				argDelta = tcDelta.Function.Arguments
				acc.argsBuf.WriteString(argDelta)
			}
		}

		if isNewBlock {
			emit(chat.Event{
				Kind:          chat.EventContentStart,
				ContentIndex:  acc.contentIndex,
				ContentType:   chat.ContentToolCall,
				ToolCallIndex: pos,
				ToolCallID:    acc.id,
				ToolCallName:  acc.name,
			})
			if len(argDelta) > 0 {
				emit(chat.Event{
					Kind:           chat.EventToolCallDelta,
					ContentIndex:   acc.contentIndex,
					ToolCallIndex:  pos,
					ToolCallID:     acc.id,
					ToolCallName:   acc.name,
					ArgumentsDelta: argDelta,
				})
			}
		} else if len(argDelta) > 0 || idUpdated || nameUpdated {
			emit(chat.Event{
				Kind:           chat.EventToolCallDelta,
				ContentIndex:   acc.contentIndex,
				ToolCallIndex:  pos,
				ToolCallID:     acc.id,
				ToolCallName:   acc.name,
				ArgumentsDelta: argDelta,
			})
		}
	}

	return nil
}

// applyDelta 校验单个候选增量并把非空文本片段与工具调用片段推入累计缓冲。
func (s *chatStreamState) applyDelta(delta *wireChunkDelta, emit func(chat.Event)) error {
	if delta == nil {
		return nil
	}
	if delta.Role != "" && delta.Role != string(chat.RoleAssistant) {
		return responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			fmt.Sprintf("unexpected stream delta role %q", delta.Role),
			nil,
		)
	}

	if !isNullOrEmptyJSON(delta.FunctionCall) {
		return responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"legacy function_call in stream is not supported",
			nil,
		)
	}
	if hasReasoningContent(delta.ReasoningContent) || hasReasoningContent(delta.Reasoning) {
		return responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"reasoning content in stream is not supported yet",
			nil,
		)
	}
	if delta.Refusal != nil && *delta.Refusal != "" {
		return responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"refusal content in stream is not supported yet",
			nil,
		)
	}
	if !isNullOrEmptyJSON(delta.Audio) {
		return responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"audio content in stream is not supported yet",
			nil,
		)
	}

	if !isNullOrEmptyJSON(delta.Content) {
		trimmed := bytes.TrimSpace(delta.Content)
		if trimmed[0] != '"' {
			return responseError(
				aierr.KindUnsupported,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"non-string assistant delta content is not supported yet",
				nil,
			)
		}

		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"failed to decode assistant delta content",
				err,
			)
		}
		if text != "" {
			if s.hasFinishReason {
				return responseError(
					aierr.KindDecode,
					streamOp,
					s.statusCode,
					s.requestID,
					s.target,
					s.reqModel,
					"",
					"received content delta after finish_reason",
					nil,
				)
			}

			if len(s.blocks) == 0 || s.blocks[len(s.blocks)-1].kind != streamBlockText {
				contentIdx := len(s.blocks)
				s.blocks = append(s.blocks, streamBlockAcc{kind: streamBlockText})
				emit(chat.Event{
					Kind:         chat.EventContentStart,
					ContentIndex: contentIdx,
					ContentType:  chat.ContentText,
				})
			}
			textIdx := len(s.blocks) - 1
			s.blocks[textIdx].textBuf.WriteString(text)
			emit(chat.Event{
				Kind:         chat.EventTextDelta,
				ContentIndex: textIdx,
				TextDelta:    text,
			})
		}
	}

	return s.applyToolCallDeltas(delta.ToolCalls, emit)
}

// streamErrorFromBody 将流内收到的错误对象还原为带 UpstreamCode 的 KindHTTP 错误。
func (s *chatStreamState) streamErrorFromBody(errBody *wireErrorBody) error {
	upstreamCode := extractUpstreamCode(errBody.Code, errBody.Type)
	var causeErr error
	if msg := strings.TrimSpace(errBody.Message); msg != "" {
		causeErr = errors.New(msg)
	}
	return responseError(
		aierr.KindHTTP,
		streamOp,
		s.statusCode,
		s.requestID,
		s.target,
		s.reqModel,
		upstreamCode,
		"upstream returned error event in stream",
		causeErr,
	)
}

// step 读取并解释下一帧 SSE，产出对应的统一对话事件。
func (s *chatStreamState) step(emit func(chat.Event)) (bool, error) {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return false, transportError(streamOp, s.statusCode, s.requestID, s.target, s.reqModel, "stream canceled", ctxErr)
	}

	frame, err := s.dec.Next()
	if err != nil {
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			return false, transportError(streamOp, s.statusCode, s.requestID, s.target, s.reqModel, "stream canceled", ctxErr)
		}
		if errors.Is(err, io.EOF) {
			if !s.hasFinishReason {
				return false, responseError(
					aierr.KindDecode,
					streamOp,
					s.statusCode,
					s.requestID,
					s.target,
					s.reqModel,
					"",
					"stream ended before receiving finish_reason",
					nil,
				)
			}
			if err := s.validateCompletedContent(); err != nil {
				return false, err
			}
			emit(chat.Event{
				Kind:            chat.EventDone,
				FinishReason:    s.finishReason,
				RawFinishReason: s.rawFinishReason,
			})
			return true, nil
		}
		if errors.Is(err, sse.ErrFrameTooLarge) {
			return false, responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"sse frame exceeds max size limit",
				err,
			)
		}
		return false, transportError(streamOp, s.statusCode, s.requestID, s.target, s.reqModel, "failed to read stream body", err)
	}

	if frame.Event != "" && frame.Event != "message" && frame.Event != "error" {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			fmt.Sprintf("unexpected sse event type %q", frame.Event),
			nil,
		)
	}

	trimmedData := strings.TrimSpace(frame.Data)
	if trimmedData == "[DONE]" {
		if frame.Event == "error" {
			return false, responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"unexpected [DONE] payload on error event",
				nil,
			)
		}
		if !s.hasFinishReason {
			return false, responseError(
				aierr.KindDecode,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				"stream received [DONE] before finish_reason",
				nil,
			)
		}
		if err := s.validateCompletedContent(); err != nil {
			return false, err
		}
		emit(chat.Event{
			Kind:            chat.EventDone,
			FinishReason:    s.finishReason,
			RawFinishReason: s.rawFinishReason,
		})
		return true, nil
	}

	if len(trimmedData) == 0 || trimmedData[0] != '{' {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"stream event data must be a JSON object or [DONE]",
			nil,
		)
	}

	var chunk wireStreamChunk
	if err := json.Unmarshal([]byte(trimmedData), &chunk); err != nil {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"failed to decode stream chunk JSON",
			err,
		)
	}

	if chunk.Error != nil {
		return false, s.streamErrorFromBody(chunk.Error)
	}

	if frame.Event == "error" {
		var flatErr wireErrorBody
		if json.Unmarshal([]byte(trimmedData), &flatErr) == nil &&
			(strings.TrimSpace(flatErr.Message) != "" || strings.TrimSpace(flatErr.Type) != "" || !isNullOrEmptyJSON(flatErr.Code)) {
			return false, s.streamErrorFromBody(&flatErr)
		}
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"unrecognized error event payload in stream",
			nil,
		)
	}

	if chunk.Choices == nil && isNullOrEmptyJSON(chunk.Usage) {
		return false, responseError(
			aierr.KindDecode,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"unrecognized chat completions stream event payload",
			nil,
		)
	}

	if s.responseID == "" && chunk.ID != "" {
		s.responseID = chunk.ID
	}
	if chunk.Model != "" {
		s.responseModel = chunk.Model
	}

	if len(chunk.Choices) > 1 {
		return false, responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			fmt.Sprintf("stream chunk with %d choices is not supported yet", len(chunk.Choices)),
			nil,
		)
	}

	if len(chunk.Choices) == 1 {
		choice := chunk.Choices[0]
		if choice.Index != 0 {
			return false, responseError(
				aierr.KindUnsupported,
				streamOp,
				s.statusCode,
				s.requestID,
				s.target,
				s.reqModel,
				"",
				fmt.Sprintf("stream choice index %d is not supported yet", choice.Index),
				nil,
			)
		}

		if err := s.applyDelta(choice.Delta, emit); err != nil {
			return false, err
		}

		if choice.FinishReason != nil {
			finish, rawFinish, kind, reason := mapFinishReason(choice.FinishReason)
			if kind != "" {
				return false, responseError(
					kind,
					streamOp,
					s.statusCode,
					s.requestID,
					s.target,
					s.reqModel,
					"",
					reason,
					nil,
				)
			}
			if s.hasFinishReason && s.rawFinishReason != rawFinish {
				return false, responseError(
					aierr.KindDecode,
					streamOp,
					s.statusCode,
					s.requestID,
					s.target,
					s.reqModel,
					"",
					fmt.Sprintf("conflicting finish_reason %q after %q", rawFinish, s.rawFinishReason),
					nil,
				)
			}
			s.finishReason = finish
			s.rawFinishReason = rawFinish
			s.hasFinishReason = true
		}
	}

	rawUsage := chunk.Usage
	if isNullOrEmptyJSON(rawUsage) && len(chunk.Choices) == 1 {
		rawUsage = chunk.Choices[0].Usage
	}
	if s.mergeStreamUsage(rawUsage) {
		emit(chat.Event{
			Kind:  chat.EventUsage,
			Usage: s.usage,
		})
	}

	return false, nil
}

// build 在流正常结束或因错误/取消/提前关闭中断时汇总完整或部分 chat.Response。
func (s *chatStreamState) build(cause error) (chat.Response, error) {
	var msg *chat.Message
	diags := slices.Clone(s.diagnostics)

	if cause == nil {
		contentBlocks := make([]chat.ContentBlock, 0, len(s.blocks))
		for contentIdx := range s.blocks {
			blk := &s.blocks[contentIdx]
			switch blk.kind {
			case streamBlockText:
				if textBlock, err := chat.NewContentBlock(chat.ContentText, blk.textBuf.String()); err == nil {
					contentBlocks = append(contentBlocks, textBlock)
				}
			case streamBlockToolCall:
				acc := &s.toolCalls[blk.toolPos]
				rawArgs := acc.argsBuf.String()

				switch s.finishReason {
				case chat.FinishReasonLength:
					reason := "assistant response truncated by output token limit (finish_reason=length); tool call arguments must not be executed"
					if _, argErr := parseStreamToolArguments(rawArgs); argErr != nil {
						reason = fmt.Sprintf("%s (%v)", reason, argErr)
					}
					contentBlocks = append(contentBlocks, chat.ContentBlock{
						Type: chat.ContentToolCall,
						ToolCall: &chat.ToolCall{
							ID:             acc.id,
							Name:           acc.name,
							Arguments:      nil,
							RawArguments:   rawArgs,
							ArgumentsError: reason,
							Complete:       false,
						},
					})
					diags = append(diags, chat.Diagnostic{
						Code:   "tool_call.truncated",
						Field:  fmt.Sprintf("message.content[%d].tool_call", contentIdx),
						Reason: reason,
					})
				case chat.FinishReasonContentFilter:
					reason := "assistant response stopped by content_filter; tool call must not be executed"
					contentBlocks = append(contentBlocks, chat.ContentBlock{
						Type: chat.ContentToolCall,
						ToolCall: &chat.ToolCall{
							ID:             acc.id,
							Name:           acc.name,
							Arguments:      nil,
							RawArguments:   rawArgs,
							ArgumentsError: reason,
							Complete:       false,
						},
					})
					diags = append(diags, chat.Diagnostic{
						Code:   "tool_call.filtered",
						Field:  fmt.Sprintf("message.content[%d].tool_call", contentIdx),
						Reason: reason,
					})
				default:
					validArgs, argErr := parseStreamToolArguments(rawArgs)
					if argErr == nil {
						contentBlocks = append(contentBlocks, chat.ContentBlock{
							Type: chat.ContentToolCall,
							ToolCall: &chat.ToolCall{
								ID:        acc.id,
								Name:      acc.name,
								Arguments: validArgs,
								Complete:  true,
							},
						})
					} else {
						contentBlocks = append(contentBlocks, chat.ContentBlock{
							Type: chat.ContentToolCall,
							ToolCall: &chat.ToolCall{
								ID:             acc.id,
								Name:           acc.name,
								Arguments:      nil,
								RawArguments:   rawArgs,
								ArgumentsError: argErr.Error(),
								Complete:       false,
							},
						})
						diags = append(diags, chat.Diagnostic{
							Code:   "tool_call.invalid_arguments",
							Field:  fmt.Sprintf("message.content[%d].tool_call.arguments", contentIdx),
							Reason: argErr.Error(),
						})
					}
				}
			}
		}
		if len(contentBlocks) > 0 {
			if m, err := chat.NewMessage(chat.RoleAssistant, contentBlocks...); err == nil {
				msg = &m
			} else {
				msg = &chat.Message{
					Role:    chat.RoleAssistant,
					Content: contentBlocks,
				}
			}
		}
	} else {
		var partialBlocks []chat.ContentBlock
		for i := range s.blocks {
			blk := &s.blocks[i]
			switch blk.kind {
			case streamBlockText:
				if blk.textBuf.Len() > 0 {
					partialBlocks = append(partialBlocks, chat.ContentBlock{
						Type: chat.ContentText,
						Text: blk.textBuf.String(),
					})
				}
			case streamBlockToolCall:
				acc := &s.toolCalls[blk.toolPos]
				partialBlocks = append(partialBlocks, chat.ContentBlock{
					Type: chat.ContentToolCall,
					ToolCall: &chat.ToolCall{
						ID:             acc.id,
						Name:           acc.name,
						Arguments:      nil,
						RawArguments:   acc.argsBuf.String(),
						ArgumentsError: "stream interrupted before tool call completion",
						Complete:       false,
					},
				})
			}
		}
		if len(partialBlocks) > 0 {
			msg = &chat.Message{
				Role:    chat.RoleAssistant,
				Content: partialBlocks,
			}
		}
	}

	resp := chat.Response{
		ID:              s.responseID,
		RequestID:       s.requestID,
		Model:           s.responseModel,
		Message:         msg,
		FinishReason:    s.finishReason,
		RawFinishReason: s.rawFinishReason,
		Usage:           s.usage,
		Diagnostics:     diags,
	}
	if cause == nil {
		return resp, nil
	}

	var aiErr *aierr.Error
	if errors.As(cause, &aiErr) {
		return resp, cause
	}

	msgText := "stream interrupted"
	if errors.Is(cause, chat.ErrStreamClosed) {
		msgText = "stream closed before completion"
	} else if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		msgText = "stream canceled"
	}
	return resp, transportError(streamOp, s.statusCode, s.requestID, s.target, s.reqModel, msgText, cause)
}

// close 取消流派生上下文以立即通知底层 HTTP 传输层拆除连接，并关闭响应体。
func (s *chatStreamState) close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.body == nil {
		return nil
	}
	body := s.body
	s.body = nil
	return body.Close()
}
