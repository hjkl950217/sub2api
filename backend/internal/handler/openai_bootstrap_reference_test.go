package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Frozen implementation of upstream's pre-single-pass rewrite, kept only as a
// differential oracle and allocation benchmark baseline. It mirrors the current
// upstream rules (including allowHistoricalContext) rather than any single
// historical commit, so the single-pass scanner is checked against the behavior
// it replaces.
func referenceCodexCallOutputBootstrap(body []byte, isCandidate func(map[string]any) bool, allowHistoricalContext bool) ([]byte, bool) {
	if !referenceHasUniqueJSONMembers(body) {
		return body, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var request map[string]any
	if err := decoder.Decode(&request); err != nil {
		return body, false
	}
	if previousResponseID, exists := request["previous_response_id"]; exists {
		value, ok := previousResponseID.(string)
		if !ok || (!allowHistoricalContext && strings.TrimSpace(value) != "") {
			return body, false
		}
	}
	input, ok := request["input"].([]any)
	if !ok {
		return body, false
	}

	// Responses built-ins follow the *_call / *_call_output naming convention,
	// so classify by the wire type shape instead of maintaining an incomplete
	// allowlist. Delegation and automation may coexist with historical anchors
	// only when their IDs make them unambiguous.
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ := stringField(item, "type")
		if isCandidate(item) {
			callIDValue, exists := item["call_id"]
			callID, isString := callIDValue.(string)
			if exists && (!isString || strings.TrimSpace(callID) != "") {
				return body, false
			}
			continue
		}
		if allowHistoricalContext && referenceCodexCoexistingStandaloneOutput(item) {
			continue
		}
		if typ == "item_reference" {
			if allowHistoricalContext && strings.TrimSpace(stringField(item, "id")) != "" {
				continue
			}
			return body, false
		}
		if referenceIsResponsesServerSideCallType(typ) {
			if allowHistoricalContext {
				continue
			}
			return body, false
		}
		if typ == "tool_search_call" {
			if allowHistoricalContext && (strings.TrimSpace(stringField(item, "call_id")) != "" || strings.TrimSpace(stringField(item, "id")) != "") {
				continue
			}
			return body, false
		}
		if strings.HasSuffix(typ, "_call") || isResponsesCallOutputType(typ) {
			if allowHistoricalContext && strings.TrimSpace(stringField(item, "call_id")) != "" {
				continue
			}
			return body, false
		}
	}

	changed := false
	for i, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || !isCandidate(item) {
			continue
		}
		output, ok := item["output"].(string)
		if !ok {
			continue
		}
		input[i] = map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{map[string]any{
				"type": "input_text",
				"text": output,
			}},
		}
		changed = true
	}
	if !changed {
		return body, false
	}
	normalized, err := json.Marshal(request)
	if err != nil {
		return body, false
	}
	return normalized, true
}

func referenceCodexCoexistingStandaloneOutput(item map[string]any) bool {
	if !referenceHasMissingOrBlankCallID(item) {
		return false
	}
	if isCodexAutomationCandidate(item) || isCodexDelegationCandidate(item) {
		return true
	}
	if stringField(item, "type") != "function_call_output" ||
		stringField(item, "namespace") != "agent" ||
		strings.TrimSpace(stringField(item, "name")) == "" {
		return false
	}
	_, ok := item["output"].(string)
	return ok
}

func referenceHasMissingOrBlankCallID(item map[string]any) bool {
	callIDValue, exists := item["call_id"]
	if !exists {
		return true
	}
	callID, isString := callIDValue.(string)
	return isString && strings.TrimSpace(callID) == ""
}

func referenceIsResponsesServerSideCallType(typ string) bool {
	switch typ {
	case "web_search_call", "x_search_call", "file_search_call", "code_interpreter_call", "image_generation_call", "mcp_call":
		return true
	default:
		return false
	}
}

func referenceHasUniqueJSONMembers(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if !referenceConsumeUniqueJSONValue(decoder) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func referenceConsumeUniqueJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}

	switch delim {
	case '{':
		members := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return false
			}
			key, ok := keyToken.(string)
			if !ok {
				return false
			}
			if _, duplicate := members[key]; duplicate {
				return false
			}
			members[key] = struct{}{}
			if !referenceConsumeUniqueJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !referenceConsumeUniqueJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
