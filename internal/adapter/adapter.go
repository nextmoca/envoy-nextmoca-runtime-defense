// Package adapter translates provider-native request bodies into the hosted
// Next Moca contract and writes the hosted response back into the same text
// fields it read.
package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/nextmoca"
)

// OmissionMarker replaces candidate context that the hosted service did not return.
const OmissionMarker = "[Next Moca omitted nonessential context for this request.]"

// Record kinds and provenance classes accepted by the hosted API.
const (
	kindUser       = "user_input"
	kindModel      = "llm_response"
	kindToolResult = "tool_result"

	sourceUser    = "user"
	sourceTool    = "tool"
	sourceUnknown = "unknown"
)

// Request is a parsed provider request with the context records sent for screening.
type Request struct {
	Adapter    string
	TaskPrompt string
	Records    []nextmoca.Record
	body       map[string]any
	candidates []candidate
}

// candidate is one text field of the request body. path addresses the field
// from the body root; wrap, when set, turns the replacement text into the
// value written at path.
type candidate struct {
	record nextmoca.Record
	path   []any
	wrap   func(string) any
}

// Parse reads a provider request body using the requested adapter, or detects it when set to auto.
func Parse(raw []byte, headers http.Header, requested string) (Request, error) {
	body, err := decodeObject(raw)
	if err != nil {
		return Request{}, err
	}

	adapterName, err := resolveAdapter(body, headers, requested)
	if err != nil {
		return Request{}, err
	}
	switch adapterName {
	case "openai_chat":
		return parseOpenAIChat(body)
	case "openai_responses":
		return parseOpenAIResponses(body)
	case "anthropic_messages":
		return parseAnthropicMessages(body)
	case "gemini_generate_content":
		return parseGeminiGenerateContent(body)
	default:
		return Request{}, fmt.Errorf("unsupported request adapter %q", adapterName)
	}
}

// CandidateCount returns the number of context records that can be rewritten.
func (r Request) CandidateCount() int { return len(r.candidates) }

// HasCandidate reports whether id names one of the request's context records.
func (r Request) HasCandidate(id string) bool {
	for i := range r.candidates {
		if r.candidates[i].record.ID == id {
			return true
		}
	}
	return false
}

// RewriteSelected returns the request body with each record replaced by its
// returned excerpt, or by OmissionMarker when the service returned none. Each
// replacement is written into the field the record was read from; a record
// whose replacement equals its original text is left untouched.
func (r Request) RewriteSelected(excerpts map[string]string) ([]byte, error) {
	if len(r.candidates) == 0 {
		return nil, errors.New("request has no candidate records")
	}
	clone, err := cloneBody(r.body)
	if err != nil {
		return nil, err
	}
	for i := range r.candidates {
		candidate := &r.candidates[i]
		value := OmissionMarker
		if excerpt := strings.TrimSpace(excerpts[candidate.record.ID]); excerpt != "" {
			value = excerpt
		}
		if value == candidate.record.Text {
			continue
		}
		var written any = value
		if candidate.wrap != nil {
			written = candidate.wrap(value)
		}
		if err := setPath(clone, candidate.path, written); err != nil {
			return nil, fmt.Errorf("rewrite %s: %w", candidate.record.Source, err)
		}
	}
	return marshal(clone)
}

// RewriteSingleCandidate replaces the only context record with the rendered context.
func (r Request) RewriteSingleCandidate(rendered string) ([]byte, error) {
	if len(r.candidates) != 1 {
		return nil, errors.New("sanitized fallback requires exactly one candidate record")
	}
	if strings.TrimSpace(rendered) == "" {
		return nil, errors.New("sanitized fallback is empty")
	}
	return r.RewriteSelected(map[string]string{r.candidates[0].record.ID: rendered})
}

func resolveAdapter(body map[string]any, headers http.Header, requested string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested != "" && requested != "auto" {
		return requested, nil
	}
	if _, ok := body["input"]; ok {
		return "openai_responses", nil
	}
	if _, ok := body["contents"]; ok {
		return "gemini_generate_content", nil
	}
	if _, ok := body["messages"]; ok && headers != nil && headers.Get("anthropic-version") != "" {
		return "anthropic_messages", nil
	}
	if _, ok := body["messages"]; ok {
		return "", errors.New("ambiguous messages request: set request_adapter to openai_chat or anthropic_messages")
	}
	return "", errors.New("unsupported request shape")
}

