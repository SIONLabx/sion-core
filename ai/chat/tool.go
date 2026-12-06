// 工具名称、描述与参数 Schema。

package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Tool 向模型声明一个可调用工具的名称、用途说明与参数 JSON Schema。
// 本结构仅描述发往模型的协议层声明，不包含本地工具执行函数。
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict,omitempty"`
}

// NewTool 构造并校验一个工具声明，克隆 Parameters 原始字节以隔离外部切片后续修改。
func NewTool(name, description string, parameters json.RawMessage) (Tool, error) {
	var cloned json.RawMessage
	if trimmed := bytes.TrimSpace(parameters); len(trimmed) > 0 {
		cloned = bytes.Clone(trimmed)
	}
	tool := Tool{
		Name:        name,
		Description: description,
		Parameters:  cloned,
	}
	if err := tool.Validate(); err != nil {
		return Tool{}, err
	}
	return tool, nil
}

// Validate 校验工具名称合法性与参数 JSON Schema 的基础结构。
func (t *Tool) Validate() error {
	if t == nil {
		return errors.New("tool is nil")
	}
	if err := validateToolName(t.Name); err != nil {
		return err
	}
	if err := validateToolParametersSchema(t.Parameters); err != nil {
		return fmt.Errorf("tool %q parameters: %w", t.Name, err)
	}
	return nil
}

// validateToolName 要求工具名非空且不包含任何空白字符或控制字符。
func validateToolName(name string) error {
	if name == "" {
		return errors.New("tool name is required")
	}
	if strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) != -1 {
		return fmt.Errorf("tool name %q must not contain whitespace or control characters", name)
	}
	return nil
}

func isValidJSONSchemaPrimitiveType(typ string) bool {
	switch typ {
	case "object", "array", "string", "number", "integer", "boolean", "null":
		return true
	default:
		return false
	}
}

func validatePropertyTypeField(rawType json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawType)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return errors.New("property type must not be null or empty")
	}

	switch trimmed[0] {
	case '"':
		var typ string
		if err := json.Unmarshal(trimmed, &typ); err != nil {
			return fmt.Errorf("invalid property type string: %w", err)
		}
		if !isValidJSONSchemaPrimitiveType(typ) {
			return fmt.Errorf("unsupported JSON Schema type %q", typ)
		}
		return nil
	case '[':
		var types []string
		if err := json.Unmarshal(trimmed, &types); err != nil {
			return errors.New("property type array must contain strings")
		}
		if len(types) == 0 {
			return errors.New("property type array must not be empty")
		}
		seen := make(map[string]struct{}, len(types))
		for _, typ := range types {
			if !isValidJSONSchemaPrimitiveType(typ) {
				return fmt.Errorf("unsupported JSON Schema type %q", typ)
			}
			if _, dup := seen[typ]; dup {
				return fmt.Errorf("duplicate type %q in property type array", typ)
			}
			seen[typ] = struct{}{}
		}
		return nil
	default:
		return errors.New("property type must be a string or non-empty array of strings")
	}
}

func validateNonEmptyEnumArray(rawEnum json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawEnum)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return errors.New("enum must be a JSON array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return fmt.Errorf("invalid enum array: %w", err)
	}
	if len(items) == 0 {
		return errors.New("enum must contain at least one value")
	}
	return nil
}

