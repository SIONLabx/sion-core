// 合并配置，得到一次调用的目标。

package provider

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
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
	var issues []aierr.FieldIssue
	if strings.TrimSpace(p.ID) == "" {
		issues = append(issues, requiredIssue("provider.id"))
	}
	if strings.TrimSpace(model) == "" {
		issues = append(issues, requiredIssue("model"))
	}

	missingOperation := strings.TrimSpace(string(operation)) == ""
	if missingOperation {
		issues = append(issues, requiredIssue("operation"))
	}
	baseURL, code, reason := parseBaseURL(p.BaseURL)
	if reason != "" {
		issues = append(issues, fieldIssue("provider.base_url", code, reason))
	}
	route, found := p.Routes[operation]
	if !missingOperation {
		field := fmt.Sprintf("provider.routes[%s]", operation)
		issues = append(issues, validateRoute(route, found, field)...)
	}

	headers, headerIssues := resolveHeaders(p.Headers, p.Auth)
	issues = append(issues, headerIssues...)
	if len(issues) > 0 {
		return Target{}, validationFailed(p, model, operation, issues)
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

func validationFailed(p Provider, model string, operation Operation, issues []aierr.FieldIssue) error {
	return &aierr.Error{
		Kind:       aierr.KindValidation,
		Op:         "provider.Resolve",
		ProviderID: p.ID,
		Model:      model,
		Operation:  string(operation),
		Message:    "validation failed",
		Err:        &aierr.ValidationError{Issues: issues},
	}
}

func requiredIssue(field string) aierr.FieldIssue {
	return fieldIssue(field, aierr.CodeRequired, "must not be blank")
}

func fieldIssue(field, code, reason string) aierr.FieldIssue {
	return aierr.FieldIssue{Field: field, Code: code, Reason: reason}
}

func validateRoute(route Route, found bool, field string) []aierr.FieldIssue {
	if !found {
		return []aierr.FieldIssue{{
			Field:  field,
			Code:   aierr.CodeMissingRoute,
			Reason: "route is not configured",
		}}
	}
	var issues []aierr.FieldIssue
	if strings.TrimSpace(string(route.Protocol)) == "" {
		issues = append(issues, requiredIssue(field+".protocol"))
	}
	if code, reason := validateRoutePath(route.Path); reason != "" {
		issues = append(issues, fieldIssue(field+".path", code, reason))
	}
	return issues
}

func validateURLText(raw string) (string, string) {
	if code, reason := validateSpacing(raw); reason != "" {
		return code, reason
	}
	if strings.Contains(raw, "\\") {
		return aierr.CodeInvalidValue, "must not contain backslashes"
	}
	return "", ""
}

// 返回规则和字段原因，避免 URL 解析错误把地址中的凭证带入日志。
func parseBaseURL(raw string) (*url.URL, string, string) {
	if code, reason := validateURLText(raw); reason != "" {
		return nil, code, reason
	}
	if strings.ContainsAny(raw, "?#") {
		return nil, aierr.CodeInvalidValue, "must not contain query or fragment"
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, aierr.CodeInvalidValue, "must be a valid http or https URL"
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, aierr.CodeInvalidValue, "scheme must be http or https"
	case u.Hostname() == "":
		return nil, aierr.CodeInvalidValue, "host must not be empty"
	case u.User != nil:
		return nil, aierr.CodeInvalidValue, "must not contain embedded user credentials"
	}
	return u, "", ""
}

func validateRoutePath(raw string) (string, string) {
	if code, reason := validateURLText(raw); reason != "" {
		return code, reason
	}
	if strings.HasPrefix(raw, "//") {
		return aierr.CodeInvalidValue, "must not start with '//'"
	}
	if strings.ContainsAny(raw, "?#") {
		return aierr.CodeInvalidValue, "must not contain query or fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return aierr.CodeInvalidValue, "must be a valid endpoint path"
	}
	if u.Scheme != "" {
		return aierr.CodeInvalidValue, "must be a relative endpoint path, not an absolute URL"
	}
	// URL.Path 已解码，编码后的斜杠和点路径段也在这里检查。
	if strings.Contains(u.Path, "\\") {
		return aierr.CodeInvalidValue, "must not contain backslashes"
	}
	if strings.HasPrefix(u.Path, "//") {
		return aierr.CodeInvalidValue, "must not start with '//'"
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return aierr.CodeInvalidValue, "must not contain '.' or '..' path segments"
		}
	}
	return "", ""
}

