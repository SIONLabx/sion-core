// 参数校验、执行调度与结果收集。

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/SIONLabx/sion-core/ai/aierr"
	"github.com/SIONLabx/sion-core/ai/chat"
	"github.com/SIONLabx/sion-core/ai/usage"
	"github.com/google/jsonschema-go/jsonschema"
)

// ToolCallOutcome 记录单次工具调用经查找、参数校验与（若通过）Handler 执行后的产物。
type ToolCallOutcome struct {
	ToolCallID       string
	ToolName         string
	Result           ToolResult
	Message          chat.Message
	Executed         bool
	UsageDiagnostics []chat.Diagnostic
}

// Executor 持有冻结后的有序工具声明、预编译 Schema 与 Handler。
// 构造完成后不可修改，可并发复用，也可脱离 Agent 单独测试。
type Executor struct {
	tools  []compiledTool
	byName map[string]*compiledTool
}

type compiledTool struct {
	declaration chat.Tool
	handler     ToolHandler
	resolved    *jsonschema.Resolved
}

// NewExecutor 校验工具列表、编译 JSON Schema，并返回不可变执行器。
// 空列表是合法配置。空名称、重复名称、缺少 Handler、无法强制执行的 Schema 在这里拒绝。
func NewExecutor(tools []Tool) (*Executor, error) {
	const op = "agent.NewExecutor"

	var issues []aierr.FieldIssue
	seen := make(map[string]int, len(tools))
	compiled := make([]compiledTool, 0, len(tools))
	for i, tool := range tools {
		declErr := tool.Declaration.Validate()
		nameOK := declErr == nil
		if declErr != nil {
			issues = append(issues, declarationFieldIssue(i, declErr))
		} else if first, dup := seen[tool.Declaration.Name]; dup {
			nameOK = false
			issues = append(issues, aierr.FieldIssue{
				Field:  fmt.Sprintf("tools[%d].declaration.name", i),
				Code:   aierr.CodeConflict,
				Reason: fmt.Sprintf("duplicate tool name %q (already declared at tools[%d])", tool.Declaration.Name, first),
			})
		} else {
			seen[tool.Declaration.Name] = i
		}

		if tool.Handler == nil {
			issues = append(issues, aierr.FieldIssue{
				Field:  fmt.Sprintf("tools[%d].handler", i),
				Code:   aierr.CodeRequired,
				Reason: "tool handler must not be nil",
			})
		}

		if declErr != nil {
			continue
		}
		resolved, err := compileToolSchema(tool.Declaration.Parameters)
		if err != nil {
			issues = append(issues, aierr.FieldIssue{
				Field:  fmt.Sprintf("tools[%d].declaration.parameters", i),
				Code:   aierr.CodeInvalidValue,
				Reason: err.Error(),
			})
			continue
		}
		if !nameOK || tool.Handler == nil {
			continue
		}
		compiled = append(compiled, compiledTool{
			declaration: cloneDeclaration(tool.Declaration),
			handler:     tool.Handler,
			resolved:    resolved,
		})
	}
	if len(issues) > 0 {
		return nil, &aierr.Error{
			Kind:    aierr.KindValidation,
			Op:      op,
			Message: "invalid tool registration",
			Err:     &aierr.ValidationError{Issues: issues},
		}
	}

	exec := &Executor{
		tools:  compiled,
		byName: make(map[string]*compiledTool, len(compiled)),
	}
	for i := range exec.tools {
		exec.byName[exec.tools[i].declaration.Name] = &exec.tools[i]
	}
	return exec, nil
}

// Len 返回已注册工具数量。
func (e *Executor) Len() int {
	if e == nil {
		return 0
	}
	return len(e.tools)
}

// Declarations 返回按注册顺序排列的模型可见工具声明副本。
func (e *Executor) Declarations() []chat.Tool {
	if e == nil || len(e.tools) == 0 {
		return nil
	}
	out := make([]chat.Tool, len(e.tools))
	for i := range e.tools {
		out[i] = cloneDeclaration(e.tools[i].declaration)
	}
	return out
}

// Has 报告执行器是否注册了指定名称的工具。
func (e *Executor) Has(name string) bool {
	if e == nil {
		return false
	}
	_, ok := e.byName[name]
	return ok
}