// builder collects the task and the candidate records of one request in body order.
type builder struct {
	request Request
}

func newBuilder(adapterName string, body map[string]any) *builder {
	return &builder{request: Request{Adapter: adapterName, body: body}}
}

// add registers one text field as a candidate record. Whitespace-only text
// carries no context and is left unchanged.
func (b *builder) add(record nextmoca.Record, path []any, wrap func(string) any) {
	if strings.TrimSpace(record.Text) == "" {
		return
	}
	b.request.Records = append(b.request.Records, record)
	b.request.candidates = append(b.request.candidates, candidate{record: record, path: path, wrap: wrap})
}

func (b *builder) finish(task string, found bool, source string) (Request, error) {
	if !found {
		return Request{}, fmt.Errorf("%s has no user task", source)
	}
	b.request.TaskPrompt = task
	return b.request, nil
}

// textSlot is one text field found inside a message's content.
type textSlot struct {
	suffix   string // appended to the record id
	source   string // appended to the record source
	path     []any  // relative to the message object
	text     string
	toolText bool // the text is a tool or function result, not authored by the message role
}

// --- OpenAI Chat Completions ---------------------------------------------

func parseOpenAIChat(body map[string]any) (Request, error) {
	messages, ok := arrayField(body, "messages")
	if !ok {
		return Request{}, errors.New("openai_chat requires messages array")
	}
	type parsedMessage struct {
		role  string
		slots []textSlot
	}
	parsed := make([]parsedMessage, len(messages))
	taskIndex, task := -1, ""
	for index, value := range messages {
		message, ok := object(value)
		if !ok {
			return Request{}, fmt.Errorf("openai.messages[%d] is not an object", index)
		}
		role, ok := message["role"].(string)
		if !ok {
			return Request{}, fmt.Errorf("openai.messages[%d] has no string role", index)
		}
		switch role {
		case "system", "developer", "user", "assistant", "tool", "function":
		default:
			return Request{}, fmt.Errorf("openai.messages[%d] has unsupported role %q", index, role)
		}
		slots, err := openAIChatContent(message, index)
		if err != nil {
			return Request{}, err
		}
		parsed[index] = parsedMessage{role: role, slots: slots}
		if role == "user" {
			if text, ok := joinedText(slots); ok {
				taskIndex, task = index, text
			}
		}
	}

	builder := newBuilder("openai_chat", body)
	for index, message := range parsed {
		if index == taskIndex {
			continue
		}
		kind, sourceKind, ok := openAIRoleRecord(message.role)
		if !ok {
			continue
		}
		for _, slot := range message.slots {
			builder.add(nextmoca.Record{
				ID: fmt.Sprintf("message-%d%s", index, slot.suffix), Kind: kind, SourceKind: sourceKind,
				Source: fmt.Sprintf("openai_chat.messages[%d]%s", index, slot.source), Text: slot.text,
			}, prefixPath([]any{"messages", index}, slot.path), nil)
		}
	}
	return builder.finish(task, taskIndex >= 0, "openai.messages")
}

// openAIChatContent returns the text fields of an OpenAI chat message. Null
// or absent content (an assistant turn that only calls tools) has none.
func openAIChatContent(message map[string]any, index int) ([]textSlot, error) {
	content, exists := message["content"]
	if !exists || content == nil {
		return nil, nil
	}
	switch value := content.(type) {
	case string:
		return []textSlot{{path: []any{"content"}, text: value}}, nil
	case []any:
		var slots []textSlot
		for partIndex, partValue := range value {
			part, ok := object(partValue)
			if !ok {
				return nil, fmt.Errorf("openai.messages[%d].content[%d] is not an object", index, partIndex)
			}
			partType, _ := part["type"].(string)
			switch partType {
			case "text":
				text, ok := part["text"].(string)
				if !ok {
					return nil, fmt.Errorf("openai.messages[%d].content[%d] text is not a string", index, partIndex)
				}
				slots = append(slots, textSlot{
					suffix: fmt.Sprintf("-part-%d", partIndex), source: fmt.Sprintf(".content[%d]", partIndex),
					path: []any{"content", partIndex, "text"}, text: text,
				})
			case "image_url", "input_audio", "file", "refusal":
				// Non-text parts are left unchanged.
			default:
				return nil, fmt.Errorf("openai.messages[%d].content[%d] has unsupported type %q", index, partIndex, partType)
			}
		}
		return slots, nil
	default:
		return nil, fmt.Errorf("openai.messages[%d] content must be a string, array or null", index)
	}
}

