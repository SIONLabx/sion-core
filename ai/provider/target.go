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
func Resolve(provider Provider, model string, operation Operation) (Target, error) {
	prefix := providerFieldPrefix(provider.ID)
	var errs []error

	if strings.TrimSpace(provider.ID) == "" {
		errs = append(errs, errors.New("provider.id: must not be blank"))
	}
	if strings.TrimSpace(model) == "" {
		errs = append(errs, errors.New("model: must not be blank"))
	}

	opBlank := strings.TrimSpace(string(operation)) == ""
	if opBlank {
		errs = append(errs, errors.New("operation: must not be blank"))
	}

	baseURLOK := true
	if reason := validateBaseURL(provider.BaseURL); reason != "" {
		baseURLOK = false
		errs = append(errs, fmt.Errorf("%s.base_url: %s", prefix, reason))
	}

	// 操作非空白时精确查找路由，避免为空操作重复生成“路由不存在”的衍生错误。
	var route Route
	routePathOK := false
	if !opBlank {
		foundRoute, ok := provider.Routes[operation]
		if !ok {
			errs = append(errs, fmt.Errorf("%s.routes[%s]: route is not configured", prefix, operation))
		} else {
			route = foundRoute
			if strings.TrimSpace(string(route.Protocol)) == "" {
				errs = append(errs, fmt.Errorf("%s.routes[%s].protocol: must not be blank", prefix, operation))
			}
			if reason := validateRoutePath(route.Path); reason != "" {
				errs = append(errs, fmt.Errorf("%s.routes[%s].path: %s", prefix, operation, reason))
			} else {
				routePathOK = true
			}
		}
	}

	// 复制并规范化请求头，隔离共享配置，同时检查空白头名与大小写重复键冲突。
	headers, seenHeaders, headerErrs := cloneAndValidateHeaders(provider.Headers, prefix)
	errs = append(errs, headerErrs...)

	if auth := provider.Auth; auth != nil {
		headerNameOK := false
		if strings.TrimSpace(auth.HeaderName) == "" {
			errs = append(errs, fmt.Errorf("%s.auth.header_name: must not be blank", prefix))
		} else if auth.HeaderName != strings.TrimSpace(auth.HeaderName) {
			errs = append(errs, fmt.Errorf("%s.auth.header_name: must not have leading or trailing whitespace", prefix))
		} else {
			headerNameOK = true
		}

		if auth.Prefix != strings.TrimSpace(auth.Prefix) {
			errs = append(errs, fmt.Errorf("%s.auth.prefix: must not have leading or trailing whitespace", prefix))
		}
		if strings.TrimSpace(auth.Value) == "" {
			errs = append(errs, fmt.Errorf("%s.auth.value: must not be blank", prefix))
		}

		// 认证头只允许一个配置来源，避免覆盖 Headers 中的值或发送重复认证。
		// 基于键集合判断而非 Get：即使 Headers 中已有空字符串或空切片也属于冲突。
		if headerNameOK {
			canonicalAuthHeader := http.CanonicalHeaderKey(auth.HeaderName)
			if _, exists := seenHeaders[canonicalAuthHeader]; exists {
				errs = append(errs, fmt.Errorf(
					"%s.auth: header %q is already configured in %s.headers",
					prefix,
					auth.HeaderName,
					prefix,
				))
			}
		}
	}

	if err := errors.Join(errs...); err != nil {
		return Target{}, err
	}

	var endpoint string
	if baseURLOK && routePathOK {
		var err error
		endpoint, err = url.JoinPath(provider.BaseURL, route.Path)
		if err != nil {
			// 不透传底层 *url.Error 或原始 BaseURL，防止泄露误填在地址中的敏感参数。
			return Target{}, fmt.Errorf("%s.endpoint: failed to join base_url and route path", prefix)
		}
	}

	if auth := provider.Auth; auth != nil {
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

func providerFieldPrefix(id string) string {
	if strings.TrimSpace(id) == "" {
		return "provider"
	}
	return fmt.Sprintf("provider(id=%s)", id)
}

func validateBaseURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "must not be blank"
	}
	if raw != strings.TrimSpace(raw) {
		return "must not have leading or trailing whitespace"
	}
	if strings.Contains(raw, "\\") {
		return "must not contain backslashes"
	}
	if strings.ContainsAny(raw, "?#") {
		return "must not contain query or fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "must be a valid http or https URL"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "scheme must be http or https"
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "host must not be empty"
	}
	if u.User != nil {
		return "must not contain embedded user credentials"
	}
	return ""
}

func validateRoutePath(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "must not be blank"
	}
	if raw != strings.TrimSpace(raw) {
		return "must not have leading or trailing whitespace"
	}
	if strings.Contains(raw, "\\") {
		return "must not contain backslashes"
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
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return "must be a relative endpoint path, not an absolute URL"
	}
	unescaped, err := url.PathUnescape(raw)
	if err != nil {
		return "contains invalid percent-encoding"
	}
	if strings.Contains(unescaped, "\\") {
		return "must not contain backslashes"
	}
	if strings.HasPrefix(unescaped, "//") {
		return "must not start with '//'"
	}
	if hasDotPathSegment(raw) || hasDotPathSegment(unescaped) {
		return "must not contain '.' or '..' path segments"
	}
	return ""
}

func hasDotPathSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func cloneAndValidateHeaders(src http.Header, prefix string) (http.Header, map[string]string, []error) {
	dst := make(http.Header, len(src))
	seen := make(map[string]string, len(src))
	if len(src) == 0 {
		return dst, seen, nil
	}

	// 排序后遍历，确保重复键冲突与多错误顺序稳定，不依赖 Go map 的随机遍历顺序。
	keys := slices.Sorted(maps.Keys(src))
	var errs []error
	for _, rawName := range keys {
		if strings.TrimSpace(rawName) == "" {
			errs = append(errs, fmt.Errorf("%s.headers: header name must not be blank", prefix))
			continue
		}
		if rawName != strings.TrimSpace(rawName) {
			errs = append(errs, fmt.Errorf("%s.headers[%q]: header name must not have leading or trailing whitespace", prefix, rawName))
			continue
		}
		canonical := http.CanonicalHeaderKey(rawName)
		if firstName, exists := seen[canonical]; exists {
			errs = append(errs, fmt.Errorf(
				"%s.headers: duplicate header %q conflicts with %q",
				prefix,
				rawName,
				firstName,
			))
			continue
		}
		seen[canonical] = rawName
		dst[canonical] = slices.Clone(src[rawName])
	}
	return dst, seen, errs
}
