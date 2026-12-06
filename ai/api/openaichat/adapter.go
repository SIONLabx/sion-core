// OpenAI Chat Completions 的公开协议接口实现与调用组织。

package openaichat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// 编译期静态断言：确保 *Adapter 与 *singleResponseStream 满足公开流契约。
var (
	_ api.Chat    = (*Adapter)(nil)
	_ chat.Stream = (*singleResponseStream)(nil)
)

// Adapter 实现 Chat Completions 协议的 api.Chat 接口。
// 实例本身不保存任何单次请求状态，可在多次调用与多个 goroutine 间安全复用。
type Adapter struct {
	httpClient api.HTTPDoer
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

// NewAdapter 构造 Chat Completions 协议适配器。
// 当 httpClient 为 nil 时，一次性创建独立的默认 *http.Client（超时由每次调用的 ctx 控制），
// 既避免每次请求重建客户端丢失连接池复用，也不依赖全局可变的 http.DefaultClient。
func NewAdapter(httpClient api.HTTPDoer) *Adapter {
	if isNilHTTPClient(httpClient) {
		httpClient = &http.Client{}
	}
	return &Adapter{httpClient: httpClient}
}

// transportError 统一构造 KindTransport 错误并保留底层原因链，使 errors.Is 可识别取消与超时。
func transportError(op string, statusCode int, requestID string, target provider.Target, model, message string, err error) error {
	return responseError(aierr.KindTransport, op, statusCode, requestID, target, model, "", message, err)
}

// Stream 发起一次 Chat Completions 请求并返回可关闭的 chat.Stream。
// 打开流之前失败（含本地校验失败、网络传输错误、取消以及非 2xx HTTP 状态）时返回 (nil, error)，
// 且若已取得非 2xx 响应体会在本方法内当场读完并关闭；2xx 响应体的关闭所有权移交给返回的 Stream.Close。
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

	httpReq, err := newHTTPRequest(ctx, target, req, false)
	if err != nil {
		return nil, err
	}

	httpResp, err := a.httpClient.Do(httpReq)
	if err != nil {
		if httpResp != nil && httpResp.Body != nil {
			_ = httpResp.Body.Close()
		}
		return nil, transportError(op, 0, "", target, req.Model, "http request failed", err)
	}
	if httpResp == nil || httpResp.Body == nil {
		return nil, transportError(op, 0, "", target, req.Model, "http client returned nil response or body", nil)
	}
	if err := ctx.Err(); err != nil {
		_ = httpResp.Body.Close()
		return nil, transportError(op, 0, "", target, req.Model, "request canceled during send", err)
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		rawBody, readErr := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		if readErr != nil {
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return nil, transportError(
					op,
					httpResp.StatusCode,
					extractRequestID(httpResp.Header),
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
					extractRequestID(httpResp.Header),
					target,
					req.Model,
					"",
					fmt.Sprintf("upstream returned HTTP %d", httpResp.StatusCode),
					readErr,
				)
			}
		}
		_, httpErr := parseHTTPResponse(httpResp.StatusCode, httpResp.Header, rawBody, target, req.Model)
		return nil, httpErr
	}

	return &singleResponseStream{
		statusCode: httpResp.StatusCode,
		headers:    httpResp.Header,
		body:       httpResp.Body,
		target:     target,
		reqModel:   req.Model,
	}, nil
}

// singleResponseStream 将一次非流式 2xx HTTP 响应适配为单消费者的 chat.Stream。
// Body 不在 Result 中提前关闭，统一由 Close 释放，使 api.Complete 能观察到关闭错误。
type singleResponseStream struct {
	statusCode int
	headers    http.Header
	body       io.ReadCloser
	target     provider.Target
	reqModel   string

	done   bool
	closed bool
	resp   chat.Response
	err    error
}

// Next 在非流式一次性 JSON 响应下不产出增量事件，直接返回 false。
func (s *singleResponseStream) Next() bool {
	return false
}

// Event 返回当前空事件占位结构（增量事件字段归属 T11/T12）。
func (s *singleResponseStream) Event() chat.Event {
	return chat.Event{}
}

// Result 读取完整响应体并调用 T07 解析为 chat.Response；结果会被缓存以支持幂等读取。
func (s *singleResponseStream) Result() (chat.Response, error) {
	const op = "openaichat.Stream.Result"

	if s.done {
		return s.resp, s.err
	}
	if s.closed {
		s.done = true
		s.err = transportError(
			op,
			s.statusCode,
			extractRequestID(s.headers),
			s.target,
			s.reqModel,
			"stream closed before reading response",
			nil,
		)
		return chat.Response{}, s.err
	}

	s.done = true
	rawBody, err := io.ReadAll(s.body)
	if err != nil {
		s.err = transportError(
			op,
			s.statusCode,
			extractRequestID(s.headers),
			s.target,
			s.reqModel,
			"failed to read response body",
			err,
		)
		return chat.Response{}, s.err
	}

	s.resp, s.err = parseHTTPResponse(s.statusCode, s.headers, rawBody, s.target, s.reqModel)
	return s.resp, s.err
}

// Close 幂等关闭底层 HTTP 响应体，首次调用返回底层 Close 的错误，重复调用直接返回 nil。
func (s *singleResponseStream) Close() error {
	if s.closed || s.body == nil {
		return nil
	}
	s.closed = true
	body := s.body
	s.body = nil
	return body.Close()
}
