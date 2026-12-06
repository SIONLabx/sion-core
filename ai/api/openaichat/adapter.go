// OpenAI Chat Completions 的公开协议接口实现与调用组织。

package openaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/internal/sse"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// 编译期静态断言：确保 *Adapter 满足公开协议契约。
var _ api.Chat = (*Adapter)(nil)

// Adapter 实现 Chat Completions 协议的 api.Chat 接口。
// 实例本身不保存任何单次请求状态，可在多次调用与多个 goroutine 间安全复用。
type Adapter struct {
	httpClient         api.HTTPDoer
	includeStreamUsage bool
}

// isNilHTTPClient 判断注入的 HTTPDoer 是否为空接口或持有空指针的 *http.Client。
func isNilHTTPClient(httpClient api.HTTPDoer) bool {
	if httpClient == nil {
		return true
	}
	if c, ok := httpClient.(*http.Client); ok && c == nil {
		return true
	}
	return false
}

// NewAdapter 使用默认兼容选项构造 Chat Completions 协议适配器。
// 当 httpClient 为 nil 时，一次性创建独立的默认 *http.Client（超时由每次调用的 ctx 控制），
// 既避免每次请求重建客户端丢失连接池复用，也不依赖全局可变的 http.DefaultClient。
func NewAdapter(httpClient api.HTTPDoer) *Adapter {
	return NewAdapterWithOptions(httpClient, Options{})
}

// NewAdapterWithOptions 使用显式兼容配置构造 Chat Completions 协议适配器。
func NewAdapterWithOptions(httpClient api.HTTPDoer, opts Options) *Adapter {
	if isNilHTTPClient(httpClient) {
		httpClient = &http.Client{}
	}
	return &Adapter{
		httpClient:         httpClient,
		includeStreamUsage: resolveIncludeStreamUsage(opts),
	}
}

// transportError 统一构造 KindTransport 错误并保留底层原因链，使 errors.Is 可识别取消与超时。
func transportError(op string, statusCode int, requestID string, target provider.Target, model, message string, err error) error {
	return responseError(aierr.KindTransport, op, statusCode, requestID, target, model, "", message, err)
}

// isJSONMediaType 判断响应 Content-Type 是否为 JSON 媒体类型（用于识别 HTTP 200 非 SSE JSON 错误网关陷阱）。
func isJSONMediaType(contentType string) bool {
	if strings.TrimSpace(contentType) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		base, _, _ := strings.Cut(contentType, ";")
		mediaType = strings.TrimSpace(base)
	}
	lower := strings.ToLower(mediaType)
	return lower == "application/json" || strings.HasSuffix(lower, "+json")
}

// Stream 发起一次 Chat Completions SSE 流式请求并返回可关闭的 chat.Stream。
// 打开流之前失败（含本地校验失败、网络传输错误、取消、非 2xx HTTP 状态，以及 HTTP 2xx 但返回非 SSE JSON）时返回 (nil, error)，
// 且若已取得响应体会在本方法内当场读完并关闭；正常 SSE 响应体的生命周期移交给返回的 Stream.Close。
func (a *Adapter) Stream(ctx context.Context, target provider.Target, req chat.Request) (chat.Stream, error) {
	const op = "openaichat.Adapter.Stream"

	if a == nil || isNilHTTPClient(a.httpClient) {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "adapter http client is not initialized", nil)
	}
	if ctx == nil {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "context must not be nil", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, transportError(op, 0, "", target, req.Model, "request canceled before send", err)
	}

	streamCtx, cancel := context.WithCancel(ctx)

	httpReq, err := newHTTPRequest(streamCtx, target, req, true, a.includeStreamUsage)
	if err != nil {
		cancel()
		return nil, err
	}

	httpResp, err := a.httpClient.Do(httpReq)
	if err != nil {
		if httpResp != nil && httpResp.Body != nil {
			_ = httpResp.Body.Close()
		}
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, transportError(op, 0, "", target, req.Model, "http request canceled", ctxErr)
		}
		return nil, transportError(op, 0, "", target, req.Model, "http request failed", err)
	}
	if httpResp == nil || httpResp.Body == nil {
		cancel()
		return nil, transportError(op, 0, "", target, req.Model, "http client returned nil response or body", nil)
	}
	if err := ctx.Err(); err != nil {
		_ = httpResp.Body.Close()
		cancel()
		return nil, transportError(op, 0, "", target, req.Model, "request canceled during send", err)
	}

	requestID := extractRequestID(httpResp.Header)

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		rawBody, readErr := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, transportError(op, httpResp.StatusCode, requestID, target, req.Model, "request canceled while reading error body", ctxErr)
		}
		if readErr != nil {
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return nil, transportError(
					op,
					httpResp.StatusCode,
					requestID,
					target,
					req.Model,
					"request canceled while reading error body",
					readErr,
				)
			}
			if len(rawBody) == 0 {
				return nil, responseError(
					aierr.KindHTTP,
					op,
					httpResp.StatusCode,
					requestID,
					target,
					req.Model,
					"",
					fmt.Sprintf("upstream returned HTTP %d", httpResp.StatusCode),
					readErr,
				)
			}
		}
		return nil, parseHTTPError(httpResp.StatusCode, requestID, rawBody, target, req.Model)
	}

	if isJSONMediaType(httpResp.Header.Get("Content-Type")) {
		rawBody, readErr := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, transportError(op, httpResp.StatusCode, requestID, target, req.Model, "request canceled while reading response body", ctxErr)
		}
		if readErr != nil {
			return nil, transportError(op, httpResp.StatusCode, requestID, target, req.Model, "failed to read response body", readErr)
		}
		trimmed := bytes.TrimSpace(rawBody)
		if len(trimmed) > 0 {
			var envelope wireErrorEnvelope
			if json.Unmarshal(trimmed, &envelope) == nil && envelope.Error != nil {
				upstreamCode := extractUpstreamCode(envelope.Error.Code, envelope.Error.Type)
				var causeErr error
				if msg := strings.TrimSpace(envelope.Error.Message); msg != "" {
					causeErr = errors.New(msg)
				}
				return nil, responseError(
					aierr.KindHTTP,
					op,
					httpResp.StatusCode,
					requestID,
					target,
					req.Model,
					upstreamCode,
					"upstream returned error object in HTTP 200 JSON response",
					causeErr,
				)
			}
		}
		return nil, responseError(
			aierr.KindDecode,
			op,
			httpResp.StatusCode,
			requestID,
			target,
			req.Model,
			"",
			"expected text/event-stream response, got application/json",
			nil,
		)
	}

	dec, err := sse.NewDecoder(httpResp.Body)
	if err != nil {
		_ = httpResp.Body.Close()
		cancel()
		return nil, transportError(op, httpResp.StatusCode, requestID, target, req.Model, "failed to initialize sse decoder", err)
	}

	return newChatStream(streamCtx, cancel, httpResp.StatusCode, httpResp.Header, httpResp.Body, dec, target, req.Model), nil
}