// ValidateCall 检查工具是否存在、参数是否完整，并按注册时的 Schema 校验实参。
// 本方法不调用 Handler。
func (e *Executor) ValidateCall(call chat.ToolCall) error {
	if e == nil {
		return errors.New("executor is nil")
	}
	tool, ok := e.byName[call.Name]
	if !ok {
		return fmt.Errorf("unknown tool %q", call.Name)
	}
	if !call.Complete {
		return errors.New(incompleteArgumentsMessage(call))
	}
	if err := call.Validate(); err != nil {
		return fmt.Errorf("invalid arguments for tool %q: %w", call.Name, err)
	}
	instance, err := decodeToolArguments(call.Arguments)
	if err != nil {
		return fmt.Errorf("invalid arguments for tool %q: %w", call.Name, err)
	}
	if err := tool.resolved.Validate(instance); err != nil {
		return fmt.Errorf("invalid arguments for tool %q: %w", call.Name, err)
	}
	return nil
}

// CountExecutableCalls 统计一批工具调用中通过查找与 Schema 校验、将实际调用本地 Handler 的数量。
// 未知工具、不完整参数和 Schema 校验失败不会触发 Handler，因此不计入返回值。
func (e *Executor) CountExecutableCalls(calls []chat.ToolCall) int {
	if e == nil || len(calls) == 0 {
		return 0
	}
	count := 0
	for i := range calls {
		if e.ValidateCall(calls[i]) == nil {
			count++
		}
	}
	return count
}

// Execute 查找工具并在参数通过校验后调用 Handler 恰好一次。
// 未知工具、不完整参数和 Schema 失败返回 Executed=false 的错误结果，且 err 为 nil。
// context 取消、超时，以及 Handler 返回的取消或超时，直接作为 error 返回，不伪装成工具业务失败。
func (e *Executor) Execute(ctx context.Context, call chat.ToolCall) (ToolCallOutcome, error) {
	return e.executeWithHooks(ctx, call, nil)
}

func (e *Executor) executeWithHooks(
	ctx context.Context,
	call chat.ToolCall,
	onBeforeHandler func(validatedArgs json.RawMessage),
) (ToolCallOutcome, error) {
	const op = "agent.Executor.Execute"

	if ctx == nil {
		return ToolCallOutcome{}, &aierr.Error{
			Kind:    aierr.KindValidation,
			Op:      op,
			Message: "context must not be nil",
		}
	}
	if err := ctx.Err(); err != nil {
		return ToolCallOutcome{}, err
	}
	if e == nil {
		return ToolCallOutcome{}, &aierr.Error{
			Kind:    aierr.KindValidation,
			Op:      op,
			Message: "executor is not initialized",
		}
	}

	tool, ok := e.byName[call.Name]
	if !ok {
		return failureOutcome(call, fmt.Sprintf("unknown tool %q", call.Name))
	}
	if err := e.ValidateCall(call); err != nil {
		return failureOutcome(call, err.Error())
	}

	argsCopy := bytes.Clone(call.Arguments)
	if onBeforeHandler != nil {
		onBeforeHandler(bytes.Clone(argsCopy))
	}
	res, runErr := tool.handler(ctx, call.ID, argsCopy)
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || ctx.Err() != nil {
			var cleanUsage *usage.Usage
			var usageDiags []chat.Diagnostic
			if res.Usage != nil {
				cleanUsage, usageDiags = sanitizeUsage(res.Usage)
			}
			executedOutcome := ToolCallOutcome{
				ToolCallID:       call.ID,
				ToolName:         call.Name,
				Result:           ToolResult{Usage: cleanUsage},
				Executed:         true,
				UsageDiagnostics: usageDiags,
			}
			if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
				return executedOutcome, runErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return executedOutcome, fmt.Errorf("%w: %w", runErr, ctxErr)
			}
			return executedOutcome, runErr
		}
		out := ErrorToolResult(runErr.Error())
		out.Details = res.Details
		out.Usage = res.Usage
		res = out
	}
	if len(res.Content) == 0 {
		res.Content = []chat.ContentBlock{{Type: chat.ContentText}}
	}
	res.Content = cloneContentBlocks(res.Content)
	var usageDiags []chat.Diagnostic
	if res.Usage != nil {
		res.Usage, usageDiags = sanitizeUsage(res.Usage)
	}
	msg, err := res.ToChatMessage(call.ID)
	if err != nil {
		return ToolCallOutcome{
				ToolCallID:       call.ID,
				ToolName:         call.Name,
				Executed:         true,
				UsageDiagnostics: usageDiags,
			}, &aierr.Error{
				Kind:    aierr.KindValidation,
				Op:      op,
				Message: fmt.Sprintf("tool %q returned invalid result content", call.Name),
				Err:     err,
			}
	}
	return ToolCallOutcome{
		ToolCallID:       call.ID,
		ToolName:         call.Name,
		Result:           res,
		Message:          msg,
		Executed:         true,
		UsageDiagnostics: usageDiags,
	}, nil
}

