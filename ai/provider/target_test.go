// 验证入口配置解析、地址拼接、请求头与认证隔离及错误汇总。

package provider_test

import (
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/SIONLabx/sion-core/ai/provider"
)

func validProvider() provider.Provider {
	return provider.Provider{
		ID:      "codingplan",
		BaseURL: "http://127.0.0.1:8080/v1",
		Headers: http.Header{
			"X-Client": {"sion-core-demo"},
		},
		Auth: &provider.Auth{
			HeaderName: "Authorization",
			Prefix:     "Bearer",
			Value:      "test-token",
		},
		Routes: map[provider.Operation]provider.Route{
			provider.OperationChat: {
				Protocol: provider.ProtocolOpenAIChat,
				Path:     "/chat/completions",
			},
		},
	}
}

func snapshotProvider(p provider.Provider) provider.Provider {
	var headers http.Header
	if p.Headers != nil {
		headers = make(http.Header, len(p.Headers))
		for k, v := range p.Headers {
			headers[k] = slices.Clone(v)
		}
	}
	var auth *provider.Auth
	if p.Auth != nil {
		copied := *p.Auth
		auth = &copied
	}
	var routes map[provider.Operation]provider.Route
	if p.Routes != nil {
		routes = maps.Clone(p.Routes)
	}
	return provider.Provider{
		ID:      p.ID,
		BaseURL: p.BaseURL,
		Headers: headers,
		Auth:    auth,
		Routes:  routes,
	}
}

func assertZeroTarget(t *testing.T, got provider.Target) {
	t.Helper()
	if !reflect.DeepEqual(got, provider.Target{}) {
		t.Fatalf("expected zero Target on error, got %+v", got)
	}
}

func assertProviderUnchanged(t *testing.T, before, after provider.Provider) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("provider input was mutated:\nbefore: %#v\nafter:  %#v", before, after)
	}
}

func TestResolve_SuccessAndVerbatimValues(t *testing.T) {
	p := validProvider()
	snap := snapshotProvider(p)

	got, err := provider.Resolve(p, "deepseek/deepseek-v4-pro", provider.OperationChat)
	if err != nil {
		t.Fatalf("Resolve returned unexpected error: %v", err)
	}
	assertProviderUnchanged(t, snap, p)

	if got.ProviderID != "codingplan" {
		t.Errorf("ProviderID = %q, want %q", got.ProviderID, "codingplan")
	}
	if got.Model != "deepseek/deepseek-v4-pro" {
		t.Errorf("Model = %q, want %q", got.Model, "deepseek/deepseek-v4-pro")
	}
	if got.Operation != provider.OperationChat {
		t.Errorf("Operation = %q, want %q", got.Operation, provider.OperationChat)
	}
	if got.Protocol != provider.ProtocolOpenAIChat {
		t.Errorf("Protocol = %q, want %q", got.Protocol, provider.ProtocolOpenAIChat)
	}
	if got.Endpoint != "http://127.0.0.1:8080/v1/chat/completions" {
		t.Errorf("Endpoint = %q, want %q", got.Endpoint, "http://127.0.0.1:8080/v1/chat/completions")
	}
	wantHeaders := http.Header{
		"X-Client":      {"sion-core-demo"},
		"Authorization": {"Bearer test-token"},
	}
	if !reflect.DeepEqual(got.Headers, wantHeaders) {
		t.Errorf("Headers = %#v, want %#v", got.Headers, wantHeaders)
	}

	// 非空字符串首尾空白与自定义协议 ID 均原样保留，不擅自裁剪。
	pCustom := validProvider()
	pCustom.ID = " custom-entry "
	pCustom.Routes[provider.OperationChat] = provider.Route{
		Protocol: provider.Protocol("custom-chat-proto"),
		Path:     "/messages",
	}
	gotCustom, err := provider.Resolve(pCustom, "  unregistered/model-v1  ", provider.OperationChat)
	if err != nil {
		t.Fatalf("Resolve custom returned unexpected error: %v", err)
	}
	if gotCustom.ProviderID != " custom-entry " {
		t.Errorf("ProviderID = %q, want verbatim %q", gotCustom.ProviderID, " custom-entry ")
	}
	if gotCustom.Model != "  unregistered/model-v1  " {
		t.Errorf("Model = %q, want verbatim %q", gotCustom.Model, "  unregistered/model-v1  ")
	}
	if gotCustom.Protocol != provider.Protocol("custom-chat-proto") {
		t.Errorf("Protocol = %q, want %q", gotCustom.Protocol, "custom-chat-proto")
	}
}

