// OpenAI Chat Completions 的原生请求、端点与请求头。

package openaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// wireStreamOptions 表示流式请求中的 stream_options 配置对象。
type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// wireRequest 表示 POST 到 Chat Completions 端点的顶层 JSON 请求体。
// Stream 不加 omitempty，确保非流式调用显式输出 "stream": false；
// Tools、ToolChoice、StreamOptions 加 omitempty，未指定时不输出对应字段。
type wireRequest struct {
	Model         string             `json:"model"`
	Messages      []wireMessage      `json:"messages"`
	Tools         []wireTool         `json:"tools,omitempty"`
	ToolChoice    any                `json:"tool_choice,omitempty"`
	Stream        bool               `json:"stream"`
	StreamOptions *wireStreamOptions `json:"stream_options,omitempty"`
}

// requestError 统一构造附带调用上下文（入口、模型、操作、失败位置）的 *aierr.Error。
func requestError(kind aierr.Kind, op string, target provider.Target, model, message string, err error) error {
	if model == "" {
		model = target.Model
	}
	return &aierr.Error{
		Kind:       kind,
		Op:         op,
		ProviderID: target.ProviderID,
		Model:      model,
		Operation:  string(target.Operation),
		Message:    message,
		Err:        err,
	}
}

// buildWireRequest 在不创建 HTTP 对象的前提下，校验 Target 与 Request 的一致性并组装原生 JSON 请求结构。
func buildWireRequest(target provider.Target, req chat.Request, stream bool, opts Options) (wireRequest, error) {
	const op = "openaichat.buildWireRequest"

	if target.Operation != provider.OperationChat {
		return wireRequest{}, requestError(
			aierr.KindValidation, op, target, req.Model,
			fmt.Sprintf("target operation %q is not %q", target.Operation, provider.OperationChat),
			nil,
		)
	}
	if target.Protocol != provider.ProtocolOpenAIChat {
		return wireRequest{}, requestError(
			aierr.KindValidation, op, target, req.Model,
			fmt.Sprintf("target protocol %q is not %q", target.Protocol, provider.ProtocolOpenAIChat),
			nil,
		)
	}
	if strings.TrimSpace(target.Endpoint) == "" {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "target endpoint is required", nil)
	}
	parsedEndpoint, err := url.Parse(target.Endpoint)
	if err != nil || (parsedEndpoint.Scheme != "http" && parsedEndpoint.Scheme != "https") || parsedEndpoint.Host == "" {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "target endpoint must be a valid http or https URL", nil)
	}

	if err := req.Validate(); err != nil {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "invalid chat request", err)
	}
	if target.Model != req.Model {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "target model does not match request model", nil)
	}

	msgs, kind, reason := convertMessages(req.Messages)
	if kind != "" {
		return wireRequest{}, requestError(kind, op, target, req.Model, reason, nil)
	}

	tools, kind, reason := convertTools(req.Tools, opts.SupportsStrictTools)
	if kind != "" {
		return wireRequest{}, requestError(kind, op, target, req.Model, reason, nil)
	}

	toolChoice, kind, reason := convertToolChoice(req.ToolChoice)
	if kind != "" {
		return wireRequest{}, requestError(kind, op, target, req.Model, reason, nil)
	}

	wireReq := wireRequest{
		Model:      req.Model,
		Messages:   msgs,
		Tools:      tools,
		ToolChoice: toolChoice,
		Stream:     stream,
	}
	if stream && resolveIncludeStreamUsage(opts) {
		wireReq.StreamOptions = &wireStreamOptions{IncludeUsage: true}
	}
	return wireReq, nil
}

// newHTTPRequest 将原生请求序列化为 JSON，并绑定 context、目标 Endpoint 与深拷贝隔离的请求头，生成可直接发送的 *http.Request。
func newHTTPRequest(ctx context.Context, target provider.Target, req chat.Request, stream bool, opts Options) (*http.Request, error) {
	const op = "openaichat.newHTTPRequest"

	if ctx == nil {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "context must not be nil", nil)
	}

	payload, err := buildWireRequest(target, req, stream, opts)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "failed to encode request body", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "invalid target endpoint", err)
	}

	if target.Headers != nil {
		httpReq.Header = target.Headers.Clone()
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream && strings.TrimSpace(httpReq.Header.Get("Accept")) == "" {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	return httpReq, nil
}
