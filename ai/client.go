// Client 构造、目标解析与调用分派。

package ai

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/api"
	"github.com/SIONLabx/sion-core/ai/provider"
)

// Client 是模型调用层的统一无状态入口门面，持有冻结后的入口配置与协议分派表。
// Client 不保存对话历史或单次请求状态，可在多个 goroutine 间并发复用。
type Client struct {
	providers       map[string]provider.Provider
	defaultProvider string
	httpClient      api.HTTPDoer
	chatAdapters    map[provider.Protocol]api.Chat
}

// cloneProvider 深拷贝单个入口配置的引用字段（Headers、Auth、Routes），隔离外部后续修改。
func cloneProvider(p provider.Provider) provider.Provider {
	cloned := p
	if p.Headers != nil {
		cloned.Headers = p.Headers.Clone()
	}
	if p.Auth != nil {
		authCopy := *p.Auth
		cloned.Auth = &authCopy
	}
	if p.Routes != nil {
		cloned.Routes = maps.Clone(p.Routes)
	}
	return cloned
}

// rewriteProviderField 将 provider.Resolve 产出的 "provider.xxx" 字段路径改写为 "providers[i].xxx"。
func rewriteProviderField(field, prefix string) string {
	if after, ok := strings.CutPrefix(field, "provider."); ok {
		return prefix + "." + after
	}
	if field == "provider" {
		return prefix
	}
	return prefix + "." + field
}

// collectResolveIssues 调用 provider.Resolve 复用统一的连接、请求头、认证与路由校验规则。
func collectResolveIssues(p provider.Provider, op provider.Operation, prefix string, includeShared bool) []aierr.FieldIssue {
	probe := p
	if strings.TrimSpace(probe.ID) == "" {
		probe.ID = "__probe__"
	}
	_, err := provider.Resolve(probe, "__config_validation__", op)
	if err == nil {
		return nil
	}
	var valErr *aierr.ValidationError
	if !errors.As(err, &valErr) {
		return nil
	}
	var out []aierr.FieldIssue
	for _, issue := range valErr.Issues {
		isRouteIssue := strings.HasPrefix(issue.Field, "provider.routes[")
		if !includeShared && !isRouteIssue {
			continue
		}
		out = append(out, aierr.FieldIssue{
			Field:  rewriteProviderField(issue.Field, prefix),
			Code:   issue.Code,
			Reason: issue.Reason,
		})
	}
	return out
}

// validateAndCopyProviders 全量校验入口列表的唯一性与合法性，并返回深拷贝后的映射表。
func validateAndCopyProviders(list []provider.Provider) (map[string]provider.Provider, map[string]int, []aierr.FieldIssue) {
	if len(list) == 0 {
		return nil, nil, []aierr.FieldIssue{{
			Field:  "providers",
			Code:   aierr.CodeRequired,
			Reason: "at least one provider must be configured",
		}}
	}

	out := make(map[string]provider.Provider, len(list))
	seenIndex := make(map[string]int, len(list))
	var issues []aierr.FieldIssue

	for i, p := range list {
		prefix := fmt.Sprintf("providers[%d]", i)
		idValid := false
		if strings.TrimSpace(p.ID) == "" {
			issues = append(issues, aierr.FieldIssue{
				Field:  prefix + ".id",
				Code:   aierr.CodeRequired,
				Reason: "must not be blank",
			})
		} else if firstIdx, dup := seenIndex[p.ID]; dup {
			issues = append(issues, aierr.FieldIssue{
				Field:  prefix + ".id",
				Code:   aierr.CodeConflict,
				Reason: fmt.Sprintf("duplicate provider id %q (already defined at providers[%d])", p.ID, firstIdx),
			})
		} else {
			seenIndex[p.ID] = i
			idValid = true
		}

		sharedChecked := false
		if len(p.Routes) == 0 {
			issues = append(issues, aierr.FieldIssue{
				Field:  prefix + ".routes",
				Code:   aierr.CodeRequired,
				Reason: "at least one operation route must be configured",
			})
		} else {
			for _, op := range slices.Sorted(maps.Keys(p.Routes)) {
				if strings.TrimSpace(string(op)) == "" {
					issues = append(issues, aierr.FieldIssue{
						Field:  prefix + ".routes",
						Code:   aierr.CodeInvalidValue,
						Reason: "operation key must not be blank",
					})
					continue
				}
				issues = append(issues, collectResolveIssues(p, op, prefix, !sharedChecked)...)
				sharedChecked = true
			}
		}

		// 若该入口没有任何有效路由键，仍需校验其 BaseURL、Headers 与 Auth 等公共连接配置。
		if !sharedChecked {
			probe := p
			probe.Routes = map[provider.Operation]provider.Route{
				provider.OperationChat: {
					Protocol: provider.ProtocolOpenAIChat,
					Path:     "/chat/completions",
				},
			}
			for _, issue := range collectResolveIssues(probe, provider.OperationChat, prefix, true) {
				if !strings.HasPrefix(issue.Field, prefix+".routes[") {
					issues = append(issues, issue)
				}
			}
		}

		if idValid {
			out[p.ID] = cloneProvider(p)
		}
	}

	return out, seenIndex, issues
}

