package nativeevidence

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type nativeCall struct {
	Tool      string
	Arguments json.RawMessage
	Data      json.RawMessage
}

type jsonObject map[string]json.RawMessage

func jsonString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func readTurn(path string, visitItem func(json.RawMessage)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	completed, failed := false, false
	for number := 1; ; number++ {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		line = bytes.TrimSpace(line)
		if len(line) != 0 {
			var event jsonObject
			if line[0] != '{' || json.Unmarshal(line, &event) != nil {
				return fmt.Errorf("invalid JSONL event in %s at line %d", filepath.Base(path), number)
			}
			switch jsonString(event["type"]) {
			case "turn.started":
				completed = false
			case "turn.completed":
				completed = true
			case "turn.failed":
				failed = true
			case "item.completed":
				if item := event["item"]; visitItem != nil && len(item) != 0 {
					visitItem(item)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if !completed || failed {
		return fmt.Errorf("native turn did not complete: %s", filepath.Base(path))
	}
	return nil
}

func nativeCalls(path string) ([]nativeCall, error) {
	var items []json.RawMessage
	if err := readTurn(path, func(item json.RawMessage) { items = append(items, item) }); err != nil {
		return nil, err
	}
	var calls []nativeCall
	for _, raw := range items {
		var item jsonObject
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("invalid completed native item: %w", err)
		}
		if jsonString(item["type"]) != "mcp_tool_call" {
			continue
		}
		if jsonString(item["status"]) != "completed" || presentJSON(item["error"]) {
			return nil, fmt.Errorf("native MCP call failed")
		}
		data, err := successfulData(item["result"])
		if err != nil {
			return nil, err
		}
		tool := jsonString(item["tool"])
		if jsonString(item["server"]) != "ato" || !strings.HasPrefix(tool, "ato_") {
			return nil, fmt.Errorf("Unexpected native MCP tool identity")
		}
		calls = append(calls, nativeCall{Tool: tool, Arguments: item["arguments"], Data: data})
	}
	return calls, nil
}

func successfulData(rawResult json.RawMessage) (json.RawMessage, error) {
	var result jsonObject
	if json.Unmarshal(rawResult, &result) != nil || isTrue(result["isError"]) || isTrue(result["is_error"]) {
		return nil, fmt.Errorf("native MCP business call failed")
	}
	raw := result["structured_content"]
	if !presentJSON(raw) {
		raw = result["structuredContent"]
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		var contents []jsonObject
		if content := result["content"]; len(content) != 0 && json.Unmarshal(content, &contents) != nil {
			return nil, fmt.Errorf("native MCP business call failed")
		}
		for _, content := range contents {
			if text := jsonString(content["text"]); jsonString(content["type"]) == "text" && strings.HasPrefix(text, "{") {
				raw = json.RawMessage(text)
				break
			}
		}
	}
	var envelope jsonObject
	if json.Unmarshal(raw, &envelope) != nil || !isTrue(envelope["ok"]) {
		return nil, fmt.Errorf("native MCP business call failed")
	}
	return envelope["data"], nil
}

func isTrue(raw json.RawMessage) bool {
	return bytes.Equal(raw, []byte("true"))
}

// Null and empty error envelopes are used for a completed native call.
func presentJSON(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "", "null", "false", "\"\"", "0":
		return false
	}
	if (raw[0] == '{' || raw[0] == '[') && len(raw) >= 2 && len(bytes.TrimSpace(raw[1:len(raw)-1])) == 0 {
		return false
	}
	return true
}