func resolveHeaders(src http.Header, auth *Auth) (http.Header, []aierr.FieldIssue) {
	headers, seen, issues := copyHeaders(src)
	if auth == nil {
		return headers, issues
	}
	issues = append(issues, authFieldIssues(auth, seen)...)
	if len(issues) > 0 {
		return nil, issues
	}
	headers.Set(auth.HeaderName, authHeaderValue(auth))
	return headers, nil
}

// 按键名排序，使冲突错误的顺序稳定，并保留先出现的原始拼写。
func copyHeaders(src http.Header) (http.Header, map[string]string, []aierr.FieldIssue) {
	headers := make(http.Header, len(src))
	seen := make(map[string]string, len(src))
	var issues []aierr.FieldIssue
	for _, name := range slices.Sorted(maps.Keys(src)) {
		if issue, ok := headerNameIssue(name); ok {
			issues = append(issues, issue)
			continue
		}
		key := strings.ToLower(name)
		if first, exists := seen[key]; exists {
			issues = append(issues, aierr.FieldIssue{
				Field:  "provider.headers",
				Code:   aierr.CodeConflict,
				Reason: fmt.Sprintf("duplicate header %q conflicts with %q", name, first),
			})
			continue
		}
		seen[key] = name
		headers[http.CanonicalHeaderKey(name)] = slices.Clone(src[name])
	}
	return headers, seen, issues
}

func headerNameIssue(name string) (aierr.FieldIssue, bool) {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "":
		return aierr.FieldIssue{
			Field:  "provider.headers",
			Code:   aierr.CodeRequired,
			Reason: "header name must not be blank",
		}, true
	case trimmed != name:
		return aierr.FieldIssue{
			Field:  fmt.Sprintf("provider.headers[%q]", name),
			Code:   aierr.CodeInvalidValue,
			Reason: "header name must not have leading or trailing whitespace",
		}, true
	default:
		return aierr.FieldIssue{}, false
	}
}

func authFieldIssues(auth *Auth, seen map[string]string) []aierr.FieldIssue {
	var issues []aierr.FieldIssue
	if code, reason := validateSpacing(auth.HeaderName); reason != "" {
		issues = append(issues, fieldIssue("provider.auth.header_name", code, reason))
	}
	if auth.Prefix != strings.TrimSpace(auth.Prefix) {
		issues = append(issues, aierr.FieldIssue{
			Field:  "provider.auth.prefix",
			Code:   aierr.CodeInvalidValue,
			Reason: "must not have leading or trailing whitespace",
		})
	}
	if strings.TrimSpace(auth.Value) == "" {
		issues = append(issues, requiredIssue("provider.auth.value"))
	}
	if _, exists := seen[strings.ToLower(auth.HeaderName)]; exists {
		issues = append(issues, aierr.FieldIssue{
			Field:  "provider.auth",
			Code:   aierr.CodeConflict,
			Reason: fmt.Sprintf("header %q is already configured in provider.headers", auth.HeaderName),
		})
	}
	return issues
}

func authHeaderValue(auth *Auth) string {
	if auth.Prefix == "" {
		return auth.Value
	}
	return auth.Prefix + " " + auth.Value
}

func validateSpacing(value string) (string, string) {
	trimmed := strings.TrimSpace(value)
	switch {
	case trimmed == "":
		return aierr.CodeRequired, "must not be blank"
	case trimmed != value:
		return aierr.CodeInvalidValue, "must not have leading or trailing whitespace"
	default:
		return "", ""
	}
}
