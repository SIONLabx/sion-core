// Anthropic Messages 的完整结果、usage、结束原因与原生错误转换。

package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
	"github.com/SIONLabx/sion-core/ai/usage"
)

// wireErrorEnvelope 表示 Anthropic Messages 的 {"type":"error","error":{...},"request_id":"..."} 错误信封。
type wireErrorEnvelope struct {
	Type      string         `json:"type"`
	Error     *wireErrorBody `json:"error"`
	RequestID string         `json:"request_id"`
}

// wireErrorBody 表示上游错误信封内的详情；同时兼容 Anthropic 原生 type 与第三方兼容网关的 code。
type wireErrorBody struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

// wireResponse 表示 Anthropic Messages 非流式成功响应（或 HTTP 200 错误信封）的 JSON 结构。
type wireResponse struct {
	ID         string                `json:"id"`
	Type       string                `json:"type"`
	Role       string                `json:"role"`
	Model      string                `json:"model"`
	Content    []wireResponseContent `json:"content"`
	StopReason *string               `json:"stop_reason"`
	Usage      json.RawMessage       `json:"usage"`
	Error      *wireErrorBody        `json:"error"`
	RequestID  string                `json:"request_id"`
}

type wireResponseContent struct {
	Type string  `json:"type"`
	Text *string `json:"text"`
}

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

// extractRequestID 按 Anthropic 官方与兼容网关常见响应头优先级提取请求追踪标识。
func extractRequestID(headers http.Header) string {
	if headers == nil {
		return ""
	}
	for _, key := range []string{"Request-Id", "X-Request-Id"} {
		if v := strings.TrimSpace(headers.Get(key)); v != "" {
			return v
		}
	}
	return ""
}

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

