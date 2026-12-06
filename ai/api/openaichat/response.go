// OpenAI Chat Completions 的完整结果、usage、结束原因与原生错误转换。

package openaichat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// wireChatResponse 表示 Chat Completions 非流式 2xx 响应的顶层 JSON 结构。
// Usage 保留为 json.RawMessage，使回答与用量分开解码，避免仅 usage 异常导致可用回答丢失。
type wireChatResponse struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Choices []wireChoice    `json:"choices"`
	Usage   json.RawMessage `json:"usage"`
}

// wireChoice 表示单个候选生成结果。
// Message 与 FinishReason 使用指针区分字段缺失/null 与实际返回的对象或字符串。
type wireChoice struct {
	Index        int                  `json:"index"`
	Message      *wireResponseMessage `json:"message"`
	FinishReason *string              `json:"finish_reason"`
}

// wireResponseMessage 表示候选中的 assistant 消息，并探测当前阶段尚未接入的协议字段。
type wireResponseMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	Refusal          *string         `json:"refusal"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
	FunctionCall     json.RawMessage `json:"function_call"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	Audio            json.RawMessage `json:"audio"`
}

// wireErrorEnvelope 表示 OpenAI 兼容接口常见的 {"error": {...}} 错误信封。
type wireErrorEnvelope struct {
	Error *wireErrorBody `json:"error"`
}

// wireErrorBody 表示上游错误信封内的错误详情；Code 使用 RawMessage 兼容字符串与数字错误码。
type wireErrorBody struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

// responseError 统一构造附带 HTTP 状态码、请求追踪标识和上游错误码的 *aierr.Error。
func responseError(
	kind aierr.Kind,
	op string,
	statusCode int,
	requestID string,
	target provider.Target,
	model string,
	upstreamCode string,
	message string,
	err error,
) error {
	if model == "" {
		model = target.Model
	}
	return &aierr.Error{
		Kind:         kind,
		Op:           op,
		ProviderID:   target.ProviderID,
		Model:        model,
		Operation:    string(target.Operation),
		Message:      message,
		StatusCode:   statusCode,
		UpstreamCode: upstreamCode,
		RequestID:    requestID,
		Err:          err,
	}
}

// extractRequestID 按常见网关响应头优先级提取请求追踪标识，缺失时返回空串，不伪造标识。
func extractRequestID(headers http.Header) string {
	if headers == nil {
		return ""
	}
	for _, key := range []string{"X-Request-Id", "Request-Id", "X-Deepseek-Request-Id"} {
		if v := strings.TrimSpace(headers.Get(key)); v != "" {
			return v
		}
	}
	return ""
}

// extractUpstreamCode 从错误体的 code 字段（兼容字符串与数字）提取原生错误码，缺失时回退到 type。
func extractUpstreamCode(rawCode json.RawMessage, fallbackType string) string {
	trimmed := bytes.TrimSpace(rawCode)
	if len(trimmed) > 0 && string(trimmed) != "null" {
		var codeStr string
		if err := json.Unmarshal(trimmed, &codeStr); err == nil {
			if s := strings.TrimSpace(codeStr); s != "" {
				return s
			}
		} else {
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.UseNumber()
			if tok, err := dec.Token(); err == nil {
				if num, ok := tok.(json.Number); ok {
					if _, eofErr := dec.Token(); errors.Is(eofErr, io.EOF) {
						return num.String()
					}
				}
			}
		}
	}
	return strings.TrimSpace(fallbackType)
}

