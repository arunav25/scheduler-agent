package llm

import (
	"encoding/json"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
)

// toParams turns messages into provider messages. Tool results become
// tool_result blocks of a user message. Neighbours of one role merge, blank
// text is left out, and a message with no blocks is dropped, because the API
// rejects all three.
func toParams(msgs []Message) []anthropic.MessageParam {
	var out []anthropic.MessageParam
	var assistant bool
	var blocks []anthropic.ContentBlockParamUnion
	flush := func() {
		if len(blocks) == 0 {
			return
		}
		if assistant {
			out = append(out, anthropic.NewAssistantMessage(blocks...))
		} else {
			out = append(out, anthropic.NewUserMessage(blocks...))
		}
		blocks = nil
	}
	for _, m := range msgs {
		var a bool
		var bs []anthropic.ContentBlockParamUnion
		switch m.Role {
		case Assistant:
			a, bs = true, assistantBlocks(m)
		case Tool:
			bs = []anthropic.ContentBlockParamUnion{anthropic.NewToolResultBlock(m.ToolCallID, m.Text, isErrorResult(m.Text))}
		default:
			if strings.TrimSpace(m.Text) != "" {
				bs = []anthropic.ContentBlockParamUnion{anthropic.NewTextBlock(m.Text)}
			}
		}
		if len(bs) == 0 {
			continue
		}
		if a != assistant {
			flush()
			assistant = a
		}
		blocks = append(blocks, bs...)
	}
	flush()
	return out
}

func assistantBlocks(m Message) []anthropic.ContentBlockParamUnion {
	var bs []anthropic.ContentBlockParamUnion
	if len(m.Raw) > 0 {
		var raws []json.RawMessage
		if json.Unmarshal(m.Raw, &raws) == nil {
			for _, raw := range raws {
				var head struct{ Type, Text string }
				_ = json.Unmarshal(raw, &head)
				if head.Type == "text" && strings.TrimSpace(head.Text) == "" {
					continue
				}
				// Sent as saved: a decode and encode through SDK types could drop fields.
				bs = append(bs, param.Override[anthropic.ContentBlockParamUnion](raw))
			}
			return bs
		}
	}
	if strings.TrimSpace(m.Text) != "" {
		bs = append(bs, anthropic.NewTextBlock(m.Text))
	}
	for _, c := range m.ToolCalls {
		in := c.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		bs = append(bs, anthropic.NewToolUseBlock(c.ID, in, c.Name))
	}
	return bs
}

// isErrorResult reports whether a tool result is an error object.
func isErrorResult(content string) bool {
	var r struct {
		Error json.RawMessage `json:"error"`
	}
	return json.Unmarshal([]byte(content), &r) == nil && len(r.Error) > 0 && string(r.Error) != "null"
}
