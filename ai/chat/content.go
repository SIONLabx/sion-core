// 有序的文本、图片、推理与工具内容块。

package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// ContentType 表示内容块的类型。
type ContentType string

const (
	ContentText     ContentType = "text"      // 文本内容块
	ContentToolCall ContentType = "tool_call" // 模型发起的工具调用内容块（仅允许出现在 Assistant 消息中）
)

func isValidContentType(t ContentType) bool {
	switch t {
	case ContentText, ContentToolCall:
		return true
	default:
		return false
	}
}

// ToolCall 表示模型在 Assistant 消息中发起的一次工具调用。
// Arguments 使用 json.RawMessage 原样保存完整 JSON 对象字节，避免经 float64 解码丢失大整数精度；
// 当上游返回的参数语法损坏或不是 JSON 对象时，Arguments 保持 nil（绝不伪造成空对象 {}），
// 原始文本保存在 RawArguments，并在 ArgumentsError 记录明确失败原因。
type ToolCall struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Arguments      json.RawMessage `json:"arguments,omitempty"`
	RawArguments   string          `json:"raw_arguments,omitempty"`
	ArgumentsError string          `json:"arguments_error,omitempty"`
}

// HasValidArguments 判断该工具调用是否持有完整、合法的 JSON 对象参数。
func (tc *ToolCall) HasValidArguments() bool {
	return tc != nil &&
		tc.ArgumentsError == "" &&
		tc.RawArguments == "" &&
		validateToolCallArgumentsJSON(tc.Arguments) == nil
}

// Validate 校验工具调用块的标识、工具名与参数状态自洽性。
func (tc *ToolCall) Validate() error {
	if tc == nil {
		return errors.New("tool_call is nil")
	}
	if err := validateToolCallID(tc.ID); err != nil {
		return err
	}
	if err := validateToolName(tc.Name); err != nil {
		return err
	}

	if tc.ArgumentsError == "" {
		if tc.RawArguments != "" {
			return errors.New("tool_call raw_arguments must be empty when arguments_error is not set")
		}
		if err := validateToolCallArgumentsJSON(tc.Arguments); err != nil {
			return err
		}
		return nil
	}

	if strings.TrimSpace(tc.ArgumentsError) == "" {
		return errors.New("tool_call arguments_error must not be whitespace only")
	}
	if len(bytes.TrimSpace(tc.Arguments)) > 0 {
		return errors.New("tool_call arguments must be nil when arguments_error is set")
	}
	return nil
}

// ContentBlock 表示一条消息中的单个有序内容块。
type ContentBlock struct {
	Type     ContentType `json:"type"`                // 内容块类型
	Text     string      `json:"text,omitempty"`      // 文本块文字（Type == ContentText 时使用）
	ToolCall *ToolCall   `json:"tool_call,omitempty"` // 工具调用载荷（Type == ContentToolCall 时使用）
}

// Validate 验证内容块合法性及其类型与载荷字段的互斥约束。
func (c *ContentBlock) Validate() error {
	if c == nil {
		return errors.New("content block is nil")
	}
	if !isValidContentType(c.Type) {
		return fmt.Errorf("invalid content type: %s", c.Type)
	}

	switch c.Type {
	case ContentText:
		if c.ToolCall != nil {
			return errors.New("text content block must not carry tool_call")
		}
		return nil
	case ContentToolCall:
		if c.Text != "" {
			return errors.New("tool_call content block must not carry text")
		}
		if err := c.ToolCall.Validate(); err != nil {
			return fmt.Errorf("tool_call: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("invalid content type: %s", c.Type)
	}
}

// NewContentBlock 构造并校验一个文本内容块（保持 T01 签名兼容）。
func NewContentBlock(typ ContentType, text string) (ContentBlock, error) {
	content := ContentBlock{
		Type: typ,
		Text: text,
	}
	if err := content.Validate(); err != nil {
		return ContentBlock{}, err
	}
	return content, nil
}

// NewToolCallBlock 构造并校验一个携带完整 JSON 对象参数的工具调用内容块，深拷贝参数字节隔离外部修改。
func NewToolCallBlock(id, name string, arguments json.RawMessage) (ContentBlock, error) {
	var clonedArgs json.RawMessage
	if trimmed := bytes.TrimSpace(arguments); len(trimmed) > 0 {
		clonedArgs = bytes.Clone(trimmed)
	}
	block := ContentBlock{
		Type: ContentToolCall,
		ToolCall: &ToolCall{
			ID:        id,
			Name:      name,
			Arguments: clonedArgs,
		},
	}
	if err := block.Validate(); err != nil {
		return ContentBlock{}, err
	}
	return block, nil
}

func validateToolCallID(id string) error {
	if id == "" {
		return errors.New("tool_call_id is required")
	}
	if strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) != -1 {
		return fmt.Errorf("tool_call_id %q must not contain whitespace or control characters", id)
	}
	return nil
}

// validateToolCallArgumentsJSON 校验参数字节是否为完整合法的 JSON 对象 {...}，不改写原始字节且不经 float64 转换。
func validateToolCallArgumentsJSON(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("tool call arguments are required")
	}
	if trimmed[0] != '{' {
		return errors.New("tool call arguments must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return fmt.Errorf("tool call arguments must be a valid JSON object: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("tool call arguments must not contain trailing JSON data")
	}
	return nil
}

func cloneContentBlock(b ContentBlock) ContentBlock {
	out := b
	if b.ToolCall != nil {
		tcCopy := *b.ToolCall
		tcCopy.Arguments = bytes.Clone(b.ToolCall.Arguments)
		out.ToolCall = &tcCopy
	}
	return out
}

func cloneContentBlocks(blocks []ContentBlock) []ContentBlock {
	if blocks == nil {
		return nil
	}
	out := make([]ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = cloneContentBlock(b)
	}
	return out
}
