// 合并配置，得到一次调用的目标。

package provider

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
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

// Resolve 把已选定的入口配置、模型 ID 和操作，转换成一次调用所需的 Target。
func Resolve(p Provider, model string, operation Operation) (Target, error) {
	var errs []error
	prefix := "provider"
	if strings.TrimSpace(p.ID) == "" {
		errs = append(errs, errors.New("provider.id: must not be blank"))
	} else {
		prefix = fmt.Sprintf("provider(id=%s)", p.ID)
	}
	if strings.TrimSpace(model) == "" {
		errs = append(errs, errors.New("model: must not be blank"))
	}

	missingOperation := strings.TrimSpace(string(operation)) == ""
	if missingOperation {
		errs = append(errs, errors.New("operation: must not be blank"))
	}
	baseURL, reason := parseBaseURL(p.BaseURL)
	if reason != "" {
		errs = append(errs, fmt.Errorf("%s.base_url: %s", prefix, reason))
	}
	route, found := p.Routes[operation]
	if !missingOperation {
		field := fmt.Sprintf("%s.routes[%s]", prefix, operation)
		errs = append(errs, validateRoute(route, found, field)...)
	}

	headers, headerErrs := resolveHeaders(p.Headers, p.Auth, prefix)
	errs = append(errs, headerErrs...)
	if err := errors.Join(errs...); err != nil {
		return Target{}, err
	}
	return Target{
		ProviderID: p.ID,
		Model:      model,
		Operation:  operation,
		Protocol:   route.Protocol,
		Endpoint:   baseURL.JoinPath(route.Path).String(),
		Headers:    headers,
	}, nil
}

func validateRoute(route Route, found bool, field string) []error {
	if !found {
		return []error{fmt.Errorf("%s: route is not configured", field)}
	}
	var errs []error
	if strings.TrimSpace(string(route.Protocol)) == "" {
		errs = append(errs, fmt.Errorf("%s.protocol: must not be blank", field))
	}
	if reason := validateRoutePath(route.Path); reason != "" {
		errs = append(errs, fmt.Errorf("%s.path: %s", field, reason))
	}
	return errs
}

func validateURLText(raw string) string {
	if reason := validateSpacing(raw); reason != "" {
		return reason
	}
	if strings.Contains(raw, "\\") {
		return "must not contain backslashes"
	}
	return ""
}

// 只返回字段原因，避免 URL 解析错误把地址中的凭证带入日志。
func parseBaseURL(raw string) (*url.URL, string) {
	if reason := validateURLText(raw); reason != "" {
		return nil, reason
	}
	if strings.ContainsAny(raw, "?#") {
		return nil, "must not contain query or fragment"
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, "must be a valid http or https URL"
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, "scheme must be http or https"
	case u.Hostname() == "":
		return nil, "host must not be empty"
	case u.User != nil:
		return nil, "must not contain embedded user credentials"
	}
	return u, ""
}

func validateRoutePath(raw string) string {
	if reason := validateURLText(raw); reason != "" {
		return reason
	}
	if strings.HasPrefix(raw, "//") {
		return "must not start with '//'"
	}
	if strings.ContainsAny(raw, "?#") {
		return "must not contain query or fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "must be a valid endpoint path"
	}
	if u.Scheme != "" {
		return "must be a relative endpoint path, not an absolute URL"
	}
	// URL.Path 已解码，编码后的斜杠和点路径段也在这里检查。
	if strings.Contains(u.Path, "\\") {
		return "must not contain backslashes"
	}
	if strings.HasPrefix(u.Path, "//") {
		return "must not start with '//'"
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return "must not contain '.' or '..' path segments"
		}
	}
	return ""
}

func resolveHeaders(src http.Header, auth *Auth, prefix string) (http.Header, []error) {
	headers, seen, errs := copyHeaders(src, prefix)
	if auth == nil {
		return headers, errs
	}
	errs = append(errs, authFieldErrors(auth, seen, prefix)...)
	if len(errs) > 0 {
		return nil, errs
	}
	headers.Set(auth.HeaderName, authHeaderValue(auth))
	return headers, nil
}

// 按键名排序，使冲突错误的顺序稳定，并保留先出现的原始拼写。
func copyHeaders(src http.Header, prefix string) (http.Header, map[string]string, []error) {
	headers := make(http.Header, len(src))
	seen := make(map[string]string, len(src))
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(src)) {
		if err := headerNameError(name, prefix); err != nil {
			errs = append(errs, err)
			continue
		}
		key := strings.ToLower(name)
		if first, exists := seen[key]; exists {
			errs = append(errs, fmt.Errorf("%s.headers: duplicate header %q conflicts with %q", prefix, name, first))
			continue
		}
		seen[key] = name
		headers[http.CanonicalHeaderKey(name)] = slices.Clone(src[name])
	}
	return headers, seen, errs
}

func headerNameError(name, prefix string) error {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "":
		return fmt.Errorf("%s.headers: header name must not be blank", prefix)
	case trimmed != name:
		return fmt.Errorf("%s.headers[%q]: header name must not have leading or trailing whitespace", prefix, name)
	default:
		return nil
	}
}

func authFieldErrors(auth *Auth, seen map[string]string, prefix string) []error {
	var errs []error
	if reason := validateSpacing(auth.HeaderName); reason != "" {
		errs = append(errs, fmt.Errorf("%s.auth.header_name: %s", prefix, reason))
	}
	if auth.Prefix != strings.TrimSpace(auth.Prefix) {
		errs = append(errs, fmt.Errorf("%s.auth.prefix: must not have leading or trailing whitespace", prefix))
	}
	if strings.TrimSpace(auth.Value) == "" {
		errs = append(errs, fmt.Errorf("%s.auth.value: must not be blank", prefix))
	}
	if _, exists := seen[strings.ToLower(auth.HeaderName)]; exists {
		errs = append(errs, fmt.Errorf("%s.auth: header %q is already configured in %s.headers", prefix, auth.HeaderName, prefix))
	}
	return errs
}

func authHeaderValue(auth *Auth) string {
	if auth.Prefix == "" {
		return auth.Value
	}
	return auth.Prefix + " " + auth.Value
}

func validateSpacing(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "must not be blank"
	}
	if trimmed != value {
		return "must not have leading or trailing whitespace"
	}
	return ""
}
