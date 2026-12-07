// Anthropic Messages 的原生请求、端点与请求头。

package anthropic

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

// wireRequest 表示 POST 到 Anthropic Messages 端点的顶层 JSON 请求体。
// MaxTokens 与 Stream 显式输出；System 仅在存在前置 RoleSystem 消息时输出。
type wireRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	System    any           `json:"system,omitempty"`
	Messages  []wireMessage `json:"messages"`
	Stream    bool          `json:"stream"`
}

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

// buildWireRequest 在不创建 HTTP 对象的前提下校验 Target、Options 与 Request 并组装原生 JSON 请求结构。
func buildWireRequest(target provider.Target, req chat.Request, stream bool, opts Options) (wireRequest, error) {
	const op = "anthropic.buildWireRequest"

	if target.Operation != provider.OperationChat {
		return wireRequest{}, requestError(
			aierr.KindValidation, op, target, req.Model,
			fmt.Sprintf("target operation %q is not %q", target.Operation, provider.OperationChat),
			nil,
		)
	}
	if target.Protocol != provider.ProtocolAnthropicMessages {
		return wireRequest{}, requestError(
			aierr.KindValidation, op, target, req.Model,
			fmt.Sprintf("target protocol %q is not %q", target.Protocol, provider.ProtocolAnthropicMessages),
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

	if _, reason := resolveVersionHeader(opts); reason != "" {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, reason, nil)
	}
	maxTokens, reason := resolveMaxTokens(opts)
	if reason != "" {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, reason, nil)
	}

	if err := req.Validate(); err != nil {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "invalid chat request", err)
	}
	if target.Model != req.Model {
		return wireRequest{}, requestError(aierr.KindValidation, op, target, req.Model, "target model does not match request model", nil)
	}

	if len(req.Tools) > 0 {
		return wireRequest{}, requestError(
			aierr.KindUnsupported, op, target, req.Model,
			"tools are not supported yet in anthropic-messages",
			nil,
		)
	}
	if !req.ToolChoice.IsZero() {
		return wireRequest{}, requestError(
			aierr.KindUnsupported, op, target, req.Model,
			"tool_choice is not supported yet in anthropic-messages",
			nil,
		)
	}

	wireSystem, wireMsgs, kind, msgReason := convertMessages(req.Messages)
	if kind != "" {
		return wireRequest{}, requestError(kind, op, target, req.Model, msgReason, nil)
	}

	return wireRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		System:    wireSystem,
		Messages:  wireMsgs,
		Stream:    stream,
	}, nil
}

// newHTTPRequest 将原生请求序列化为 JSON，并绑定 context、目标 Endpoint 与按优先级合并的请求头。
func newHTTPRequest(ctx context.Context, target provider.Target, req chat.Request, stream bool, opts Options) (*http.Request, error) {
	const op = "anthropic.newHTTPRequest"

	if ctx == nil {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, "context must not be nil", nil)
	}

	versionHeader, verReason := resolveVersionHeader(opts)
	if verReason != "" {
		return nil, requestError(aierr.KindValidation, op, target, req.Model, verReason, nil)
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
	if strings.TrimSpace(httpReq.Header.Get("Accept")) == "" {
		if stream {
			httpReq.Header.Set("Accept", "text/event-stream")
		} else {
			httpReq.Header.Set("Accept", "application/json")
		}
	}
	if len(httpReq.Header.Values("Anthropic-Version")) == 0 && versionHeader != "" {
		httpReq.Header.Set("Anthropic-Version", versionHeader)
	}

	return httpReq, nil
}
