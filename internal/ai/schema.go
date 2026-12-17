package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	maxToolArguments = 16 << 10
	maxToolSchema    = 64 << 10
	maxJSONDepth     = 64
	maxJSONNodes     = 8192
)

// validateArguments applies JSON Schema validation before an MCP call. Remote
// references are intentionally disabled so an untrusted tool cannot make the
// client retrieve arbitrary schemas or reach internal services.
func validateArguments(raw, arguments []byte) error {
	if len(arguments) == 0 || len(arguments) > maxToolArguments {
		return errors.New("工具参数大小无效")
	}
	if len(raw) == 0 || len(raw) > maxToolSchema {
		return errors.New("工具参数结构缺失或过大")
	}

	var value any
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	if err := decoder.Decode(&value); err != nil {
		return errors.New("工具参数必须是有效 JSON 对象")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("工具参数包含多个 JSON 值")
	}
	if _, ok := value.(map[string]any); !ok {
		return errors.New("工具参数必须是 JSON 对象")
	}
	if err := checkJSONComplexity(value); err != nil {
		return err
	}

	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return errors.New("工具参数结构定义无效")
	}
	resolved, err := schema.Resolve(nil) // nil Loader rejects all external $ref values
	if err != nil {
		return fmt.Errorf("工具参数结构无法解析（仅支持有效的 Draft 7 / 2020-12 JSON Schema 和本地引用）: %w", err)
	}
	if err := resolved.Validate(value); err != nil {
		return fmt.Errorf("工具参数不符合 inputSchema: %w", err)
	}
	return nil
}

func checkJSONComplexity(value any) error {
	nodes := 0
	var visit func(any, int) error
	visit = func(value any, depth int) error {
		nodes++
		if nodes > maxJSONNodes || depth > maxJSONDepth {
			return errors.New("工具参数结构过大或嵌套过深")
		}
		switch v := value.(type) {
		case map[string]any:
			for _, child := range v {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visit(value, 0)
}