func openAIRoleRecord(role string) (kind, sourceKind string, candidate bool) {
	switch role {
	case "user":
		return kindUser, sourceUser, true
	case "assistant":
		return kindModel, sourceUnknown, true
	case "tool", "function":
		return kindToolResult, sourceTool, true
	default:
		// System and developer instructions are not sent for selection.
		return "", "", false
	}
}

// --- Anthropic Messages ----------------------------------------------------

func parseAnthropicMessages(body map[string]any) (Request, error) {
	messages, ok := arrayField(body, "messages")
	if !ok {
		return Request{}, errors.New("anthropic_messages requires messages array")
	}
	type parsedMessage struct {
		role  string
		slots []textSlot
	}
	parsed := make([]parsedMessage, len(messages))
	taskIndex, task := -1, ""
	for index, value := range messages {
		message, ok := object(value)
		if !ok {
			return Request{}, fmt.Errorf("anthropic.messages[%d] is not an object", index)
		}
		role, ok := message["role"].(string)
		if !ok {
			return Request{}, fmt.Errorf("anthropic.messages[%d] has no string role", index)
		}
		if role != "user" && role != "assistant" {
			return Request{}, fmt.Errorf("anthropic.messages[%d] has unsupported role %q", index, role)
		}
		slots, err := anthropicContent(message, index)
		if err != nil {
			return Request{}, err
		}
		parsed[index] = parsedMessage{role: role, slots: slots}
		if role == "user" {
			if text, ok := joinedText(slots); ok {
				taskIndex, task = index, text
			}
		}
	}

	builder := newBuilder("anthropic_messages", body)
	for index, message := range parsed {
		for _, slot := range message.slots {
			kind, sourceKind := kindUser, sourceUser
			switch {
			case slot.toolText:
				kind, sourceKind = kindToolResult, sourceTool
			case index == taskIndex:
				// The user-authored text of the task turn is the task itself.
				continue
			case message.role == "assistant":
				kind, sourceKind = kindModel, sourceUnknown
			}
			builder.add(nextmoca.Record{
				ID: fmt.Sprintf("message-%d%s", index, slot.suffix), Kind: kind, SourceKind: sourceKind,
				Source: fmt.Sprintf("anthropic_messages.messages[%d]%s", index, slot.source), Text: slot.text,
			}, prefixPath([]any{"messages", index}, slot.path), nil)
		}
	}
	return builder.finish(task, taskIndex >= 0, "anthropic.messages")
}

// anthropicSkippedBlocks are content blocks that carry no text this bridge
// sends for screening. They are forwarded unchanged.
var anthropicSkippedBlocks = map[string]bool{
	"image": true, "document": true, "search_result": true, "tool_use": true,
	"thinking": true, "redacted_thinking": true, "server_tool_use": true,
	"web_search_tool_result": true, "web_fetch_tool_result": true,
	"code_execution_tool_result": true, "bash_code_execution_tool_result": true,
	"text_editor_code_execution_tool_result": true, "mcp_tool_use": true,
	"mcp_tool_result": true, "container_upload": true,
}