// parseHTTPError 将非 2xx HTTP 响应还原为 KindHTTP 错误，即使响应体不是合法 JSON 也保住状态码与 RequestID。
func parseHTTPError(statusCode int, requestID string, body []byte, target provider.Target, reqModel string) error {
	const op = "openaichat.parseHTTPResponse"

	var (
		upstreamCode string
		causeErr     error
	)

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var envelope wireErrorEnvelope
		if err := json.Unmarshal(trimmed, &envelope); err == nil {
			if envelope.Error != nil {
				upstreamCode = extractUpstreamCode(envelope.Error.Code, envelope.Error.Type)
				if msg := strings.TrimSpace(envelope.Error.Message); msg != "" {
					causeErr = errors.New(msg)
				}
			}
		} else {
			causeErr = fmt.Errorf("non-JSON error response body: %w", err)
		}
	}

	return responseError(
		aierr.KindHTTP,
		op,
		statusCode,
		requestID,
		target,
		reqModel,
		upstreamCode,
		fmt.Sprintf("upstream returned HTTP %d", statusCode),
		causeErr,
	)
}

// mapFinishReason 校验原生 finish_reason 并同时产出规范化枚举与原始字符串。
// 缺失值报 KindDecode，本阶段未实现的工具结束原因报 KindUnsupported，未知值归为 FinishReasonUnknown。
func mapFinishReason(raw *string) (chat.FinishReason, string, aierr.Kind, string) {
	if raw == nil {
		return "", "", aierr.KindDecode, "response choice is missing finish_reason"
	}
	rawVal := strings.TrimSpace(*raw)
	if rawVal == "" {
		return "", "", aierr.KindDecode, "response choice has empty finish_reason"
	}

	switch rawVal {
	case "stop":
		return chat.FinishReasonStop, *raw, "", ""
	case "length":
		return chat.FinishReasonLength, *raw, "", ""
	case "content_filter":
		return chat.FinishReasonContentFilter, *raw, "", ""
	case "tool_calls", "function_call":
		return "", *raw, aierr.KindUnsupported, fmt.Sprintf("finish_reason %q is not supported yet", *raw)
	default:
		return chat.FinishReasonUnknown, *raw, "", ""
	}
}

func isNullOrEmptyJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

func hasToolCalls(raw json.RawMessage) bool {
	if isNullOrEmptyJSON(raw) {
		return false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err == nil {
		return len(items) > 0
	}
	return true
}

func hasReasoningContent(raw json.RawMessage) bool {
	if isNullOrEmptyJSON(raw) {
		return false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text != ""
	}
	return true
}

// parseAssistantMessage 拦截当前阶段尚未支持的工具调用、推理块、拒绝与非文本内容，并构造统一的 *chat.Message。
func parseAssistantMessage(msg *wireResponseMessage, finish chat.FinishReason) (*chat.Message, aierr.Kind, string) {
	if msg == nil {
		return nil, aierr.KindDecode, "response choice is missing message"
	}
	if msg.Role != "" && msg.Role != string(chat.RoleAssistant) {
		return nil, aierr.KindDecode, fmt.Sprintf("unexpected response message role %q", msg.Role)
	}

	if hasToolCalls(msg.ToolCalls) || !isNullOrEmptyJSON(msg.FunctionCall) {
		return nil, aierr.KindUnsupported, "tool calls in response are not supported yet"
	}
	if hasReasoningContent(msg.ReasoningContent) || hasReasoningContent(msg.Reasoning) {
		return nil, aierr.KindUnsupported, "reasoning content in response is not supported yet"
	}
	if msg.Refusal != nil && *msg.Refusal != "" {
		return nil, aierr.KindUnsupported, "refusal content in response is not supported yet"
	}
	if !isNullOrEmptyJSON(msg.Audio) {
		return nil, aierr.KindUnsupported, "audio content in response is not supported yet"
	}

	trimmed := bytes.TrimSpace(msg.Content)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		if finish == chat.FinishReasonContentFilter {
			return nil, "", ""
		}
		return nil, aierr.KindDecode, "assistant message content is null"
	}
	if trimmed[0] != '"' {
		return nil, aierr.KindUnsupported, "non-string assistant message content is not supported yet"
	}

	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return nil, aierr.KindDecode, "failed to decode assistant message content"
	}
	if text == "" {
		if finish == chat.FinishReasonContentFilter {
			return nil, "", ""
		}
		return nil, aierr.KindDecode, "assistant message content is empty"
	}

	block, err := chat.NewContentBlock(chat.ContentText, text)
	if err != nil {
		return nil, aierr.KindDecode, "invalid assistant content block"
	}
	assistantMsg, err := chat.NewMessage(chat.RoleAssistant, block)
	if err != nil {
		return nil, aierr.KindDecode, "invalid assistant message"
	}
	return &assistantMsg, "", ""
}