func TestResolve_SameModelFollowsProviderRoute(t *testing.T) {
	modelID := "deepseek/deepseek-v4-pro"

	openAIEntry := validProvider()
	anthropicEntry := provider.Provider{
		ID:      "anthropic-proxy",
		BaseURL: "https://127.0.0.1:8443/api/anthropic/v1",
		Auth: &provider.Auth{
			HeaderName: "x-api-key",
			Value:      "proxy-token",
		},
		Routes: map[provider.Operation]provider.Route{
			provider.OperationChat: {
				Protocol: provider.Protocol("anthropic-messages"),
				Path:     "/messages",
			},
		},
	}

	t1, err := provider.Resolve(openAIEntry, modelID, provider.OperationChat)
	if err != nil {
		t.Fatalf("openAIEntry Resolve error: %v", err)
	}
	t2, err := provider.Resolve(anthropicEntry, modelID, provider.OperationChat)
	if err != nil {
		t.Fatalf("anthropicEntry Resolve error: %v", err)
	}

	if t1.Protocol != provider.ProtocolOpenAIChat || t1.Endpoint != "http://127.0.0.1:8080/v1/chat/completions" {
		t.Errorf("unexpected t1: %+v", t1)
	}
	if t2.Protocol != provider.Protocol("anthropic-messages") || t2.Endpoint != "https://127.0.0.1:8443/api/anthropic/v1/messages" {
		t.Errorf("unexpected t2: %+v", t2)
	}
	if t2.Headers.Get("X-Api-Key") != "proxy-token" {
		t.Errorf("t2 X-Api-Key = %q, want %q", t2.Headers.Get("X-Api-Key"), "proxy-token")
	}
}

func TestResolve_EndpointJoiningVariants(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		path    string
		want    string
	}{
		{
			name:    "v1 without trailing slash and leading slash path",
			baseURL: "http://127.0.0.1:8080/v1",
			path:    "/chat/completions",
			want:    "http://127.0.0.1:8080/v1/chat/completions",
		},
		{
			name:    "v1 with trailing slash and relative path",
			baseURL: "http://127.0.0.1:8080/v1/",
			path:    "chat/completions",
			want:    "http://127.0.0.1:8080/v1/chat/completions",
		},
		{
			name:    "both slashes present",
			baseURL: "http://127.0.0.1:8080/v1/",
			path:    "/chat/completions",
			want:    "http://127.0.0.1:8080/v1/chat/completions",
		},
		{
			name:    "root base URL without version prefix",
			baseURL: "http://127.0.0.1:8080",
			path:    "/chat/completions",
			want:    "http://127.0.0.1:8080/chat/completions",
		},
		{
			name:    "root base URL without slashes",
			baseURL: "http://127.0.0.1:8080",
			path:    "chat/completions",
			want:    "http://127.0.0.1:8080/chat/completions",
		},
		{
			name:    "ark style api/v3 prefix preserved",
			baseURL: "http://127.0.0.1:8080/api/v3",
			path:    "/chat/completions",
			want:    "http://127.0.0.1:8080/api/v3/chat/completions",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validProvider()
			p.BaseURL = tc.baseURL
			p.Routes[provider.OperationChat] = provider.Route{
				Protocol: provider.ProtocolOpenAIChat,
				Path:     tc.path,
			}

			got, err := provider.Resolve(p, "test-model", provider.OperationChat)
			if err != nil {
				t.Fatalf("Resolve(%q, %q) unexpected error: %v", tc.baseURL, tc.path, err)
			}
			if got.Endpoint != tc.want {
				t.Errorf("Endpoint = %q, want %q", got.Endpoint, tc.want)
			}
		})
	}
}

