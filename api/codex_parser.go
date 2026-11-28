package api

import (
	"encoding/json"
)

// Codex CLI `exec --json` emits one ThreadEvent per stdout line (JSONL):
//
//	{"type":"thread.started","thread_id":"..."}
//	{"type":"turn.started"}
//	{"type":"item.started"|"item.updated"|"item.completed","item":{...}}
//	{"type":"turn.completed","usage":{...}}
//	{"type":"error","message":"..."}
//
// Items carry {"id","type",...} where type is agent_message, reasoning,
// command_execution, mcp_tool_call, file_change, web_search, todo_list or
// error. parseCodexLine converts those into the same parsedLine shape the
// claude parser produces, so downstream SSE publishing is backend-agnostic.
type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     *codexItem
	Usage    *codexUsage
}

type codexItem struct {
	ID      string          `json:"id"`
	ItemTyp string          `json:"type"`
	Text    string          `json:"text"`
	Command string          `json:"command"`
	Output  string          `json:"aggregated_output"`
	Status  string          `json:"status"`
	Server  string          `json:"server"`
	Tool    string          `json:"tool"`
	Query   string          `json:"query"`
	Input   json.RawMessage `json:"arguments"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type codexUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	CacheWriteTokens  int64 `json:"cache_write_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
}

func parseCodexLine(line []byte) (parsedLine, error) {
	var ev codexEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return parsedLine{}, err
	}
	var out parsedLine
	switch ev.Type {
	case "thread.started":
		out.sessionID = ev.ThreadID
	case "item.started", "item.completed":
		if ev.Item != nil {
			out.events = append(out.events, codexItemEvents(ev.Type, ev.Item)...)
		}
	case "error":
		out.events = append(out.events, ChatEvent{Kind: ChatKindError, Text: ev.Message, IsError: true})
	case "turn.completed":
		out.turnDone = true
		result := ChatEvent{Kind: ChatKindResult}
		if ev.Usage != nil {
			result.Usage = &ChatUsage{
				InputTokens:     int(ev.Usage.InputTokens),
				OutputTokens:    int(ev.Usage.OutputTokens),
				CacheReadTokens: int(ev.Usage.CachedInputTokens),
			}
		}
		out.events = append(out.events, result)
	case "turn.failed":
		out.turnDone = true
		out.events = append(out.events, ChatEvent{Kind: ChatKindError, Text: ev.Message, IsError: true})
	}
	return out, nil
}

// codexItemEvents maps a codex item to chat events. Agent messages, reasoning
// and tool results are published once (on item.completed) while in-flight tool
// calls surface as tool_use on item.started so the UI can show activity.
func codexItemEvents(phase string, it *codexItem) []ChatEvent {
	completed := phase == "item.completed"
	failed := it.Status == "failed" || it.Status == "error"
	switch it.ItemTyp {
	case "agent_message":
		if completed && it.Text != "" {
			return []ChatEvent{{Kind: ChatKindText, Text: it.Text}}
		}
	case "reasoning":
		if completed && it.Text != "" {
			return []ChatEvent{{Kind: ChatKindThinking, Text: it.Text}}
		}
	case "command_execution":
		name := "shell"
		input := mustRawJSON(map[string]string{"command": it.Command})
		if !completed {
			return []ChatEvent{{Kind: ChatKindToolUse, ToolID: it.ID, ToolName: name, Input: input}}
		}
		return []ChatEvent{{Kind: ChatKindToolResult, ToolID: it.ID, Text: it.Output, IsError: failed}}
	case "mcp_tool_call":
		name := it.Server + "__" + it.Tool
		if it.Tool == "" {
			name = it.Server
		}
		if !completed {
			return []ChatEvent{{Kind: ChatKindToolUse, ToolID: it.ID, ToolName: name, Input: it.Input}}
		}
		if it.Error != nil {
			return []ChatEvent{{Kind: ChatKindToolResult, ToolID: it.ID, Text: it.Error.Message, IsError: true}}
		}
		return []ChatEvent{{Kind: ChatKindToolResult, ToolID: it.ID, Text: codexToolResultText(it.Result), IsError: failed}}
	case "web_search":
		if !completed {
			return []ChatEvent{{Kind: ChatKindToolUse, ToolID: it.ID, ToolName: "web_search", Input: mustRawJSON(map[string]string{"query": it.Query})}}
		}
		return []ChatEvent{{Kind: ChatKindToolResult, ToolID: it.ID, Text: it.Text}}
	case "error":
		msg := it.Text
		if it.Error != nil && it.Error.Message != "" {
			msg = it.Error.Message
		}
		return []ChatEvent{{Kind: ChatKindError, Text: msg, IsError: true}}
	}
	return nil
}

// codexToolResultText flattens an MCP tool result: a bare string passes
// through, otherwise text content entries are joined.
func codexToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var b []byte
	for _, p := range parts {
		b = append(b, p.Text...)
	}
	return string(b)
}

func mustRawJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return data
}