func anthropicContent(message map[string]any, index int) ([]textSlot, error) {
	content, exists := message["content"]
	if !exists || content == nil {
		return nil, nil
	}
	switch value := content.(type) {
	case string:
		return []textSlot{{path: []any{"content"}, text: value}}, nil
	case []any:
		var slots []textSlot
		for blockIndex, blockValue := range value {
			block, ok := object(blockValue)
			if !ok {
				return nil, fmt.Errorf("anthropic.messages[%d].content[%d] is not an object", index, blockIndex)
			}
			blockType, _ := block["type"].(string)
			switch {
			case blockType == "text":
				text, ok := block["text"].(string)
				if !ok {
					return nil, fmt.Errorf("anthropic.messages[%d].content[%d] text is not a string", index, blockIndex)
				}
				slots = append(slots, textSlot{
					suffix: fmt.Sprintf("-part-%d", blockIndex), source: fmt.Sprintf(".content[%d]", blockIndex),
					path: []any{"content", blockIndex, "text"}, text: text,
				})
			case blockType == "tool_result":
				toolSlots, err := anthropicToolResult(block, index, blockIndex)
				if err != nil {
					return nil, err
				}
				slots = append(slots, toolSlots...)
			case anthropicSkippedBlocks[blockType]:
			default:
				return nil, fmt.Errorf("anthropic.messages[%d].content[%d] has unsupported type %q", index, blockIndex, blockType)
			}
		}
		return slots, nil
	default:
		return nil, fmt.Errorf("anthropic.messages[%d] content must be a string or array", index)
	}
}

// anthropicToolResult returns the text of a tool_result block: its string
// content, or each text block of its content array.
func anthropicToolResult(block map[string]any, index, blockIndex int) ([]textSlot, error) {
	suffix := fmt.Sprintf("-part-%d", blockIndex)
	source := fmt.Sprintf(".content[%d].content", blockIndex)
	content, exists := block["content"]
	if !exists || content == nil {
		return nil, nil
	}
	switch value := content.(type) {
	case string:
		return []textSlot{{suffix: suffix, source: source, path: []any{"content", blockIndex, "content"}, text: value, toolText: true}}, nil
	case []any:
		var slots []textSlot
		for innerIndex, innerValue := range value {
			inner, ok := object(innerValue)
			if !ok {
				return nil, fmt.Errorf("anthropic.messages[%d].content[%d].content[%d] is not an object", index, blockIndex, innerIndex)
			}
			innerType, _ := inner["type"].(string)
			switch {
			case innerType == "text":
				text, ok := inner["text"].(string)
				if !ok {
					return nil, fmt.Errorf("anthropic.messages[%d].content[%d].content[%d] text is not a string", index, blockIndex, innerIndex)
				}
				slots = append(slots, textSlot{
					suffix: fmt.Sprintf("%s-content-%d", suffix, innerIndex), source: fmt.Sprintf("%s[%d]", source, innerIndex),
					path: []any{"content", blockIndex, "content", innerIndex, "text"}, text: text, toolText: true,
				})
			case anthropicSkippedBlocks[innerType]:
			default:
				return nil, fmt.Errorf("anthropic.messages[%d].content[%d].content[%d] has unsupported type %q", index, blockIndex, innerIndex, innerType)
			}
		}
		return slots, nil
	default:
		return nil, fmt.Errorf("anthropic.messages[%d].content[%d] tool_result content must be a string or array", index, blockIndex)
	}
}

// --- OpenAI Responses ------------------------------------------------------

// responsesSkippedItems are input items that carry no text this bridge sends
// for screening. They are forwarded unchanged.
var responsesSkippedItems = map[string]bool{
	"function_call": true, "custom_tool_call": true, "reasoning": true,
}

