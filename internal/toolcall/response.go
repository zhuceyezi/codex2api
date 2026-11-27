package toolcall

import "github.com/tidwall/gjson"

// IsResponseItem identifies structured tool requests in a Responses output.
func IsResponseItem(kind string) bool {
	switch kind {
	case "function_call", "custom_tool_call", "tool_search_call", "web_search_call",
		"file_search_call", "code_interpreter_call", "image_generation_call", "computer_call",
		"mcp_call", "mcp_approval_request", "local_shell_call", "shell_call", "apply_patch_call":
		return true
	default:
		return false
	}
}

// InResponse checks either a complete reply or a streaming event.
func InResponse(root gjson.Result) bool {
	switch root.Get("type").String() {
	case "response.output_item.added", "response.output_item.done":
		return IsResponseItem(root.Get("item.type").String())
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		return true
	case "content_block_start":
		return isMessagesTool(root.Get("content_block.type").String())
	}
	for _, path := range []string{"output", "response.output"} {
		for _, item := range root.Get(path).Array() {
			if IsResponseItem(item.Get("type").String()) {
				return true
			}
		}
	}
	for _, choice := range root.Get("choices").Array() {
		for _, path := range []string{"message", "delta"} {
			message := choice.Get(path)
			if len(message.Get("tool_calls").Array()) > 0 || message.Get("function_call").IsObject() {
				return true
			}
		}
	}
	for _, item := range root.Get("content").Array() {
		if isMessagesTool(item.Get("type").String()) {
			return true
		}
	}
	for _, path := range []string{"candidates", "response.candidates"} {
		for _, candidate := range root.Get(path).Array() {
			for _, part := range candidate.Get("content.parts").Array() {
				if part.Get("functionCall").IsObject() {
					return true
				}
			}
		}
	}
	return false
}

func isMessagesTool(kind string) bool {
	return kind == "tool_use" || kind == "server_tool_use"
}