func TestResolve_BlankInputsAndRoutes(t *testing.T) {
	t.Run("blank provider id", func(t *testing.T) {
		p := validProvider()
		p.ID = " \t\n "
		got, err := provider.Resolve(p, "m", provider.OperationChat)
		if err == nil || !strings.Contains(err.Error(), "provider.id") {
			t.Fatalf("expected provider.id error, got %v", err)
		}
		assertZeroTarget(t, got)
	})

	t.Run("blank model", func(t *testing.T) {
		p := validProvider()
		got, err := provider.Resolve(p, "   ", provider.OperationChat)
		if err == nil || !strings.Contains(err.Error(), "model") {
			t.Fatalf("expected model error, got %v", err)
		}
		assertZeroTarget(t, got)
	})

	t.Run("blank operation does not emit duplicate missing route error", func(t *testing.T) {
		p := validProvider()
		got, err := provider.Resolve(p, "m", provider.Operation("  "))
		if err == nil || !strings.Contains(err.Error(), "operation") {
			t.Fatalf("expected operation error, got %v", err)
		}
		if strings.Contains(err.Error(), ".routes[") {
			t.Fatalf("blank operation should not produce missing-route error, got %v", err)
		}
		assertZeroTarget(t, got)
	})

	routeCases := []struct {
		name      string
		routes    map[provider.Operation]provider.Route
		operation provider.Operation
		wantField string
	}{
		{
			name:      "nil routes",
			routes:    nil,
			operation: provider.OperationChat,
			wantField: "provider(id=codingplan).routes[chat]",
		},
		{
			name:      "empty routes",
			routes:    map[provider.Operation]provider.Route{},
			operation: provider.OperationChat,
			wantField: "provider(id=codingplan).routes[chat]",
		},
		{
			name: "missing requested operation",
			routes: map[provider.Operation]provider.Route{
				provider.Operation("images"): {Protocol: "openai-images", Path: "/images/generations"},
			},
			operation: provider.OperationChat,
			wantField: "provider(id=codingplan).routes[chat]",
		},
		{
			name: "blank route protocol",
			routes: map[provider.Operation]provider.Route{
				provider.OperationChat: {Protocol: " \t ", Path: "/chat/completions"},
			},
			operation: provider.OperationChat,
			wantField: "provider(id=codingplan).routes[chat].protocol",
		},
	}

	for _, tc := range routeCases {
		t.Run(tc.name, func(t *testing.T) {
			p := validProvider()
			p.Routes = tc.routes
			got, err := provider.Resolve(p, "m", tc.operation)
			if err == nil || !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("expected error containing %q, got %v", tc.wantField, err)
			}
			assertZeroTarget(t, got)
		})
	}
}

func TestResolve_InvalidBaseURLAndNoSecretLeak(t *testing.T) {
	cases := []struct {
		name       string
		baseURL    string
		secretText string
	}{
		{name: "empty", baseURL: ""},
		{name: "whitespace", baseURL: "   "},
		{name: "surrounding spaces", baseURL: " http://127.0.0.1:8080/v1 "},
		{name: "relative path", baseURL: "/v1"},
		{name: "missing scheme", baseURL: "127.0.0.1:8080/v1"},
		{name: "empty host", baseURL: "http:///v1"},
		{name: "port without hostname", baseURL: "http://:8080/v1"},
		{name: "non-http scheme", baseURL: "ftp://127.0.0.1:8080/v1"},
		{name: "opaque scheme", baseURL: "http:127.0.0.1/v1"},
		{name: "backslash", baseURL: `http://127.0.0.1:8080\v1`},
		{
			name:       "embedded userinfo",
			baseURL:    "http://dev:url-secret-123@127.0.0.1:8080/v1",
			secretText: "url-secret-123",
		},
		{
			name:       "embedded userinfo with parse failure",
			baseURL:    "http://dev:parse-secret-456@127.0.0.1:badport/v1",
			secretText: "parse-secret-456",
		},
		{
			name:       "query string",
			baseURL:    "http://127.0.0.1:8080/v1?api_key=query-secret-789",
			secretText: "query-secret-789",
		},
		{
			name:    "empty query delimiter",
			baseURL: "http://127.0.0.1:8080/v1?",
		},
		{
			name:       "fragment",
			baseURL:    "http://127.0.0.1:8080/v1#frag-secret-000",
			secretText: "frag-secret-000",
		},
		{
			name:    "empty fragment delimiter",
			baseURL: "http://127.0.0.1:8080/v1#",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validProvider()
			p.BaseURL = tc.baseURL
			snap := snapshotProvider(p)

			got, err := provider.Resolve(p, "m", provider.OperationChat)
			assertProviderUnchanged(t, snap, p)
			if err == nil {
				t.Fatalf("expected error for baseURL %q, got Target %+v", tc.baseURL, got)
			}
			assertZeroTarget(t, got)
			if !strings.Contains(err.Error(), "provider(id=codingplan).base_url") {
				t.Errorf("expected base_url field location in error, got %q", err.Error())
			}
			if tc.secretText != "" && strings.Contains(err.Error(), tc.secretText) {
				t.Fatalf("error leaked secret %q: %q", tc.secretText, err.Error())
			}
		})
	}
}