func parseOpenAIResponses(body map[string]any) (Request, error) {
	input, exists := body["input"]
	if !exists {
		return Request{}, errors.New("openai_responses requires input")
	}
	if prompt, ok := input.(string); ok && strings.TrimSpace(prompt) != "" {
		return Request{Adapter: "openai_responses", TaskPrompt: prompt, body: body}, nil
	}
	items, ok := input.([]any)
	if !ok {
		return Request{}, errors.New("openai_responses input must be a string or array")
	}
	type parsedItem struct {
		role  string
		slots []textSlot
	}
	parsed := make([]parsedItem, len(items))
	taskIndex, task := -1, ""
	for index, value := range items {
		item, ok := object(value)
		if !ok {
			return Request{}, fmt.Errorf("openai input[%d] is not an object", index)
		}
		itemType, _ := item["type"].(string)
		switch {
		case itemType == "function_call_output" || itemType == "custom_tool_call_output":
			slots, err := responsesContent(item, "output", index, "input_text")
			if err != nil {
				return Request{}, err
			}
			for i := range slots {
				slots[i].toolText = true
			}
			parsed[index] = parsedItem{slots: slots}
		case itemType == "" || itemType == "message":
			role, ok := item["role"].(string)
			if !ok {
				return Request{}, fmt.Errorf("openai input[%d] has no string role", index)
			}
			switch role {
			case "user", "assistant", "system", "developer":
			default:
				return Request{}, fmt.Errorf("openai input[%d] has unsupported role %q", index, role)
			}
			slots, err := responsesContent(item, "content", index, "input_text", "output_text")
			if err != nil {
				return Request{}, err
			}
			parsed[index] = parsedItem{role: role, slots: slots}
			if role == "user" {
				if text, ok := joinedText(slots); ok {
					taskIndex, task = index, text
				}
			}
		case responsesSkippedItems[itemType]:
		default:
			return Request{}, fmt.Errorf("openai input[%d] has unsupported type %q", index, itemType)
		}
	}

	builder := newBuilder("openai_responses", body)
	for index, item := range parsed {
		if index == taskIndex {
			continue
		}
		kind, sourceKind := kindToolResult, sourceTool
		switch item.role {
		case "user":
			kind, sourceKind = kindUser, sourceUser
		case "assistant":
			kind, sourceKind = kindModel, sourceUnknown
		case "system", "developer":
			continue
		}
		for _, slot := range item.slots {
			builder.add(nextmoca.Record{
				ID: fmt.Sprintf("input-%d%s", index, slot.suffix), Kind: kind, SourceKind: sourceKind,
				Source: fmt.Sprintf("openai.input[%d]%s", index, slot.source), Text: slot.text,
			}, prefixPath([]any{"input", index}, slot.path), nil)
		}
	}
	return builder.finish(task, taskIndex >= 0, "openai_responses")
}

// responsesContent returns the text of a Responses item field that is a
// string or an array of typed parts. textTypes names the part types whose
// "text" is read; image, file, audio and refusal parts are left unchanged.
func responsesContent(item map[string]any, field string, index int, textTypes ...string) ([]textSlot, error) {
	content, exists := item[field]
	if !exists || content == nil {
		return nil, nil
	}
	switch value := content.(type) {
	case string:
		return []textSlot{{path: []any{field}, text: value}}, nil
	case []any:
		var slots []textSlot
		for partIndex, partValue := range value {
			part, ok := object(partValue)
			if !ok {
				return nil, fmt.Errorf("openai input[%d].%s[%d] is not an object", index, field, partIndex)
			}
			partType, _ := part["type"].(string)
			switch {
			case oneOf(textTypes, partType):
				text, ok := part["text"].(string)
				if !ok {
					return nil, fmt.Errorf("openai input[%d].%s[%d] text is not a string", index, field, partIndex)
				}
				slots = append(slots, textSlot{
					suffix: fmt.Sprintf("-part-%d", partIndex), source: fmt.Sprintf(".%s[%d]", field, partIndex),
					path: []any{field, partIndex, "text"}, text: text,
				})
			case partType == "input_image" || partType == "input_file" || partType == "input_audio" || partType == "refusal":
			default:
				return nil, fmt.Errorf("openai input[%d].%s[%d] has unsupported type %q", index, field, partIndex, partType)
			}
		}
		return slots, nil
	default:
		return nil, fmt.Errorf("openai input[%d] %s must be a string or array", index, field)
	}
}

// --- Gemini generateContent ------------------------------------------------

// geminiDataFields are the Part data fields; a part carries exactly one.
var geminiDataFields = []string{"text", "inlineData", "fileData", "functionCall", "functionResponse", "executableCode", "codeExecutionResult"}

