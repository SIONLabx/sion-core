// Anthropic Messages 的公开协议接口实现与调用组织。

package anthropic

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

// 编译期静态断言：确保 *Adapter 满足公开协议契约。
var _ api.Chat = (*Adapter)(nil)

// Adapter 实现 Anthropic Messages 协议的 api.Chat 接口。
// 实例本身不保存任何单次请求状态，可在多次调用与多个 goroutine 间安全复用。
type Adapter struct {
	httpClient api.HTTPDoer
	opts       Options
}

func isNilHTTPClient(httpClient api.HTTPDoer) bool {
	if httpClient == nil {
		return true
	}
	if c, ok := httpClient.(*http.Client); ok && c == nil {
		return true
	}
	return false
}

// NewAdapter 使用默认选项构造 Anthropic Messages 协议适配器。
// 注意：在 T26 引入单次请求输出上限前，需通过 NewAdapterWithOptions 配置正数 DefaultMaxTokens 才能发起调用。
func NewAdapter(httpClient api.HTTPDoer) *Adapter {
	return NewAdapterWithOptions(httpClient, Options{})
}

// NewAdapterWithOptions 使用显式兼容配置构造 Anthropic Messages 协议适配器。
func NewAdapterWithOptions(httpClient api.HTTPDoer, opts Options) *Adapter {
	if isNilHTTPClient(httpClient) {
		httpClient = &http.Client{}
	}
	return &Adapter{
		httpClient: httpClient,
		opts:       cloneOptions(opts),
	}
}

func transportError(op string, statusCode int, requestID string, target provider.Target, model, message string, err error) error {
	return responseError(aierr.KindTransport, op, statusCode, requestID, target, model, "", message, err)
}

// Stream 执行一次 Anthropic Messages HTTP 调用并返回可关闭的 chat.Stream。
// T23 先通过非流式 "stream": false 路径验证请求/响应/用量契约（使用 Step: nil 的单次响应流桥接），T25 再升级为原生 SSE 流。
func (a *Adapter) Stream(ctx context.Context, target provider.Target, req chat.Request) (chat.Stream, error) {
	const op = "anthropic.Adapter.Stream"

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

	httpReq, err := newHTTPRequest(streamCtx, target, req, false, a.opts)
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

	headers := httpResp.Header.Clone()
	body := httpResp.Body
	statusCode := httpResp.StatusCode
	reqModel := req.Model

	return chat.NewStream(streamCtx, chat.StreamHooks{
		Step: nil,
		Build: func(cause error) (chat.Response, error) {
			if cause != nil {
				if errors.Is(cause, chat.ErrStreamClosed) {
					return chat.Response{}, cause
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return chat.Response{}, transportError(op, statusCode, requestID, target, reqModel, "request canceled before reading response", ctxErr)
				}
				return chat.Response{}, transportError(op, statusCode, requestID, target, reqModel, "stream terminated before reading response", cause)
			}
			if ctxErr := streamCtx.Err(); ctxErr != nil {
				if origCtxErr := ctx.Err(); origCtxErr != nil {
					ctxErr = origCtxErr
				}
				return chat.Response{}, transportError(op, statusCode, requestID, target, reqModel, "request canceled before reading response", ctxErr)
			}

			rawBody, readErr := io.ReadAll(body)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return chat.Response{}, transportError(op, statusCode, requestID, target, reqModel, "request canceled while reading response body", ctxErr)
			}
			if readErr != nil {
				return chat.Response{}, transportError(op, statusCode, requestID, target, reqModel, "failed to read response body", readErr)
			}
			return parseHTTPResponse(statusCode, headers, rawBody, target, reqModel)
		},
		Close: func() error {
			cancel()
			return body.Close()
		},
	}), nil
}