func hasNonNullField(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return ok && !isNullOrEmptyJSON(raw)
}

// readOptionalCount 读取单个可选非负整数计数：未出现或为 null 时返回 nil；
// 出现类型错误、溢出或负数时将该项置为 nil 并追加一条 Diagnostic，不影响其余合法计数。
func readOptionalCount(
	fields map[string]json.RawMessage,
	wireKey string,
	wirePath string,
	unifiedField string,
	diags *[]chat.Diagnostic,
) *int64 {
	raw, ok := fields[wireKey]
	if !ok || isNullOrEmptyJSON(raw) {
		return nil
	}

	var n int64
	if err := json.Unmarshal(bytes.TrimSpace(raw), &n); err != nil {
		*diags = append(*diags, chat.Diagnostic{
			Code:   "usage.invalid_count",
			Field:  unifiedField,
			Reason: fmt.Sprintf("%s is not a valid int64", wirePath),
		})
		return nil
	}
	if n < 0 {
		*diags = append(*diags, chat.Diagnostic{
			Code:   "usage.invalid_count",
			Field:  unifiedField,
			Reason: fmt.Sprintf("%s must be >= 0, got %d", wirePath, n),
		})
		return nil
	}
	return &n
}

// parseUsagePayload 按 T02 统一口径独立解码 usage，区分整体缺失、顶层非 JSON 对象、单项缺失与明确为 0，不重算 TotalTokens。
// 返回的 isObject 标记顶层是否为合法 JSON 对象，供流式逐字段快照合并判断是否包含可合并的字段集。
func parseUsagePayload(raw json.RawMessage) (*usage.Usage, []chat.Diagnostic, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil, false
	}

	u := &usage.Usage{
		Raw: slices.Clone(trimmed),
	}
	var diags []chat.Diagnostic

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		diags = append(diags, chat.Diagnostic{
			Code:   "usage.invalid_payload",
			Field:  "usage",
			Reason: "usage must be a JSON object",
		})
		return u, diags, false
	}

	u.InputTokens = readOptionalCount(fields, "prompt_tokens", "prompt_tokens", "usage.InputTokens", &diags)
	u.OutputTokens = readOptionalCount(fields, "completion_tokens", "completion_tokens", "usage.OutputTokens", &diags)
	u.TotalTokens = readOptionalCount(fields, "total_tokens", "total_tokens", "usage.TotalTokens", &diags)

	var promptDetails map[string]json.RawMessage
	if hasNonNullField(fields, "prompt_tokens_details") {
		if err := json.Unmarshal(fields["prompt_tokens_details"], &promptDetails); err != nil || promptDetails == nil {
			diags = append(diags, chat.Diagnostic{
				Code:   "usage.invalid_payload",
				Field:  "usage.prompt_tokens_details",
				Reason: "prompt_tokens_details must be a JSON object",
			})
			promptDetails = nil
		}
	}

	switch {
	case promptDetails != nil && hasNonNullField(promptDetails, "cached_tokens"):
		u.CacheReadTokens = readOptionalCount(
			promptDetails, "cached_tokens", "prompt_tokens_details.cached_tokens", "usage.CacheReadTokens", &diags,
		)
	case hasNonNullField(fields, "prompt_cache_hit_tokens"):
		u.CacheReadTokens = readOptionalCount(
			fields, "prompt_cache_hit_tokens", "prompt_cache_hit_tokens", "usage.CacheReadTokens", &diags,
		)
	case hasNonNullField(fields, "cached_tokens"):
		u.CacheReadTokens = readOptionalCount(
			fields, "cached_tokens", "cached_tokens", "usage.CacheReadTokens", &diags,
		)
	}

	if promptDetails != nil && hasNonNullField(promptDetails, "cache_write_tokens") {
		u.CacheWriteTokens = readOptionalCount(
			promptDetails, "cache_write_tokens", "prompt_tokens_details.cache_write_tokens", "usage.CacheWriteTokens", &diags,
		)
	}

	if hasNonNullField(fields, "completion_tokens_details") {
		var completionDetails map[string]json.RawMessage
		if err := json.Unmarshal(fields["completion_tokens_details"], &completionDetails); err != nil || completionDetails == nil {
			diags = append(diags, chat.Diagnostic{
				Code:   "usage.invalid_payload",
				Field:  "usage.completion_tokens_details",
				Reason: "completion_tokens_details must be a JSON object",
			})
		} else if hasNonNullField(completionDetails, "reasoning_tokens") {
			u.ReasoningTokens = readOptionalCount(
				completionDetails, "reasoning_tokens", "completion_tokens_details.reasoning_tokens", "usage.ReasoningTokens", &diags,
			)
		}
	}

	return u, diags, true
}