func failureOutcome(call chat.ToolCall, text string) (ToolCallOutcome, error) {
	res := ErrorToolResult(text)
	msg, err := res.ToChatMessage(call.ID)
	if err != nil {
		return ToolCallOutcome{}, err
	}
	return ToolCallOutcome{
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Result:     res,
		Message:    msg,
		Executed:   false,
	}, nil
}

func incompleteArgumentsMessage(call chat.ToolCall) string {
	reason := strings.TrimSpace(call.ArgumentsError)
	if reason == "" {
		if err := call.Validate(); err != nil {
			reason = err.Error()
		} else {
			reason = "tool call is incomplete"
		}
	}
	return fmt.Sprintf("incomplete arguments for tool %q: %s", call.Name, reason)
}

func declarationFieldIssue(index int, err error) aierr.FieldIssue {
	msg := err.Error()
	field := fmt.Sprintf("tools[%d].declaration", index)
	code := aierr.CodeInvalidValue
	switch {
	case strings.HasPrefix(msg, "tool name"):
		field = fmt.Sprintf("tools[%d].declaration.name", index)
		if strings.Contains(msg, "required") {
			code = aierr.CodeRequired
		}
	case strings.Contains(msg, "parameters"):
		field = fmt.Sprintf("tools[%d].declaration.parameters", index)
	}
	return aierr.FieldIssue{Field: field, Code: code, Reason: msg}
}

func compileToolSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	var root jsonschema.Schema
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("invalid JSON Schema: %w", err)
	}
	if err := checkUnsupportedSchemaKeywords(&root, ""); err != nil {
		return nil, err
	}
	resolved, err := root.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		return nil, err
	}
	return resolved, nil
}

func isSupportedSchemaDialect(schema string) bool {
	switch schema {
	case "",
		"http://json-schema.org/draft-07/schema#",
		"https://json-schema.org/draft-07/schema#",
		"https://json-schema.org/draft/2020-12/schema":
		return true
	default:
		return false
	}
}

func displaySchemaPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

func schemaPath(parent, token string) string {
	token = strings.ReplaceAll(token, "~", "~0")
	token = strings.ReplaceAll(token, "/", "~1")
	if parent == "" {
		return "/" + token
	}
	return parent + "/" + token
}

