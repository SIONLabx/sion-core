// 合并配置，得到一次调用的目标。

package provider

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Target 表示已经解析好的单次调用目标
type Target struct {
	ProviderID string      `json:"provider_id"` // 来自选定 Provider 的本地标识
	Model      string      `json:"model"`       // 本次请求的模型 ID，原样保留
	Operation  Operation   `json:"operation"`   // 本次调用要执行的操作
	Protocol   Protocol    `json:"protocol"`    // 该操作路由中显式配置的协议
	Endpoint   string      `json:"endpoint"`    // BaseURL 与 Route.Path 组合后的最终地址
	Headers    http.Header `json:"headers"`     // 本次调用独立使用的有效请求头，包含显式配置的认证
}

// Resolve 把已选定的入口配置、模型 ID 和操作，转换成一次调用所需的 Target
func Resolve(provider Provider, model string, operation Operation) (Target, error) {
	if strings.TrimSpace(provider.ID) == "" || strings.TrimSpace(model) == "" || strings.TrimSpace(string(operation)) == "" {
		return Target{}, fmt.Errorf("providerID:%s,model:%s,operation:%s,cannot be empty", provider.ID, model, operation)
	}
	// 找到操作对应的路由
	route, ok := provider.Routes[operation]
	if !ok {
		return Target{}, fmt.Errorf("operation %s not found in provider %s", operation, provider.ID)
	}
	// 组合最终地址
	endpoint, err := url.JoinPath(provider.BaseURL, route.Path)
	if err != nil {
		return Target{}, fmt.Errorf("failed to join base URL:%s and route path:%s,error: %w", provider.BaseURL, route.Path, err)
	}
	// 复制请求头，避免本次添加认证时修改可被其他调用复用的入口配置。
	headers := provider.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	if auth := provider.Auth; auth != nil {
		var errs []error
		if strings.TrimSpace(auth.HeaderName) == "" {
			errs = append(errs, errors.New("provider.auth.header_name: must not be blank"))
		}
		if strings.TrimSpace(auth.Value) == "" {
			errs = append(errs, errors.New("provider.auth.value: must not be blank"))
		}
		if auth.Prefix != strings.TrimSpace(auth.Prefix) {
			errs = append(errs, errors.New("provider.auth.prefix: must not have leading or trailing whitespace"))
		}

		// 认证头只允许一个配置来源，避免覆盖 Headers 中的值或发送重复认证。
		// 遍历键并忽略大小写：Get 的空结果无法区分“没有该头”和“已有空值”。
		if strings.TrimSpace(auth.HeaderName) != "" {
			for name := range headers {
				if strings.EqualFold(name, auth.HeaderName) {
					errs = append(errs, fmt.Errorf(
						"provider.auth: header %q is already configured in provider.headers",
						auth.HeaderName,
					))
					break
				}
			}
		}

		// 汇总认证配置中可独立检查的问题；全部通过后才写入本次请求头。
		if err := errors.Join(errs...); err != nil {
			return Target{}, err
		}
		value := auth.Value
		if auth.Prefix != "" {
			// 前缀自身不带空白，分隔空格由这里统一添加；无前缀时保留原始凭证值。
			value = auth.Prefix + " " + value
		}
		headers.Set(auth.HeaderName, value)
	}
	return Target{
		ProviderID: provider.ID,
		Model:      model,
		Operation:  operation,
		Protocol:   route.Protocol,
		Endpoint:   endpoint,
		Headers:    headers,
	}, nil
}