func TestResolve_InvalidRoutePath(t *testing.T) {
	paths := []struct {
		name string
		path string
	}{
		{name: "empty", path: ""},
		{name: "whitespace", path: "   "},
		{name: "surrounding spaces", path: " /chat/completions "},
		{name: "absolute http URL", path: "http://127.0.0.1:9090/chat/completions"},
		{name: "scheme-relative URL", path: "//127.0.0.1:9090/chat/completions"},
		{name: "encoded leading double slash", path: "/%2f127.0.0.1/chat"},
		{name: "with query", path: "/chat/completions?stream=false"},
		{name: "with empty query", path: "/chat/completions?"},
		{name: "with fragment", path: "/chat/completions#section"},
		{name: "single dot", path: "."},
		{name: "double dot", path: ".."},
		{name: "leading dot segment", path: "./chat/completions"},
		{name: "parent traversal escaping v1", path: "../chat/completions"},
		{name: "middle dot segment", path: "/chat/./completions"},
		{name: "middle parent traversal", path: "/chat/../completions"},
		{name: "percent-encoded dot segment", path: "/%2e/chat/completions"},
		{name: "percent-encoded parent traversal", path: "/%2e%2e/chat/completions"},
		{name: "mixed encoded parent traversal", path: "/%2E./chat/completions"},
		{name: "invalid percent encoding", path: "/chat/%zz/completions"},
		{name: "backslash path", path: `\chat\completions`},
	}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			p := validProvider()
			p.Routes[provider.OperationChat] = provider.Route{
				Protocol: provider.ProtocolOpenAIChat,
				Path:     tc.path,
			}

			got, err := provider.Resolve(p, "m", provider.OperationChat)
			if err == nil {
				t.Fatalf("expected error for route path %q, got Target %+v", tc.path, got)
			}
			assertZeroTarget(t, got)
			if !strings.Contains(err.Error(), "provider(id=codingplan).routes[chat].path") {
				t.Errorf("expected route path field location, got %q", err.Error())
			}
		})
	}
}