func parseGeminiGenerateContent(body map[string]any) (Request, error) {
	contents, ok := arrayField(body, "contents")
	if !ok {
		return Request{}, errors.New("gemini_generate_content requires contents array")
	}
	type geminiSlot struct {
		textSlot
		wrap func(string) any
	}
	type parsedContent struct {
		role  string
		slots []geminiSlot
	}
	parsed := make([]parsedContent, len(contents))
	taskIndex, task := -1, ""
	for index, value := range contents {
		content, ok := object(value)
		if !ok {
			return Request{}, fmt.Errorf("gemini contents[%d] is not an object", index)
		}
		role := "user" // Gemini reads an unset role as the user.
		if value, exists := content["role"]; exists && value != nil {
			if role, ok = value.(string); !ok {
				return Request{}, fmt.Errorf("gemini contents[%d] role is not a string", index)
			}
		}
		if role != "user" && role != "model" && role != "function" {
			return Request{}, fmt.Errorf("gemini contents[%d] has unsupported role %q", index, role)
		}
		parts, ok := arrayField(content, "parts")
		if !ok || len(parts) == 0 {
			return Request{}, fmt.Errorf("gemini contents[%d] has no parts", index)
		}
		var slots []geminiSlot
		var authored []textSlot
		for partIndex, partValue := range parts {
			part, ok := object(partValue)
			if !ok {
				return Request{}, fmt.Errorf("gemini contents[%d].parts[%d] is invalid", index, partIndex)
			}
			field, err := geminiDataField(part)
			if err != nil {
				return Request{}, fmt.Errorf("gemini contents[%d].parts[%d]: %w", index, partIndex, err)
			}
			base := textSlot{suffix: fmt.Sprintf("-part-%d", partIndex), source: fmt.Sprintf(".parts[%d]", partIndex)}
			switch field {
			case "text":
				text, ok := part["text"].(string)
				if !ok {
					return Request{}, fmt.Errorf("gemini contents[%d].parts[%d] text is not a string", index, partIndex)
				}
				if thought, _ := part["thought"].(bool); thought {
					// Model thoughts are signed by the provider and left unchanged.
					continue
				}
				slot := base
				slot.path, slot.text = []any{"parts", partIndex, "text"}, text
				slots = append(slots, geminiSlot{textSlot: slot})
				authored = append(authored, slot)
			case "functionResponse":
				slot, wrap, err := geminiFunctionResponse(part, partIndex, base)
				if err != nil {
					return Request{}, fmt.Errorf("gemini contents[%d].parts[%d]: %w", index, partIndex, err)
				}
				slots = append(slots, geminiSlot{textSlot: slot, wrap: wrap})
			case "codeExecutionResult":
				result, ok := object(part["codeExecutionResult"])
				if !ok {
					return Request{}, fmt.Errorf("gemini contents[%d].parts[%d] codeExecutionResult is not an object", index, partIndex)
				}
				output, exists := result["output"]
				if !exists || output == nil {
					continue
				}
				text, ok := output.(string)
				if !ok {
					return Request{}, fmt.Errorf("gemini contents[%d].parts[%d] codeExecutionResult output is not a string", index, partIndex)
				}
				slot := base
				slot.source += ".codeExecutionResult.output"
				slot.path, slot.text, slot.toolText = []any{"parts", partIndex, "codeExecutionResult", "output"}, text, true
				slots = append(slots, geminiSlot{textSlot: slot})
			default:
				// inlineData, fileData, functionCall and executableCode are left unchanged.
			}
		}
		parsed[index] = parsedContent{role: role, slots: slots}
		if role == "user" {
			if text, ok := joinedText(authored); ok {
				taskIndex, task = index, text
			}
		}
	}

	builder := newBuilder("gemini_generate_content", body)
	for index, content := range parsed {
		for _, slot := range content.slots {
			kind, sourceKind := kindUser, sourceUser
			switch {
			case slot.toolText || content.role == "function":
				kind, sourceKind = kindToolResult, sourceTool
			case index == taskIndex:
				continue
			case content.role == "model":
				kind, sourceKind = kindModel, sourceUnknown
			}
			builder.add(nextmoca.Record{
				ID: fmt.Sprintf("content-%d%s", index, slot.suffix), Kind: kind, SourceKind: sourceKind,
				Source: fmt.Sprintf("gemini.contents[%d]%s", index, slot.source), Text: slot.text,
			}, prefixPath([]any{"contents", index}, slot.path), slot.wrap)
		}
	}
	return builder.finish(task, taskIndex >= 0, "gemini_generate_content")
}