func checkUnsupportedSchemaKeywords(s *jsonschema.Schema, path string) error {
	if s == nil {
		return fmt.Errorf("JSON Schema at %s is nil", displaySchemaPath(path))
	}
	loc := displaySchemaPath(path)
	if s.Schema != "" && !isSupportedSchemaDialect(s.Schema) {
		return fmt.Errorf("unsupported JSON Schema dialect %q at %s", s.Schema, loc)
	}
	if len(s.Extra) > 0 {
		keys := slices.Sorted(maps.Keys(s.Extra))
		names := make([]string, len(keys))
		for i, key := range keys {
			names[i] = strconv.Quote(key)
		}
		return fmt.Errorf("unsupported or unknown JSON Schema keyword %s at %s", strings.Join(names, ", "), loc)
	}
	switch {
	case s.Format != "":
		return fmt.Errorf("JSON Schema keyword \"format\" is recorded but not enforced at %s", loc)
	case s.ContentEncoding != "":
		return fmt.Errorf("JSON Schema keyword \"contentEncoding\" is recorded but not enforced at %s", loc)
	case s.ContentMediaType != "":
		return fmt.Errorf("JSON Schema keyword \"contentMediaType\" is recorded but not enforced at %s", loc)
	case s.ContentSchema != nil:
		return fmt.Errorf("JSON Schema keyword \"contentSchema\" is recorded but not enforced at %s", loc)
	}

	if err := checkSchemaMap(s.Defs, path, "$defs"); err != nil {
		return err
	}
	if err := checkSchemaMap(s.Definitions, path, "definitions"); err != nil {
		return err
	}
	if err := checkSchemaMap(s.DependencySchemas, path, "dependencies"); err != nil {
		return err
	}
	if err := checkSchemaSlice(s.PrefixItems, path, "prefixItems"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.Items, path, "items"); err != nil {
		return err
	}
	if err := checkSchemaSlice(s.ItemsArray, path, "items"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.AdditionalItems, path, "additionalItems"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.Contains, path, "contains"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.UnevaluatedItems, path, "unevaluatedItems"); err != nil {
		return err
	}
	if err := checkSchemaMap(s.Properties, path, "properties"); err != nil {
		return err
	}
	if err := checkSchemaMap(s.PatternProperties, path, "patternProperties"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.AdditionalProperties, path, "additionalProperties"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.PropertyNames, path, "propertyNames"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.UnevaluatedProperties, path, "unevaluatedProperties"); err != nil {
		return err
	}
	if err := checkSchemaSlice(s.AllOf, path, "allOf"); err != nil {
		return err
	}
	if err := checkSchemaSlice(s.AnyOf, path, "anyOf"); err != nil {
		return err
	}
	if err := checkSchemaSlice(s.OneOf, path, "oneOf"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.Not, path, "not"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.If, path, "if"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.Then, path, "then"); err != nil {
		return err
	}
	if err := checkSchemaChild(s.Else, path, "else"); err != nil {
		return err
	}
	if err := checkSchemaMap(s.DependentSchemas, path, "dependentSchemas"); err != nil {
		return err
	}
	return nil
}

func checkSchemaChild(child *jsonschema.Schema, parent, keyword string) error {
	if child == nil {
		return nil
	}
	return checkUnsupportedSchemaKeywords(child, schemaPath(parent, keyword))
}

func checkSchemaSlice(list []*jsonschema.Schema, parent, keyword string) error {
	for i, child := range list {
		if err := checkUnsupportedSchemaKeywords(child, schemaPath(schemaPath(parent, keyword), strconv.Itoa(i))); err != nil {
			return err
		}
	}
	return nil
}

func checkSchemaMap(schemas map[string]*jsonschema.Schema, parent, keyword string) error {
	if len(schemas) == 0 {
		return nil
	}
	base := schemaPath(parent, keyword)
	for _, key := range slices.Sorted(maps.Keys(schemas)) {
		if err := checkUnsupportedSchemaKeywords(schemas[key], schemaPath(base, key)); err != nil {
			return err
		}
	}
	return nil
}

// decodeToolArguments 用 UseNumber 解码参数，再把 json.Number 收成库能够按 JSON 类型识别的精确数值。
// google/jsonschema-go v0.4.3 的数值边界比较认识 json.Number，但类型检查把 json.Number 看成字符串。
// 能放进 int64 或 uint64 的整数保持精确值，从而区分字符串 "42" 与整数 42，并保留超过 2^53 的整数。
func decodeToolArguments(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	var instance map[string]any
	if err := dec.Decode(&instance); err != nil || instance == nil {
		if err == nil {
			err = errors.New("tool call arguments must be a JSON object")
		}
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("tool call arguments must not contain trailing JSON data")
	}
	normalizeJSONNumbers(instance)
	return instance, nil
}

func normalizeJSONNumbers(v any) any {
	switch val := v.(type) {
	case map[string]any:
		for key, child := range val {
			val[key] = normalizeJSONNumbers(child)
		}
		return val
	case []any:
		for i, child := range val {
			val[i] = normalizeJSONNumbers(child)
		}
		return val
	case json.Number:
		return jsonNumberValue(val)
	default:
		return v
	}
}

func jsonNumberValue(n json.Number) any {
	if i, err := n.Int64(); err == nil {
		return i
	}
	if u, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
		return u
	}
	if f, err := n.Float64(); err == nil {
		return f
	}
	return n
}