func TestResolve_HeadersAuthAndIsolation(t *testing.T) {
	t.Run("nil auth and nil headers produce writable independent headers", func(t *testing.T) {
		p := validProvider()
		p.Auth = nil
		p.Headers = nil

		got, err := provider.Resolve(p, "m", provider.OperationChat)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Headers == nil || len(got.Headers) != 0 {
			t.Fatalf("expected empty non-nil Headers, got %#v", got.Headers)
		}
		got.Headers.Set("Content-Type", "application/json")
		if p.Headers != nil {
			t.Fatalf("mutating Target.Headers mutated Provider.Headers: %#v", p.Headers)
		}
	})

	t.Run("prefixless auth preserves value verbatim and header value order", func(t *testing.T) {
		p := validProvider()
		p.Headers = http.Header{
			"x-trace": {"first", "second"},
		}
		p.Auth = &provider.Auth{
			HeaderName: "x-api-key",
			Prefix:     "",
			Value:      " raw-token-with-spaces ",
		}

		got, err := provider.Resolve(p, "m", provider.OperationChat)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Headers.Get("X-Api-Key") != " raw-token-with-spaces " {
			t.Errorf("X-Api-Key = %q, want %q", got.Headers.Get("X-Api-Key"), " raw-token-with-spaces ")
		}
		if !slices.Equal(got.Headers.Values("X-Trace"), []string{"first", "second"}) {
			t.Errorf("X-Trace values = %v, want [first second]", got.Headers.Values("X-Trace"))
		}
	})

	t.Run("invalid auth fields are rejected without leaking value", func(t *testing.T) {
		authCases := []struct {
			name string
			auth provider.Auth
			want string
		}{
			{
				name: "blank header name",
				auth: provider.Auth{HeaderName: "  ", Prefix: "Bearer", Value: "secret-val"},
				want: ".auth.header_name",
			},
			{
				name: "header name with whitespace",
				auth: provider.Auth{HeaderName: " Authorization ", Prefix: "Bearer", Value: "secret-val"},
				want: ".auth.header_name",
			},
			{
				name: "prefix with whitespace",
				auth: provider.Auth{HeaderName: "Authorization", Prefix: "Bearer ", Value: "secret-val"},
				want: ".auth.prefix",
			},
			{
				name: "whitespace-only prefix",
				auth: provider.Auth{HeaderName: "Authorization", Prefix: " ", Value: "secret-val"},
				want: ".auth.prefix",
			},
			{
				name: "blank value",
				auth: provider.Auth{HeaderName: "Authorization", Prefix: "Bearer", Value: " \t "},
				want: ".auth.value",
			},
		}

		for _, tc := range authCases {
			t.Run(tc.name, func(t *testing.T) {
				p := validProvider()
				a := tc.auth
				p.Auth = &a
				got, err := provider.Resolve(p, "m", provider.OperationChat)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected error containing %q, got %v", tc.want, err)
				}
				if strings.Contains(err.Error(), "secret-val") {
					t.Fatalf("error leaked auth value: %q", err.Error())
				}
				assertZeroTarget(t, got)
			})
		}
	})

	t.Run("auth conflicts with existing headers including case difference and empty values", func(t *testing.T) {
		conflictHeaders := []http.Header{
			{"Authorization": {"Bearer caller-token"}},
			{"authorization": {"Bearer caller-token"}},
			{"authorization": {""}},
			{"authorization": {}},
			{"authorization": nil},
		}
		for i, hdrs := range conflictHeaders {
			p := validProvider()
			p.Headers = hdrs
			snap := snapshotProvider(p)

			got, err := provider.Resolve(p, "m", provider.OperationChat)
			assertProviderUnchanged(t, snap, p)
			if err == nil || !strings.Contains(err.Error(), ".auth") {
				t.Fatalf("case %d: expected auth conflict error, got %v", i, err)
			}
			if strings.Contains(err.Error(), "test-token") || strings.Contains(err.Error(), "caller-token") {
				t.Fatalf("case %d: error leaked token: %q", i, err.Error())
			}
			assertZeroTarget(t, got)
		}
	})

	t.Run("duplicate case-insensitive header keys and blank header names fail deterministically", func(t *testing.T) {
		p := validProvider()
		p.Headers = http.Header{
			"X-Client": {"a"},
			"x-client": {"b"},
		}
		got, err := provider.Resolve(p, "m", provider.OperationChat)
		if err == nil || !strings.Contains(err.Error(), "provider(id=codingplan).headers") {
			t.Fatalf("expected duplicate headers error, got %v", err)
		}
		assertZeroTarget(t, got)

		pBlank := validProvider()
		pBlank.Headers = http.Header{"   ": {"v"}}
		gotBlank, errBlank := provider.Resolve(pBlank, "m", provider.OperationChat)
		if errBlank == nil || !strings.Contains(errBlank.Error(), "provider(id=codingplan).headers") {
			t.Fatalf("expected blank header name error, got %v", errBlank)
		}
		assertZeroTarget(t, gotBlank)

		pSpace := validProvider()
		pSpace.Headers = http.Header{" X-Client ": {"v"}}
		gotSpace, errSpace := provider.Resolve(pSpace, "m", provider.OperationChat)
		if errSpace == nil || !strings.Contains(errSpace.Error(), "provider(id=codingplan).headers") {
			t.Fatalf("expected header whitespace error, got %v", errSpace)
		}
		assertZeroTarget(t, gotSpace)
	})

	t.Run("two resolves and provider headers are mutually isolated", func(t *testing.T) {
		backing := make([]string, 2, 8)
		backing[0] = "v1"
		backing[1] = "v2"

		p := validProvider()
		p.Headers = http.Header{
			"X-Custom": backing,
		}

		t1, err := provider.Resolve(p, "m1", provider.OperationChat)
		if err != nil {
			t.Fatalf("t1 Resolve error: %v", err)
		}
		t2, err := provider.Resolve(p, "m2", provider.OperationChat)
		if err != nil {
			t.Fatalf("t2 Resolve error: %v", err)
		}

		// 修改 t1 的值切片元素、追加元素以及增删键，不影响 p 和 t2。
		t1.Headers["X-Custom"][0] = "mutated-t1"
		t1.Headers["X-Custom"] = append(t1.Headers["X-Custom"], "extra-t1")
		t1.Headers.Set("Authorization", "Bearer changed")
		t1.Headers.Set("X-Only-T1", "1")

		// 再修改原 Provider.Headers，不影响已生成的 t2。
		p.Headers["X-Custom"][1] = "mutated-provider"
		p.Headers.Set("X-Added-Later", "later")

		if !slices.Equal(t2.Headers.Values("X-Custom"), []string{"v1", "v2"}) {
			t.Fatalf("t2 X-Custom was affected: %v", t2.Headers.Values("X-Custom"))
		}
		if t2.Headers.Get("Authorization") != "Bearer test-token" {
			t.Fatalf("t2 Authorization was affected: %q", t2.Headers.Get("Authorization"))
		}
		if t2.Headers.Get("X-Only-T1") != "" || t2.Headers.Get("X-Added-Later") != "" {
			t.Fatalf("t2 headers leaked keys from t1 or provider: %#v", t2.Headers)
		}
		if backing[0] != "v1" {
			t.Fatalf("original backing slice element 0 mutated: %q", backing[0])
		}
	})
}