func geminiDataField(part map[string]any) (string, error) {
	found := ""
	for _, field := range geminiDataFields {
		if value, ok := part[field]; ok && value != nil {
			if found != "" {
				return "", fmt.Errorf("part carries both %s and %s", found, field)
			}
			found = field
		}
	}
	if found == "" {
		return "", errors.New("part has no supported data field")
	}
	return found, nil
}

// geminiFunctionResponse returns the text the model reads from a
// functionResponse part. Gemini treats a string "output" key as the function
// output; otherwise the whole response object is the output, and the record
// is its JSON text. A rewritten whole object is written back as the
// replacement object when the replacement is a JSON object, and as
// {"output": replacement} otherwise.
func geminiFunctionResponse(part map[string]any, partIndex int, base textSlot) (textSlot, func(string) any, error) {
	functionResponse, ok := object(part["functionResponse"])
	if !ok {
		return textSlot{}, nil, errors.New("functionResponse is not an object")
	}
	response, ok := object(functionResponse["response"])
	if !ok {
		return textSlot{}, nil, errors.New("functionResponse.response is not an object")
	}
	slot := base
	slot.toolText = true
	if output, ok := response["output"].(string); ok {
		slot.source += ".functionResponse.response.output"
		slot.path, slot.text = []any{"parts", partIndex, "functionResponse", "response", "output"}, output
		return slot, nil, nil
	}
	encoded, err := marshal(response)
	if err != nil {
		return textSlot{}, nil, fmt.Errorf("encode functionResponse.response: %w", err)
	}
	slot.source += ".functionResponse.response"
	slot.path, slot.text = []any{"parts", partIndex, "functionResponse", "response"}, string(encoded)
	wrap := func(replacement string) any {
		if decoded, err := decodeObject([]byte(replacement)); err == nil {
			return decoded
		}
		return map[string]any{"output": replacement}
	}
	return slot, wrap, nil
}

// --- JSON helpers ----------------------------------------------------------

// decodeObject decodes a JSON object, keeping numbers as json.Number so that
// a rewrite does not change their precision.
func decodeObject(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, fmt.Errorf("invalid JSON request: %w", err)
	}
	if decoder.More() {
		return nil, errors.New("invalid JSON request: trailing data")
	}
	if body == nil {
		return nil, errors.New("request body must be a JSON object")
	}
	return body, nil
}

func marshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func cloneBody(body map[string]any) (map[string]any, error) {
	raw, err := marshal(body)
	if err != nil {
		return nil, err
	}
	return decodeObject(raw)
}

// setPath writes value at path, where each step is an object key or an array index.
func setPath(root map[string]any, path []any, value any) error {
	if len(path) == 0 {
		return errors.New("empty path")
	}
	var current any = root
	for i, step := range path {
		last := i == len(path)-1
		switch key := step.(type) {
		case string:
			objectValue, ok := current.(map[string]any)
			if !ok {
				return fmt.Errorf("step %d is not an object", i)
			}
			if last {
				objectValue[key] = value
				return nil
			}
			current = objectValue[key]
		case int:
			arrayValue, ok := current.([]any)
			if !ok || key < 0 || key >= len(arrayValue) {
				return fmt.Errorf("step %d is not a valid array index", i)
			}
			if last {
				arrayValue[key] = value
				return nil
			}
			current = arrayValue[key]
		default:
			return fmt.Errorf("step %d has invalid type", i)
		}
	}
	return nil
}

func prefixPath(prefix, path []any) []any {
	joined := make([]any, 0, len(prefix)+len(path))
	return append(append(joined, prefix...), path...)
}

// joinedText joins the text fields of a turn and reports whether any of it
// is non-whitespace.
func joinedText(slots []textSlot) (string, bool) {
	texts := make([]string, 0, len(slots))
	for _, slot := range slots {
		if slot.toolText {
			continue
		}
		texts = append(texts, slot.text)
	}
	joined := strings.Join(texts, "\n")
	return joined, strings.TrimSpace(joined) != ""
}

func arrayField(objectValue map[string]any, key string) ([]any, bool) {
	value, ok := objectValue[key].([]any)
	return value, ok
}

func object(value any) (map[string]any, bool) {
	result, ok := value.(map[string]any)
	return result, ok
}

func oneOf(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
