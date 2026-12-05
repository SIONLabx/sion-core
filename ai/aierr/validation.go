// 字段问题、校验规则与一次校验的可读说明。

package aierr

import (
	"fmt"
	"strings"
)

// FieldIssue 一个字段的一条校验问题
type FieldIssue struct {
	Field  string // 定位SDK输入字段
	Code   string // 稳定的校验规则标识，供程序判断
	Reason string // 具体说明，例如 must not be blank
}

// 校验规则常量，填入 FieldIssue.Code。
const (
	CodeRequired     = "required"      // 字段不能为空
	CodeInvalidValue = "invalid_value" // 字段值不符合要求
	CodeConflict     = "conflict"      // 字段值与已有数据冲突
	CodeMissingRoute = "missing_route" // 当前操作没有对应路由
)

type ValidationError struct {
	Issues []FieldIssue // 按检查顺序保存所有问题，供调用方完整遍历
}

// 返回全部字段问题的可读文本，不写日志。
func (e *ValidationError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return "validation failed"
	}
	var b strings.Builder
	for i, issue := range e.Issues {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s [%s]: %s", issue.Field, issue.Code, issue.Reason)
	}
	return b.String()
}