func TestResolve_AggregatesIndependentErrorsWithoutLeakingSecrets(t *testing.T) {
	p := provider.Provider{
		ID:      "   ",
		BaseURL: "http://admin:top-secret-pw@127.0.0.1:8080/v1?key=top-secret-key",
		Headers: http.Header{
			"Authorization": {"Bearer header-secret"},
			"authorization": {"Bearer header-secret-2"},
		},
		Auth: &provider.Auth{
			HeaderName: "Authorization",
			Prefix:     " Bearer ",
			Value:      "   ",
		},
		Routes: map[provider.Operation]provider.Route{
			provider.OperationChat: {
				Protocol: "  ",
				Path:     "../escape",
			},
		},
	}
	snap := snapshotProvider(p)

	got, err := provider.Resolve(p, " \t ", provider.OperationChat)
	assertProviderUnchanged(t, snap, p)
	if err == nil {
		t.Fatal("expected aggregated validation error, got nil")
	}
	assertZeroTarget(t, got)

	msg := err.Error()
	expectedParts := []string{
		"provider.id",
		"model",
		"provider.base_url",
		"provider.routes[chat].protocol",
		"provider.routes[chat].path",
		"provider.headers",
		"provider.auth.prefix",
		"provider.auth.value",
		"provider.auth:",
	}
	for _, want := range expectedParts {
		if !strings.Contains(msg, want) {
			t.Errorf("aggregated error missing %q;\nfull error:\n%s", want, msg)
		}
	}

	forbiddenSecrets := []string{
		"top-secret-pw",
		"top-secret-key",
		"header-secret",
	}
	for _, secret := range forbiddenSecrets {
		if strings.Contains(msg, secret) {
			t.Fatalf("aggregated error leaked secret %q:\n%s", secret, msg)
		}
	}
}