// parseHTTPError 将非 2xx HTTP 响应还原为 KindHTTP 错误，响应头缺失 RequestID 时回退读取错误体顶层 request_id。
func parseHTTPError(statusCode int, requestID string, body []byte, target provider.Target, reqModel string) error {
	const op = "anthropic.parseHTTPError"

	var (
		upstreamCode string
		causeErr     error
	)

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var envelope wireErrorEnvelope
		if err := json.Unmarshal(trimmed, &envelope); err == nil {
			if requestID == "" && strings.TrimSpace(envelope.RequestID) != "" {
				requestID = strings.TrimSpace(envelope.RequestID)
			}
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

// mapStopReason 将 Anthropic 原生 stop_reason 映射为统一 FinishReason，并保留原始字符串。
func mapStopReason(raw *string) (chat.FinishReason, string, aierr.Kind, string) {
	if raw == nil {
		return "", "", aierr.KindDecode, "response is missing stop_reason"
	}
	rawVal := strings.TrimSpace(*raw)
	if rawVal == "" {
		return "", "", aierr.KindDecode, "response has empty stop_reason"
	}

	switch rawVal {
	case "end_turn", "stop_sequence", "pause_turn":
		return chat.FinishReasonStop, *raw, "", ""
	case "max_tokens":
		return chat.FinishReasonLength, *raw, "", ""
	case "tool_use":
		return chat.FinishReasonToolCalls, *raw, "", ""
	case "refusal", "sensitive":
		return chat.FinishReasonContentFilter, *raw, "", ""
	default:
		return chat.FinishReasonUnknown, *raw, "", ""
	}
}

func isNullOrEmptyJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

func hasNonNullField(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return ok && !isNullOrEmptyJSON(raw)
}

func addCheckedInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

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

// parseUsagePayload 按 T02 统一口径解析 Anthropic usage：
//   - Anthropic 原生 input_tokens 仅表示未缓存输入，因此当 input_tokens 合法非负时，
//     InputTokens = input_tokens + 已报告的 cache_read_input_tokens + 已报告的 cache_creation_input_tokens；
//   - 若 input_tokens 缺失，InputTokens 保持 nil（绝不单凭缓存子计数反推父计数）；
//   - 若某个已出现的缓存子计数字段损坏或为负，拒绝拼凑失真的 InputTokens（置 nil 并记录诊断）；
//   - TotalTokens 仅在上游显式提供合法 total_tokens 时填充，否则严格保持 nil。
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

	hasCacheRead := hasNonNullField(fields, "cache_read_input_tokens")
	hasCacheWrite := hasNonNullField(fields, "cache_creation_input_tokens")

	u.CacheReadTokens = readOptionalCount(
		fields, "cache_read_input_tokens", "cache_read_input_tokens", "usage.CacheReadTokens", &diags,
	)
	u.CacheWriteTokens = readOptionalCount(
		fields, "cache_creation_input_tokens", "cache_creation_input_tokens", "usage.CacheWriteTokens", &diags,
	)
	uncachedInput := readOptionalCount(
		fields, "input_tokens", "input_tokens", "usage.InputTokens", &diags,
	)
	u.OutputTokens = readOptionalCount(
		fields, "output_tokens", "output_tokens", "usage.OutputTokens", &diags,
	)
	u.TotalTokens = readOptionalCount(
		fields, "total_tokens", "total_tokens", "usage.TotalTokens", &diags,
	)

	if uncachedInput != nil {
		cacheCorrupt := (hasCacheRead && u.CacheReadTokens == nil) || (hasCacheWrite && u.CacheWriteTokens == nil)
		if cacheCorrupt {
			diags = append(diags, chat.Diagnostic{
				Code:   "usage.invalid_count",
				Field:  "usage.InputTokens",
				Reason: "cannot compute total input tokens because cache token count is invalid",
			})
		} else {
			sum := *uncachedInput
			ok := true
			if u.CacheReadTokens != nil {
				sum, ok = addCheckedInt64(sum, *u.CacheReadTokens)
			}
			if ok && u.CacheWriteTokens != nil {
				sum, ok = addCheckedInt64(sum, *u.CacheWriteTokens)
			}
			if !ok {
				diags = append(diags, chat.Diagnostic{
					Code:   "usage.invalid_count",
					Field:  "usage.InputTokens",
					Reason: "sum of input_tokens and cache tokens overflows int64",
				})
			} else {
				u.InputTokens = &sum
			}
		}
	}

	return u, diags, true
}

// parseHTTPResponse 从 2xx HTTP 响应体还原完整的 chat.Response。
func parseHTTPResponse(
	statusCode int,
	headers http.Header,
	body []byte,
	target provider.Target,
	reqModel string,
) (chat.Response, error) {
	const op = "anthropic.parseHTTPResponse"

	requestID := extractRequestID(headers)
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, reqModel, "",
			"empty response body", nil,
		)
	}
	if trimmed[0] != '{' {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, reqModel, "",
			"response body must be a JSON object", nil,
		)
	}

	var wire wireResponse
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, reqModel, "",
			"failed to decode response JSON", err,
		)
	}

	if requestID == "" && strings.TrimSpace(wire.RequestID) != "" {
		requestID = strings.TrimSpace(wire.RequestID)
	}
	respModel := reqModel
	if strings.TrimSpace(wire.Model) != "" {
		respModel = strings.TrimSpace(wire.Model)
	}

	if wire.Type == "error" || wire.Error != nil {
		var upstreamCode string
		var causeErr error
		if wire.Error != nil {
			upstreamCode = extractUpstreamCode(wire.Error.Code, wire.Error.Type)
			if msg := strings.TrimSpace(wire.Error.Message); msg != "" {
				causeErr = errors.New(msg)
			}
		}
		return chat.Response{}, responseError(
			aierr.KindHTTP, op, statusCode, requestID, target, respModel, upstreamCode,
			"upstream returned error object in HTTP 200 JSON response", causeErr,
		)
	}

	if wire.Type != "message" {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
			fmt.Sprintf("unexpected response type %q, expected \"message\"", wire.Type), nil,
		)
	}
	if wire.Role != string(chat.RoleAssistant) {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
			fmt.Sprintf("unexpected response role %q, expected \"assistant\"", wire.Role), nil,
		)
	}
	if wire.Content == nil {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
			"response is missing content array", nil,
		)
	}

	finishReason, rawFinishReason, kind, reason := mapStopReason(wire.StopReason)
	if kind != "" {
		return chat.Response{}, responseError(
			kind, op, statusCode, requestID, target, respModel, "", reason, nil,
		)
	}

	var blocks []chat.ContentBlock
	for i, item := range wire.Content {
		switch item.Type {
		case "text":
			if item.Text == nil {
				return chat.Response{}, responseError(
					aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
					fmt.Sprintf("content[%d]: text block is missing text field", i), nil,
				)
			}
			if *item.Text == "" {
				continue
			}
			block, err := chat.NewContentBlock(chat.ContentText, *item.Text)
			if err != nil {
				return chat.Response{}, responseError(
					aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
					fmt.Sprintf("content[%d]: invalid text block", i), err,
				)
			}
			blocks = append(blocks, block)

		case "tool_use", "server_tool_use", "mcp_tool_use":
			return chat.Response{}, responseError(
				aierr.KindUnsupported, op, statusCode, requestID, target, respModel, "",
				fmt.Sprintf("content[%d]: %q content block is not supported yet in anthropic-messages", i, item.Type), nil,
			)

		case "thinking", "redacted_thinking":
			return chat.Response{}, responseError(
				aierr.KindUnsupported, op, statusCode, requestID, target, respModel, "",
				fmt.Sprintf("content[%d]: %q content block is not supported yet in anthropic-messages", i, item.Type), nil,
			)

		case "":
			return chat.Response{}, responseError(
				aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
				fmt.Sprintf("content[%d]: content block type is required", i), nil,
			)

		default:
			return chat.Response{}, responseError(
				aierr.KindUnsupported, op, statusCode, requestID, target, respModel, "",
				fmt.Sprintf("content[%d]: unknown content block type %q", i, item.Type), nil,
			)
		}
	}

	var msgPtr *chat.Message
	if len(blocks) > 0 {
		msg, err := chat.NewMessage(chat.RoleAssistant, blocks...)
		if err != nil {
			return chat.Response{}, responseError(
				aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
				"invalid assistant message content", err,
			)
		}
		msgPtr = &msg
	} else if finishReason != chat.FinishReasonLength && finishReason != chat.FinishReasonContentFilter {
		return chat.Response{}, responseError(
			aierr.KindDecode, op, statusCode, requestID, target, respModel, "",
			"assistant response completed with no content blocks", nil,
		)
	}

	parsedUsage, diags, _ := parseUsagePayload(wire.Usage)

	return chat.Response{
		ID:              strings.TrimSpace(wire.ID),
		RequestID:       requestID,
		Model:           respModel,
		Message:         msgPtr,
		FinishReason:    finishReason,
		RawFinishReason: rawFinishReason,
		Usage:           parsedUsage,
		Diagnostics:     diags,
	}, nil
}
