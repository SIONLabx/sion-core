// 调用失败的分类、摘要与底层原因。

package aierr

import (
	"errors"
	"fmt"
	"strings"
)

type Kind string

const (
	KindValidation  Kind = "validation"  // 本地请求、参数或配置校验失败
	KindTransport   Kind = "transport"   // 连接、发送、读取失败，或原因链中的取消、超时
	KindHTTP        Kind = "http"        // 上游返回非成功 HTTP 状态
	KindDecode      Kind = "decode"      // 解码响应失败
	KindUnsupported Kind = "unsupported" // 不支持的特性或模型
)

type Error struct {
	Kind         Kind   // SDK 失败分类，由创建错误的位置明确填写
	Op           string // 代码中的失败位置，例如 provider.Resolve；未知时为空
	ProviderID   string // 已知入口 ID，未取得时为空
	Model        string // 本次请求模型的原始值，未取得时为空
	Operation    string // 业务操作，例如 chat；未取得时为空
	Message      string // SDK 控制的简短说明，例如 validation failed
	StatusCode   int    // 实际取得的 HTTP 状态；没有响应时为 0
	UpstreamCode string // 上游报告的原生错误码，缺失时为空
	RequestID    string // 上游请求标识，缺失时为空
	Err          error  // 要保留的底层原因；没有独立原因时允许为 nil
}

// 返回SDK调用失败的简短摘要
func (e *Error) Error() string {
	if e == nil {
		return "sdk error"
	}
	summary := e.Message
	if summary == "" && e.Kind != "" {
		summary = string(e.Kind) + " failed"
	}
	if summary == "" {
		summary = "sdk error"
	}
	var b strings.Builder
	if e.Op != "" {
		fmt.Fprintf(&b, "%s: ", e.Op)
	}
	b.WriteString(summary)
	var validationError *ValidationError
	if errors.As(e.Err, &validationError) {
		b.WriteByte('\n')
		b.WriteString(validationError.Error())
	}
	return b.String()
}

// 返回实际保存的 Err，保留标准原因链
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