// validateToolParametersSchema 执行语法与顶层基础 JSON Schema 结构检查，不修改原始字节。
func validateToolParametersSchema(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("schema is required")
	}
	if trimmed[0] != '{' {
		return errors.New("schema must be a JSON object")
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil || root == nil {
		return errors.New("schema must be a valid JSON object")
	}

	rawType, hasType := root["type"]
	if !hasType {
		return errors.New(`root schema must declare "type": "object"`)
	}
	var rootType string
	if err := json.Unmarshal(bytes.TrimSpace(rawType), &rootType); err != nil || rootType != "object" {
		return errors.New(`root schema "type" must be "object"`)
	}

	var (
		hasPropertiesMap   bool
		propertiesMap      map[string]json.RawMessage
		requiredList       []string
		disallowAdditional bool
	)

	if rawProps, ok := root["properties"]; ok {
		trimmedProps := bytes.TrimSpace(rawProps)
		if len(trimmedProps) == 0 || trimmedProps[0] != '{' {
			return errors.New(`"properties" must be a JSON object`)
		}
		if err := json.Unmarshal(trimmedProps, &propertiesMap); err != nil || propertiesMap == nil {
			return errors.New(`"properties" must be a valid JSON object`)
		}
		hasPropertiesMap = true

		for propName, propRaw := range propertiesMap {
			if propName == "" {
				return errors.New("property name in \"properties\" must not be empty")
			}
			propTrimmed := bytes.TrimSpace(propRaw)
			if len(propTrimmed) == 0 {
				return fmt.Errorf("property %q schema is empty", propName)
			}
			if string(propTrimmed) == "true" || string(propTrimmed) == "false" {
				continue
			}
			if propTrimmed[0] != '{' {
				return fmt.Errorf("property %q schema must be a JSON object or boolean", propName)
			}
			var propObj map[string]json.RawMessage
			if err := json.Unmarshal(propTrimmed, &propObj); err != nil || propObj == nil {
				return fmt.Errorf("property %q schema must be a valid JSON object", propName)
			}
			if propTypeRaw, hasPropType := propObj["type"]; hasPropType {
				if err := validatePropertyTypeField(propTypeRaw); err != nil {
					return fmt.Errorf("property %q: %w", propName, err)
				}
			}
			if propEnumRaw, hasPropEnum := propObj["enum"]; hasPropEnum {
				if err := validateNonEmptyEnumArray(propEnumRaw); err != nil {
					return fmt.Errorf("property %q: %w", propName, err)
				}
			}
		}
	}

	if rawReq, ok := root["required"]; ok {
		trimmedReq := bytes.TrimSpace(rawReq)
		if len(trimmedReq) == 0 || trimmedReq[0] != '[' {
			return errors.New(`"required" must be an array of property names`)
		}
		if err := json.Unmarshal(trimmedReq, &requiredList); err != nil {
			return errors.New(`"required" must contain only string property names`)
		}
		seenReq := make(map[string]struct{}, len(requiredList))
		for _, reqKey := range requiredList {
			if reqKey == "" {
				return errors.New(`"required" must not contain empty property name`)
			}
			if _, dup := seenReq[reqKey]; dup {
				return fmt.Errorf(`duplicate property %q in "required"`, reqKey)
			}
			seenReq[reqKey] = struct{}{}
		}
	}

	if rawAP, ok := root["additionalProperties"]; ok {
		trimmedAP := bytes.TrimSpace(rawAP)
		switch {
		case string(trimmedAP) == "true":
		case string(trimmedAP) == "false":
			disallowAdditional = true
		case len(trimmedAP) > 0 && trimmedAP[0] == '{':
			var apObj map[string]json.RawMessage
			if err := json.Unmarshal(trimmedAP, &apObj); err != nil || apObj == nil {
				return errors.New(`"additionalProperties" object must be a valid JSON object`)
			}
		default:
			return errors.New(`"additionalProperties" must be a boolean or JSON object`)
		}
	}

	if disallowAdditional && len(requiredList) > 0 {
		for _, reqKey := range requiredList {
			if !hasPropertiesMap {
				return fmt.Errorf(`required property %q is not defined in "properties" while additionalProperties is false`, reqKey)
			}
			if _, exists := propertiesMap[reqKey]; !exists {
				return fmt.Errorf(`required property %q is not defined in "properties" while additionalProperties is false`, reqKey)
			}
		}
	}

	if rawEnum, ok := root["enum"]; ok {
		if err := validateNonEmptyEnumArray(rawEnum); err != nil {
			return err
		}
	}

	return nil
}