// isNilChatAdapter 检查接口本身是否为 nil，或是否包装了值为 nil 的具体指针。
func isNilChatAdapter(a api.Chat) bool {
	if a == nil {
		return true
	}
	v := reflect.ValueOf(a)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// NewClient 验证并深拷贝配置，装配内置协议适配器并应用显式覆盖，不做任何网络探测。
func NewClient(cfg Config) (*Client, error) {
	const op = "ai.NewClient"

	providers, seenIDs, issues := validateAndCopyProviders(cfg.Providers)

	if cfg.DefaultProvider != "" {
		if strings.TrimSpace(cfg.DefaultProvider) == "" {
			issues = append(issues, aierr.FieldIssue{
				Field:  "default_provider",
				Code:   aierr.CodeInvalidValue,
				Reason: "must not be whitespace-only",
			})
		} else if len(seenIDs) > 0 {
			if _, ok := seenIDs[cfg.DefaultProvider]; !ok {
				issues = append(issues, aierr.FieldIssue{
					Field:  "default_provider",
					Code:   aierr.CodeInvalidValue,
					Reason: fmt.Sprintf("provider %q is not configured", cfg.DefaultProvider),
				})
			}
		}
	}

	for _, proto := range slices.Sorted(maps.Keys(cfg.ChatAdapters)) {
		if strings.TrimSpace(string(proto)) == "" {
			issues = append(issues, aierr.FieldIssue{
				Field:  "chat_adapters",
				Code:   aierr.CodeInvalidValue,
				Reason: "protocol key must not be blank",
			})
			continue
		}
		if isNilChatAdapter(cfg.ChatAdapters[proto]) {
			issues = append(issues, aierr.FieldIssue{
				Field:  fmt.Sprintf("chat_adapters[%q]", proto),
				Code:   aierr.CodeInvalidValue,
				Reason: "chat adapter must not be nil",
			})
		}
	}

	if len(issues) > 0 {
		return nil, &aierr.Error{
			Kind:    aierr.KindValidation,
			Op:      op,
			Message: "invalid client config",
			Err:     &aierr.ValidationError{Issues: issues},
		}
	}

	httpClient := resolveHTTPClient(cfg.HTTPClient)
	chatAdapters := builtinChatAdapters(httpClient)
	maps.Copy(chatAdapters, cfg.ChatAdapters)

	return &Client{
		providers:       providers,
		defaultProvider: cfg.DefaultProvider,
		httpClient:      httpClient,
		chatAdapters:    chatAdapters,
	}, nil
}

// selectProvider 根据请求的 Provider 字段或显式配置的 DefaultProvider 选择本次调用入口。
func (c *Client) selectProvider(op, providerID, model string) (provider.Provider, error) {
	selected := providerID
	if selected == "" {
		if c.defaultProvider == "" {
			return provider.Provider{}, &aierr.Error{
				Kind:      aierr.KindValidation,
				Op:        op,
				Model:     model,
				Operation: string(provider.OperationChat),
				Message:   "provider is required when default provider is not configured",
				Err: &aierr.ValidationError{
					Issues: []aierr.FieldIssue{{
						Field:  "provider",
						Code:   aierr.CodeRequired,
						Reason: "must be specified when default_provider is empty",
					}},
				},
			}
		}
		selected = c.defaultProvider
	} else if strings.TrimSpace(selected) == "" {
		return provider.Provider{}, &aierr.Error{
			Kind:      aierr.KindValidation,
			Op:        op,
			Model:     model,
			Operation: string(provider.OperationChat),
			Message:   "invalid provider id",
			Err: &aierr.ValidationError{
				Issues: []aierr.FieldIssue{{
					Field:  "provider",
					Code:   aierr.CodeInvalidValue,
					Reason: "must not be whitespace-only",
				}},
			},
		}
	}

	p, ok := c.providers[selected]
	if !ok {
		return provider.Provider{}, &aierr.Error{
			Kind:       aierr.KindValidation,
			Op:         op,
			ProviderID: selected,
			Model:      model,
			Operation:  string(provider.OperationChat),
			Message:    fmt.Sprintf("provider %q is not configured", selected),
		}
	}
	return p, nil
}
