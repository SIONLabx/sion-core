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

	responseID      string
	responseModel   string
	textStarted     bool
	textBuf         strings.Builder
	hasFinishReason bool
	finishReason    chat.FinishReason
	rawFinishReason string
	usage           *usage.Usage
	diagnostics     []chat.Diagnostic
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
// 同一指标后帧覆盖前帧而不累加，后帧省略（nil）的明细不抹掉已知值，统计瑕疵记入 Diagnostics 而不中断文本流。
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

// validateCompletedContent 校验已收到 finish_reason 的流在正常收尾时是否满足内容完整性要求。
func (s *chatStreamState) validateCompletedContent() error {
	if s.textBuf.Len() == 0 && s.finishReason != chat.FinishReasonContentFilter {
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
	return nil
}

// applyDelta 校验单个候选增量并把非空文本片段推入事件流与累计缓冲。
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

	if hasToolCalls(delta.ToolCalls) || !isNullOrEmptyJSON(delta.FunctionCall) {
		return responseError(
			aierr.KindUnsupported,
			streamOp,
			s.statusCode,
			s.requestID,
			s.target,
			s.reqModel,
			"",
			"tool calls in stream are not supported yet",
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
			"reasoning content in stream are not supported yet",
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

	if isNullOrEmptyJSON(delta.Content) {
		return nil
	}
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
	if text == "" {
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
			"received content delta after finish_reason",
			nil,
		)
	}

	if !s.textStarted {
		s.textStarted = true
		emit(chat.Event{
			Kind:         chat.EventContentStart,
			ContentIndex: 0,
			ContentType:  chat.ContentText,
		})
	}
	s.textBuf.WriteString(text)
	emit(chat.Event{
		Kind:         chat.EventTextDelta,
		ContentIndex: 0,
		TextDelta:    text,
	})
	return nil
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
	if s.textBuf.Len() > 0 {
		if block, err := chat.NewContentBlock(chat.ContentText, s.textBuf.String()); err == nil {
			if m, err := chat.NewMessage(chat.RoleAssistant, block); err == nil {
				msg = &m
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
		Diagnostics:     slices.Clone(s.diagnostics),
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