// parseUsage 按 T02 统一口径独立解码非流式响应中的 usage。
func parseUsage(raw json.RawMessage) (*usage.Usage, []chat.Diagnostic) {
	u, diags, _ := parseUsagePayload(raw)
	return u, diags
}

// parseSuccessBody 解码 2xx JSON 响应体，校验单候选、结束原因与消息边界，并合并独立的 usage 解析结果。
func parseSuccessBody(statusCode int, requestID string, body []byte, target provider.Target, reqModel string) (chat.Response, error) {
	const op = "openaichat.parseHTTPResponse"

	var wire wireChatResponse
	if err := json.Unmarshal(body, &wire); err != nil {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, reqModel, "", "failed to decode response JSON", err,
		)
	}

	if len(wire.Choices) == 0 {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, reqModel, "", "response contains no choices", nil,
		)
	}
	if len(wire.Choices) > 1 {
		return chat.Response{}, responseError(
			aierr.KindUnsupported,
			op,
			statusCode,
			requestID,
			target,
			reqModel,
			"",
			fmt.Sprintf("response with %d choices is not supported yet", len(wire.Choices)),
			nil,
		)
	}

	choice := wire.Choices[0]
	finish, rawFinish, kind, reason := mapFinishReason(choice.FinishReason)
	if kind != "" {
		return chat.Response{}, responseError(kind, op, statusCode, requestID, target, reqModel, "", reason, nil)
	}

	msg, kind, reason := parseAssistantMessage(choice.Message, finish)
	if kind != "" {
		return chat.Response{}, responseError(kind, op, statusCode, requestID, target, reqModel, "", reason, nil)
	}

	u, diags := parseUsage(wire.Usage)

	return chat.Response{
		ID:              wire.ID,
		RequestID:       requestID,
		Model:           wire.Model,
		Message:         msg,
		FinishReason:    finish,
		RawFinishReason: rawFinish,
		Usage:           u,
		Diagnostics:     diags,
	}, nil
}

// parseHTTPResponse 是 Chat Completions 非流式响应解析入口：
// 非 2xx 状态统一转成 KindHTTP 错误，2xx 状态校验并还原 chat.Response。
func parseHTTPResponse(statusCode int, headers http.Header, body []byte, target provider.Target, reqModel string) (chat.Response, error) {
	requestID := extractRequestID(headers)
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return chat.Response{}, parseHTTPError(statusCode, requestID, body, target, reqModel)
	}
	return parseSuccessBody(statusCode, requestID, body, target, reqModel)
}
